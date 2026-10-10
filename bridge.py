from flask import Flask, jsonify, request, send_from_directory
import os
import sqlite3
import subprocess
import json
import requests
import hmac
from datetime import datetime, timedelta
import time
from apscheduler.schedulers.background import BackgroundScheduler
import copy

app = Flask(__name__)

# --- CONFIGURATION ---
CONFIG_DIR = "/app/config"
CONFIG_PATH = os.path.join(CONFIG_DIR, "config.json")
DB_PATH = os.path.join(CONFIG_DIR, "hardlinkerr.db")
CACHE_PATH = os.path.join(CONFIG_DIR, "scan_cache.json")
LOGS_PATH = os.path.join(CONFIG_DIR, "logs.json")
IGNORE_PATH = os.path.join(CONFIG_DIR, "ignored.json")
SCRIPT_PATH = "./hardlink_manager.sh"
TEMPLATE_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'templates')
PLATFORMS_CACHE_PATH = os.path.join(CONFIG_DIR, "platforms_cache.json")

# --- SCHEDULER ---
scheduler = BackgroundScheduler()
scheduler.start()



def get_db_connection():
    os.makedirs(CONFIG_DIR, exist_ok=True)
    conn = sqlite3.connect(DB_PATH)
    conn.row_factory = sqlite3.Row

    # Initialize tables if not exists
    cursor = conn.cursor()
    cursor.execute('''
    CREATE TABLE IF NOT EXISTS movies (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        folder_name TEXT UNIQUE NOT NULL,
        title TEXT,
        path TEXT,
        poster TEXT,
        genres TEXT,
        studio TEXT,
        platforms TEXT,
        added_time REAL,
        added_to_radarr TEXT,
        file_size INTEGER,
        tmdb_id INTEGER,
        watch_count INTEGER,
        watch_dates TEXT
    )
    ''')
    cursor.execute('''
    CREATE TABLE IF NOT EXISTS hardlinks (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        movie_folder TEXT NOT NULL,
        genre TEXT,
        folder TEXT,
        found INTEGER,
        total INTEGER,
        exists_bool INTEGER,
        type TEXT,
        UNIQUE(movie_folder, folder, type)
    )
    ''')
    conn.commit()

    return conn


def sync_database(config=None, throw_on_error=False):
    if not config:
        config = load_config()

    print(f"[{datetime.now()}] Démarrage synchro DB...")
    conn = get_db_connection()
    cursor = conn.cursor()

    try:
        response = requests.get(
            f"{config['radarrUrl']}/api/v3/movie",
            headers={"X-Api-Key": config['radarrApiKey']},
            timeout=30
        )
        response.raise_for_status()
        all_movies = response.json()
    except Exception as e:
        print(f"[SYNC] Erreur Radarr: {e}")
        conn.close()
        if throw_on_error:
            raise e
        return

    hardlink_status = get_hardlink_status(config)
    source_root = config.get('sourceRoot', '')
    jellystat_history = get_jellystat_history(config)

    tmdb_api_key = config.get('tmdbApiKey', '')
    tmdb_country = config.get('tmdbCountry', 'FR')
    platform_mapping = config.get('platformMapping', {})
    has_platform_mapping = any(s.get('enabled') for s in platform_mapping.values())

    platform_status = {}
    if has_platform_mapping and tmdb_api_key:
        platform_status = get_platform_hardlink_status(config, all_movies)

    current_folders = set()

    # ⚡ Bolt Optimization: Pre-compile regex outside the loop to avoid redundant O(N) evaluation
    import re
    year_pattern = re.compile(r'\s*\(\d{4}\)$')

    # ⚡ Bolt Optimization: Batch SQLite writes to avoid query parsing and disk fsync overhead inside O(N) loop
    movies_to_upsert = []
    hardlinks_folders_to_delete = []
    hardlinks_to_insert = []

    for movie in all_movies:
        if not movie.get('hasFile'):
            continue
        folder_name = os.path.basename(movie['path'])
        source_path = os.path.join(source_root, folder_name)
        if not os.path.isdir(source_path):
            continue
        try:
            if not any(f.lower().endswith('.mkv') for f in os.listdir(source_path)):
                continue
        except OSError:
            continue

        current_folders.add(folder_name)

        genres = [g['name'] if isinstance(g, dict) else g for g in movie.get('genres', [])]
        studio = movie.get('studio', '').strip()
        poster = next((img.get('remoteUrl') for img in movie.get('images', []) if img.get('coverType') == 'poster'), None)

        title_key = movie['title'].lower()
        clean_title_key = year_pattern.sub('', movie['title']).strip().lower()
        original_title_key = movie.get('originalTitle', '').lower()
        clean_original_title_key = year_pattern.sub('', movie.get('originalTitle', '')).strip().lower()

        watch_dates_raw = jellystat_history.get(title_key, [])
        if not watch_dates_raw and clean_title_key:
            watch_dates_raw = jellystat_history.get(clean_title_key, [])
        if not watch_dates_raw and original_title_key:
            watch_dates_raw = jellystat_history.get(original_title_key, [])
        if not watch_dates_raw and clean_original_title_key:
            watch_dates_raw = jellystat_history.get(clean_original_title_key, [])

        watch_dates_sorted = sorted([d for d in watch_dates_raw if d], reverse=True)

        tmdb_id = movie.get('tmdbId')
        movie_platforms = []
        if tmdb_api_key and tmdb_id:
            movie_platforms = get_movie_platforms_from_tmdb(tmdb_id, tmdb_api_key, tmdb_country)

        added_time = os.path.getmtime(source_path)
        added_to_radarr = movie.get('added', '')
        file_size = movie.get('movieFile', {}).get('size', 0)
        watch_count = len(watch_dates_raw)

        movies_to_upsert.append((
            folder_name, movie['title'], source_path, poster, json.dumps(genres), studio, json.dumps(movie_platforms),
            added_time, added_to_radarr, file_size, tmdb_id, watch_count, json.dumps(watch_dates_sorted[:10])
        ))

        # Upsert hardlinks
        all_hardlinks = hardlink_status.get(folder_name, []) + platform_status.get(folder_name, [])

        hardlinks_folders_to_delete.append((folder_name,))

        for hl in all_hardlinks:
            hardlinks_to_insert.append((folder_name, hl.get('genre'), hl.get('folder'), hl.get('found', 0), hl.get('total', 0), 1 if hl.get('exists') else 0, hl.get('type')))

    if movies_to_upsert:
        cursor.executemany('''
            INSERT INTO movies (folder_name, title, path, poster, genres, studio, platforms, added_time, added_to_radarr, file_size, tmdb_id, watch_count, watch_dates)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(folder_name) DO UPDATE SET
                title=excluded.title,
                path=excluded.path,
                poster=excluded.poster,
                genres=excluded.genres,
                studio=excluded.studio,
                platforms=excluded.platforms,
                added_time=excluded.added_time,
                added_to_radarr=excluded.added_to_radarr,
                file_size=excluded.file_size,
                tmdb_id=excluded.tmdb_id,
                watch_count=excluded.watch_count,
                watch_dates=excluded.watch_dates
        ''', movies_to_upsert)

    if hardlinks_folders_to_delete:
        cursor.executemany('DELETE FROM hardlinks WHERE movie_folder = ?', hardlinks_folders_to_delete)

    if hardlinks_to_insert:
        cursor.executemany('''
            INSERT OR IGNORE INTO hardlinks (movie_folder, genre, folder, found, total, exists_bool, type)
            VALUES (?, ?, ?, ?, ?, ?, ?)
        ''', hardlinks_to_insert)

    # Cleanup deleted movies
    cursor.execute('SELECT folder_name FROM movies')
    db_folders = {row['folder_name'] for row in cursor.fetchall()}
    to_delete = db_folders - current_folders
    for fd in to_delete:
        cursor.execute('DELETE FROM movies WHERE folder_name = ?', (fd,))
        cursor.execute('DELETE FROM hardlinks WHERE movie_folder = ?', (fd,))

    conn.commit()
    conn.close()
    print(f"[{datetime.now()}] Synchro DB terminée.")


_config_mem_cache = {}
_config_cache_mtime = 0

def load_config():
    global _config_mem_cache, _config_cache_mtime
    defaults = {
        "radarrUrl": "",
        "radarrApiKey": "",
        "sonarrUrl": "",
        "sonarrApiKey": "",
        "sourceRoot": "/media/movies/A trier",
        "mediaRoot": "/media/movies",
        "seriesSourceRoot": "/media/series/Source",
        "seriesCheckRoot": "/media/series/Check",
        "ownerUser": "",
        "ownerGroup": "",
        "enableGenres": True,
        "enableStudios": True,
        "enablePlatforms": True,
        "genreMapping": {},
        "studioMapping": {},
        "platformMapping": {},
        "tmdbApiKey": "",
        "tmdbCountry": "FR",
        "autoSync": {
            "enabled": False,
            "cronSchedule": "0 */6 * * *",
            "lastRun": None,
            "lastFullScan": None
        },
        "seriesAutoCheck": {
            "enabled": False,
            "cronSchedule": "0 */12 * * *",
            "lastRun": None
        },
        "webhookEnabled": False,
        "webhookSecret": "",
        "scanOptimization": {
            "enabled": True,
            "recentHours": 3,
            "fullScanInterval": 24
        },
        "seriesCheck": {
            "enabled": False
        },
        "jellystatUrl": "",
        "jellystatApiKey": ""
    }
    if os.path.exists(CONFIG_PATH):
        try:
            mtime = os.path.getmtime(CONFIG_PATH)
            if mtime == _config_cache_mtime and _config_mem_cache:
                return copy.deepcopy(_config_mem_cache)
            with open(CONFIG_PATH, 'r') as f:
                saved = json.load(f)
                # Deep merge for nested dicts
                result = {**defaults, **saved}
                for key in ('autoSync', 'seriesAutoCheck', 'scanOptimization', 'seriesCheck', 'platformMapping'):
                    if key in defaults and key in saved and isinstance(saved[key], dict):
                        result[key] = {**defaults[key], **saved[key]}
                _config_mem_cache = result
                _config_cache_mtime = mtime
                return copy.deepcopy(result)
        except Exception:
            return copy.deepcopy(defaults)
    return copy.deepcopy(defaults)


def save_config(config):
    os.makedirs(CONFIG_DIR, exist_ok=True)
    with open(CONFIG_PATH, 'w') as f:
        json.dump(config, f, indent=4)
    setup_cron_jobs(config)


def load_cache():
    if os.path.exists(CACHE_PATH):
        try:
            with open(CACHE_PATH, 'r') as f:
                return json.load(f)
        except Exception:
            return {}
    return {}


def save_cache(cache):
    with open(CACHE_PATH, 'w') as f:
        json.dump(cache, f, indent=4)


# --- LOGS ---

def load_logs():
    if os.path.exists(LOGS_PATH):
        try:
            with open(LOGS_PATH, 'r') as f:
                return json.load(f)
        except Exception:
            return []
    return []


def save_logs(logs):
    os.makedirs(CONFIG_DIR, exist_ok=True)
    with open(LOGS_PATH, 'w') as f:
        json.dump(logs, f)


def append_log(level, category, message, details=None):
    """Ajoute une entrée dans le journal persistant (max 1000 entrées)."""
    logs = load_logs()
    entry = {
        "timestamp": datetime.now().isoformat(),
        "level": level,       # "info" | "success" | "warning" | "error"
        "category": category, # "hardlink" | "series" | "cron" | "delete" | "webhook" | "scan" | "ignore"
        "message": message,
    }
    if details:
        entry["details"] = details
    logs.append(entry)
    if len(logs) > 1000:
        logs = logs[-1000:]
    save_logs(logs)
    return entry


# --- IGNORE ---

def load_ignored():
    if os.path.exists(IGNORE_PATH):
        try:
            with open(IGNORE_PATH, 'r') as f:
                return json.load(f)
        except Exception:
            return {"series": [], "movies": []}
    return {"series": [], "movies": []}


def save_ignored(ignored):
    os.makedirs(CONFIG_DIR, exist_ok=True)
    with open(IGNORE_PATH, 'w') as f:
        json.dump(ignored, f, indent=2)


def is_safe_path(path_to_check, config):
    """Vérifie si un chemin est sûr et se trouve dans les répertoires autorisés."""
    if not path_to_check:
        return False
    allowed_keys = ['mediaRoot', 'sourceRoot', 'seriesSourceRoot', 'seriesCheckRoot']
    allowed_roots = [os.path.realpath(config.get(k)) for k in allowed_keys if config.get(k)]
    if not allowed_roots:
        return False

    target = os.path.realpath(path_to_check)
    for root in allowed_roots:
        try:
            if os.path.commonpath([root, target]) == root:
                # Interdire la suppression du répertoire racine lui-même
                if root != target:
                    return True
        except ValueError:
            pass
    return False


# --- HARDLINK HELPERS ---

def get_env(config, movie="", genres="", studios=""):
    mapping_str = ""
    if config.get('enableGenres', True):
        mapping_str = "|".join([
            f"{genre}:{settings['folder']}"
            for genre, settings in config.get('genreMapping', {}).items()
            if settings.get('enabled', False)
        ])
    studio_mapping_str = ""
    if config.get('enableStudios', True):
        studio_mapping_str = "|".join([
            f"{studio}:{settings['folder']}"
            for studio, settings in config.get('studioMapping', {}).items()
            if settings.get('enabled', False)
        ])
    env = os.environ.copy()
    env.update({
        "RADARR_URL": config.get('radarrUrl', ''),
        "API_KEY": config.get('radarrApiKey', ''),
        "SOURCE_ROOT": config.get('sourceRoot', ''),
        "MEDIA_ROOT": config.get('mediaRoot', ''),
        "GENRE_MAPPING_STR": mapping_str,
        "STUDIO_MAPPING_STR": studio_mapping_str,
        "OWNER_USER": str(config.get('ownerUser', '')),
        "OWNER_GROUP": str(config.get('ownerGroup', '')),
        "SPECIFIC_MOVIE": str(movie),
        "SPECIFIC_GENRES": str(genres),
        "SPECIFIC_STUDIOS": str(studios)
    })
    return env


def _parse_hardlink_summary(output):
    """Parse le résumé de hardlink_manager.sh et retourne un dict."""
    summary = {"total": 0, "linked": 0, "skipped": 0, "errors": 0}
    for line in output.split('\n'):
        if line.startswith("Films traités:"):
            try: summary["total"] = int(line.split(":")[1].strip())
            except: pass
        elif line.startswith("Hardlinks créés:"):
            try: summary["linked"] = int(line.split(":")[1].strip())
            except: pass
        elif line.startswith("Films ignorés:"):
            try: summary["skipped"] = int(line.split(":")[1].strip())
            except: pass
        elif line.startswith("Erreurs:"):
            try: summary["errors"] = int(line.split(":")[1].strip())
            except: pass
    return summary


def execute_hardlinks(config, movie_path='', genres='', studios=''):
    env = get_env(config, movie_path, genres, studios)
    label = os.path.basename(movie_path) if movie_path else ("genre=" + genres if genres else ("studio=" + studios if studios else "tous"))
    try:
        process = subprocess.run(
            [SCRIPT_PATH, "-y"],
            capture_output=True, text=True, env=env, timeout=600
        )
        result = {"status": "ok", "output": process.stdout, "errors": process.stderr}

        # Log the result
        summary = _parse_hardlink_summary(process.stdout)
        if process.returncode != 0 or process.stderr.strip():
            append_log("error", "hardlink",
                       f"Hardlinks [{label}] — erreurs détectées",
                       {"summary": summary, "stderr": process.stderr[:500]})
        elif summary["linked"] > 0:
            append_log("success", "hardlink",
                       f"Hardlinks créés [{label}] — {summary['linked']} lien(s), {summary['skipped']} ignoré(s)",
                       {"summary": summary})
        else:
            append_log("info", "hardlink",
                       f"Hardlinks [{label}] — rien de nouveau ({summary['skipped']} ignoré(s))",
                       {"summary": summary})

        return result
    except Exception as e:
        append_log("error", "hardlink", f"Hardlinks [{label}] — exception: {e}")
        return {"status": "error", "error": str(e)}


def get_hardlink_status(config):
    env = get_env(config)
    try:
        process = subprocess.run(
            [SCRIPT_PATH, "-s"],
            capture_output=True, text=True, env=env, timeout=300
        )
        hardlink_status = {}
        for line in process.stdout.split('\n'):
            if line.startswith("HARDLINK_STATUS"):
                parts = line.split('|')
                if len(parts) >= 6:
                    folder_name = parts[1]
                    category = parts[2]
                    local_folder = parts[3]
                    found = int(parts[4])
                    total = int(parts[5])
                    link_type = parts[6].strip() if len(parts) >= 7 else 'genre'
                    hardlink_status.setdefault(folder_name, []).append({
                        "genre": category,
                        "folder": local_folder,
                        "found": found,
                        "total": total,
                        "exists": found >= total and total > 0,
                        "type": link_type
                    })
        return hardlink_status
    except Exception as e:
        print(f"Erreur get_hardlink_status: {e}")
        return {}


# --- PLATFORM CACHE ---

_platforms_mem_cache = {}
_platforms_cache_mtime = 0

def load_platforms_cache():
    global _platforms_mem_cache, _platforms_cache_mtime
    # ⚡ Bolt Optimization: Use in-memory cache with mtime check to eliminate O(N) disk I/O in loops
    if os.path.exists(PLATFORMS_CACHE_PATH):
        try:
            mtime = os.path.getmtime(PLATFORMS_CACHE_PATH)
            if mtime == _platforms_cache_mtime and _platforms_mem_cache:
                return _platforms_mem_cache
            with open(PLATFORMS_CACHE_PATH, 'r') as f:
                _platforms_mem_cache = json.load(f)
                _platforms_cache_mtime = mtime
                return _platforms_mem_cache
        except Exception:
            return {}
    return {}


def save_platforms_cache(cache):
    os.makedirs(CONFIG_DIR, exist_ok=True)
    with open(PLATFORMS_CACHE_PATH, 'w') as f:
        json.dump(cache, f, indent=2)


def get_movie_platforms_from_tmdb(tmdb_id, api_key, country='FR'):
    """Fetches streaming platforms (flatrate) for a movie from TMDB with local caching."""
    cache = load_platforms_cache()
    cache_key = str(tmdb_id)
    cached = cache.get(cache_key)
    if cached is not None:
        return cached
    if not api_key:
        return []
    try:
        resp = requests.get(
            f"https://api.themoviedb.org/3/movie/{tmdb_id}/watch/providers",
            params={"api_key": api_key},
            timeout=10
        )
        if resp.ok:
            results = resp.json().get('results', {})
            country_data = results.get(country, {})
            platforms = []
            for p in country_data.get('flatrate', []):
                name = p.get('provider_name', '').strip()
                if name and name not in platforms:
                    platforms.append(name)
            cache[cache_key] = platforms
            save_platforms_cache(cache)
            return platforms
    except Exception as e:
        print(f"[TMDB] Erreur watch/providers pour {tmdb_id}: {e}")
    cache[cache_key] = []
    save_platforms_cache(cache)
    return []


def get_platform_hardlink_status(config, movies_data=None):
    """Returns platform hardlink status per movie folder (dict: folder_name → list of hardlink info)."""
    if not config.get('enablePlatforms', True):
        return {}
    platform_mapping = {
        p: s for p, s in config.get('platformMapping', {}).items()
        if s.get('enabled', False)
    }
    if not platform_mapping:
        return {}

    tmdb_api_key = config.get('tmdbApiKey', '')
    tmdb_country = config.get('tmdbCountry', 'FR')
    media_root = config.get('mediaRoot', '')
    source_root = config.get('sourceRoot', '')

    if not media_root or not source_root or not tmdb_api_key:
        return {}

    if movies_data is None:
        try:
            resp = requests.get(
                f"{config['radarrUrl']}/api/v3/movie",
                headers={"X-Api-Key": config['radarrApiKey']},
                timeout=30
            )
            resp.raise_for_status()
            movies_data = resp.json()
        except Exception as e:
            print(f"[PLATFORM] Erreur fetch Radarr: {e}")
            return {}

    status = {}

    for movie in movies_data:
        if not movie.get('hasFile'):
            continue
        folder_name = os.path.basename(movie['path'])
        source_path = os.path.join(source_root, folder_name)
        if not os.path.isdir(source_path):
            continue

        tmdb_id = movie.get('tmdbId')
        if not tmdb_id:
            continue

        movie_platforms = get_movie_platforms_from_tmdb(tmdb_id, tmdb_api_key, tmdb_country)

        try:
            all_files = [f for f in os.listdir(source_path)
                         if f.lower().endswith(('.mkv', '.mp4', '.avi', '.ts', '.mov',
                                                '.jpg', '.png', '.nfo', '.srt', '.sub', '.txt'))]
        except OSError:
            continue
        total = len(all_files)

        for platform_name in movie_platforms:
            p_settings = platform_mapping.get(platform_name)
            if not p_settings:
                continue
            target_folder = p_settings.get('folder', platform_name)
            target_dir = os.path.join(media_root, target_folder, folder_name)

            found = 0
            if os.path.isdir(target_dir):
                for f in all_files:
                    src_file = os.path.join(source_path, f)
                    dest_file = os.path.join(target_dir, f)
                    try:
                        if (os.path.exists(dest_file) and
                                os.stat(src_file).st_ino == os.stat(dest_file).st_ino):
                            found += 1
                    except OSError:
                        pass

            status.setdefault(folder_name, []).append({
                "genre": platform_name,
                "folder": target_folder,
                "found": found,
                "total": total,
                "exists": found >= total and total > 0,
                "type": "platform"
            })

    return status


def create_platform_hardlinks(config, movie_path=''):
    """Creates platform hardlinks using Python's os.link(). Called after genre/studio hardlinks."""
    if not config.get('enablePlatforms', True):
        return {"status": "ok", "linked": 0, "skipped": 0, "errors": 0}
    platform_mapping = {
        p: s for p, s in config.get('platformMapping', {}).items()
        if s.get('enabled', False)
    }
    if not platform_mapping:
        return {"status": "ok", "linked": 0, "skipped": 0, "errors": 0}

    tmdb_api_key = config.get('tmdbApiKey', '')
    tmdb_country = config.get('tmdbCountry', 'FR')
    media_root = config.get('mediaRoot', '')
    source_root = config.get('sourceRoot', '')

    if not tmdb_api_key or not media_root or not source_root:
        return {"status": "ok", "linked": 0, "skipped": 0, "errors": 0}

    try:
        resp = requests.get(
            f"{config['radarrUrl']}/api/v3/movie",
            headers={"X-Api-Key": config['radarrApiKey']},
            timeout=30
        )
        resp.raise_for_status()
        movies = resp.json()
    except Exception as e:
        return {"status": "error", "error": str(e)}

    linked = 0
    skipped = 0
    errors = 0

    for movie in movies:
        if not movie.get('hasFile'):
            continue
        folder_name = os.path.basename(movie['path'])
        source_path = os.path.join(source_root, folder_name)
        if not os.path.isdir(source_path):
            continue

        if movie_path and source_path != movie_path:
            continue

        try:
            if not any(f.lower().endswith('.mkv') for f in os.listdir(source_path)):
                continue
        except OSError:
            continue

        tmdb_id = movie.get('tmdbId')
        if not tmdb_id:
            skipped += 1
            continue

        movie_platforms = get_movie_platforms_from_tmdb(tmdb_id, tmdb_api_key, tmdb_country)
        if not movie_platforms:
            skipped += 1
            continue

        try:
            all_files = [f for f in os.listdir(source_path)
                         if f.lower().endswith(('.mkv', '.mp4', '.avi', '.ts', '.mov',
                                                '.jpg', '.png', '.nfo', '.srt', '.sub', '.txt'))]
        except OSError:
            continue

        created_for_movie = False

        for platform_name in movie_platforms:
            p_settings = platform_mapping.get(platform_name)
            if not p_settings:
                continue
            target_folder = p_settings.get('folder', platform_name)
            target_dir = os.path.join(media_root, target_folder, folder_name)

            for fname in all_files:
                src_file = os.path.join(source_path, fname)
                dest_file = os.path.join(target_dir, fname)
                try:
                    src_stat = os.stat(src_file)
                    if os.path.exists(dest_file):
                        dest_stat = os.stat(dest_file)
                        if src_stat.st_ino == dest_stat.st_ino:
                            continue
                        os.remove(dest_file)
                    os.makedirs(target_dir, exist_ok=True)
                    os.link(src_file, dest_file)
                    linked += 1
                    created_for_movie = True
                    # Apply ownership
                    owner_user = config.get('ownerUser', '')
                    owner_group = config.get('ownerGroup', '')
                    if owner_user or owner_group:
                        try:
                            import pwd
                            import grp
                            uid = pwd.getpwnam(owner_user).pw_uid if owner_user else -1
                            gid = grp.getgrnam(owner_group).gr_gid if owner_group else -1
                            os.chown(dest_file, uid, gid)
                        except Exception:
                            pass
                except Exception as e:
                    errors += 1
                    print(f"[PLATFORM] Erreur hardlink {fname}: {e}")

        if not created_for_movie:
            skipped += 1

    if linked > 0:
        append_log("success", "hardlink",
                   f"Platform hardlinks créés — {linked} lien(s)",
                   {"linked": linked, "errors": errors})
    return {"status": "ok", "linked": linked, "skipped": skipped, "errors": errors}


# --- SCAN OPTIMIZATION ---

def should_do_full_scan(config):
    optimization = config.get('scanOptimization', {})
    if not optimization.get('enabled', True):
        return True
    last_full_scan = config.get('autoSync', {}).get('lastFullScan')
    if not last_full_scan:
        return True
    full_scan_interval = optimization.get('fullScanInterval', 24)
    hours_since = (datetime.now() - datetime.fromisoformat(last_full_scan)).total_seconds() / 3600
    return hours_since >= full_scan_interval


def get_recent_movies(config):
    source_root = config.get('sourceRoot', '')
    recent_hours = config.get('scanOptimization', {}).get('recentHours', 3)
    cutoff_time = datetime.now() - timedelta(hours=recent_hours)
    recent_movies = []
    try:
        if not os.path.isdir(source_root):
            return []
        for folder_name in os.listdir(source_root):
            folder_path = os.path.join(source_root, folder_name)
            if not os.path.isdir(folder_path):
                continue
            mtime = datetime.fromtimestamp(os.path.getmtime(folder_path))
            if mtime > cutoff_time:
                if any(f.lower().endswith('.mkv') for f in os.listdir(folder_path)):
                    recent_movies.append({'folder_name': folder_name, 'path': folder_path})
    except Exception as e:
        print(f"Erreur get_recent_movies: {e}")
    return recent_movies


# --- CRON HANDLERS ---

def cron_job_handler():
    print(f"[{datetime.now()}] Cron films: Démarrage...")
    append_log("info", "cron", "Cron films démarré")
    config = load_config()
    do_full_scan = should_do_full_scan(config)

    if do_full_scan:
        print(f"[{datetime.now()}] Scan complet")
        append_log("info", "cron", "Scan complet en cours...")
        execute_hardlinks(config)
        config['autoSync']['lastFullScan'] = datetime.now().isoformat()
    else:
        recent_movies = get_recent_movies(config)
        if recent_movies:
            print(f"[{datetime.now()}] {len(recent_movies)} films récents")
            append_log("info", "cron", f"Scan optimisé — {len(recent_movies)} film(s) récent(s)")
            for movie in recent_movies:
                execute_hardlinks(config, movie['path'])
        else:
            print(f"[{datetime.now()}] Aucun film récent")
            append_log("info", "cron", "Scan optimisé — aucun film récent, rien à faire")

    config['autoSync']['lastRun'] = datetime.now().isoformat()
    save_config(config)
    append_log("success", "cron", "Cron films terminé")
    start_sync_thread()
    print(f"[{datetime.now()}] Cron films terminé")


def series_cron_handler():
    print(f"[{datetime.now()}] Cron séries: Démarrage...")
    append_log("info", "cron", "Cron séries démarré")
    config = load_config()
    issues = detect_series_issues(config)
    config.setdefault('seriesAutoCheck', {})['lastRun'] = datetime.now().isoformat()
    save_config(config)
    msg = f"Cron séries terminé — {len(issues)} orpheline(s) trouvée(s)"
    append_log("success" if len(issues) == 0 else "warning", "cron", msg)
    print(f"[{datetime.now()}] {msg}")


def setup_cron_jobs(config):
    scheduler.remove_all_jobs()

    # Cron films
    if config.get('autoSync', {}).get('enabled', False):
        _add_cron_job('auto_hardlink', cron_job_handler,
                      config['autoSync'].get('cronSchedule', '0 */6 * * *'))

    # Cron vérification séries
    if config.get('seriesAutoCheck', {}).get('enabled', False):
        _add_cron_job('auto_series_check', series_cron_handler,
                      config['seriesAutoCheck'].get('cronSchedule', '0 */12 * * *'))


def _add_cron_job(job_id, handler, cron_schedule):
    parts = cron_schedule.split()
    if len(parts) != 5:
        print(f"Cron invalide pour {job_id}: {cron_schedule}")
        return
    try:
        scheduler.add_job(
            handler, 'cron',
            minute=parts[0], hour=parts[1], day=parts[2],
            month=parts[3], day_of_week=parts[4],
            id=job_id
        )
        print(f"Cron {job_id}: {cron_schedule}")
    except Exception as e:
        print(f"Erreur cron {job_id}: {e}")


# Init cron au démarrage
setup_cron_jobs(load_config())


# --- SERIES / FILM DETECTION HELPERS ---

VIDEO_EXTENSIONS = ('.mkv', '.mp4', '.avi', '.m4v', '.ts', '.mov')


def _normalize_folder_name(name):
    """Normalise un nom de dossier pour matching souple (., _ → espace, lower)."""
    return name.replace('.', ' ').replace('_', ' ').lower().strip()


def _sonarr_folder_name(raw_path):
    """Extrait le nom du dossier depuis un chemin Sonarr (gère \\ et /)."""
    return os.path.basename(raw_path.replace('\\', '/').rstrip('/'))


def _is_video_file(filename):
    return filename.lower().endswith(VIDEO_EXTENSIONS)


def _count_videos_in_tree(path):
    """Retourne (file_count, total_size) pour les vidéos sous path."""
    file_count, total_size = 0, 0
    for root, _, files in os.walk(path):
        for f in files:
            if _is_video_file(f):
                file_count += 1
                try:
                    total_size += os.path.getsize(os.path.join(root, f))
                except OSError:
                    pass
    return file_count, total_size


def _build_source_folder_index(source_root):
    """Index exact + normalisé des dossiers source pour lookup O(1)."""
    by_exact = {}
    by_norm = {}
    if not source_root or not os.path.isdir(source_root):
        return by_exact, by_norm
    try:
        for name in os.listdir(source_root):
            full = os.path.join(source_root, name)
            if os.path.isdir(full):
                by_exact[name] = full
                by_norm[_normalize_folder_name(name)] = full
    except OSError:
        pass
    return by_exact, by_norm


def _resolve_source_path(movie_folder, source_by_exact, source_by_norm):
    """Résout le chemin source : exact puis normalisé."""
    path = source_by_exact.get(movie_folder)
    if path:
        return path
    return source_by_norm.get(_normalize_folder_name(movie_folder))


def _source_inodes(source_path):
    """Map inode → filename pour les vidéos du dossier source."""
    inodes = {}
    if not source_path or not os.path.isdir(source_path):
        return inodes
    try:
        for f in os.listdir(source_path):
            if not _is_video_file(f):
                continue
            fp = os.path.join(source_path, f)
            try:
                inodes[os.stat(fp).st_ino] = f
            except OSError:
                pass
    except OSError:
        pass
    return inodes


def _mapped_target_folders(config, media_root, source_root):
    """Dossiers cibles hardlink (genre + studio + platform), hors source."""
    folders = set()
    for mapping_key in ('genreMapping', 'studioMapping', 'platformMapping'):
        for settings in config.get(mapping_key, {}).values():
            if settings.get('enabled', False):
                folder = settings.get('folder')
                if folder:
                    folders.add(folder)

    excluded = {'A trier'}
    if source_root and media_root:
        try:
            src_real = os.path.realpath(source_root)
            media_real = os.path.realpath(media_root)
            if src_real.startswith(media_real + os.sep) or src_real == media_real:
                excluded.add(os.path.basename(source_root.rstrip(os.sep)))
        except OSError:
            excluded.add(os.path.basename(source_root.rstrip(os.sep)))

    return {f for f in folders if f not in excluded}


def detect_series_issues(config):
    """
    Détecte les séries orphelines dans le dossier Check.

    Logique :
      - Récupère la liste des séries depuis Sonarr (episodeFileCount, monitored)
      - Récupère la file de téléchargement Sonarr (activeDL)
      - Pour chaque dossier dans Check :
          • Trouvé dans Sonarr ET (a des fichiers OU est monitoré OU en DL) → pas orpheline
          • Sinon → orpheline
      - Fallback sans Sonarr : vérifie seriesSourceRoot sur le disque
      - Les séries dans la liste d'ignorées sont exclues
    """
    issues = []

    if not config.get('seriesCheck', {}).get('enabled', False):
        return issues

    series_source = config.get('seriesSourceRoot', '')
    series_check = config.get('seriesCheckRoot', '')
    sonarr_url = config.get('sonarrUrl', '').rstrip('/')
    sonarr_api_key = config.get('sonarrApiKey', '')

    if not series_check or not os.path.isdir(series_check):
        return issues

    ignored = load_ignored()
    ignored_series = set(ignored.get("series", []))

    try:
        sonarr_by_folder = {}   # folder_name → {id, path, title, monitored, episodeFileCount}
        sonarr_by_title_norm = {}
        active_series_ids = set()
        sonarr_available = bool(sonarr_url and sonarr_api_key)

        if sonarr_available:
            headers = {"X-Api-Key": sonarr_api_key}

            # 1. Séries
            try:
                resp = requests.get(f"{sonarr_url}/api/v3/series",
                                    headers=headers, timeout=30)
                resp.raise_for_status()
                for s in resp.json():
                    raw_path = s.get('path', '')
                    folder = _sonarr_folder_name(raw_path)
                    info = {
                        'id': s.get('id'),
                        'path': raw_path,
                        'title': s.get('title', ''),
                        'monitored': s.get('monitored', False),
                        'episodeFileCount': s.get('statistics', {}).get('episodeFileCount', 0)
                    }
                    if folder:
                        sonarr_by_folder[folder] = info
                    title = (s.get('title') or '').strip()
                    if title:
                        sonarr_by_title_norm[_normalize_folder_name(title)] = info
                print(f"[SERIES] {len(sonarr_by_folder)} séries dans Sonarr")
            except Exception as e:
                print(f"[SERIES] Erreur API séries: {e}")

            # 2. File de téléchargement (activeDL)
            try:
                q_resp = requests.get(f"{sonarr_url}/api/v3/queue",
                                      headers=headers,
                                      params={"pageSize": 1000},
                                      timeout=30)
                q_resp.raise_for_status()
                q_data = q_resp.json()
                records = q_data.get('records', q_data) if isinstance(q_data, dict) else q_data
                for item in records:
                    sid = item.get('seriesId') or (item.get('series') or {}).get('id')
                    if sid:
                        active_series_ids.add(sid)
                print(f"[SERIES] {len(active_series_ids)} séries en téléchargement")
            except Exception as e:
                print(f"[SERIES] Erreur API queue: {e}")

        # Pre-compute normalized Sonarr folders for O(1) lookup
        sonarr_by_folder_norm = {
            _normalize_folder_name(k): v
            for k, v in sonarr_by_folder.items()
        }

        source_by_exact, source_by_norm = _build_source_folder_index(series_source)

        # 3. Scan du dossier Check
        for series_folder in sorted(os.listdir(series_check)):
            check_path = os.path.join(series_check, series_folder)
            if not os.path.isdir(check_path):
                continue

            # Vérifier si ignorée
            if series_folder in ignored_series:
                print(f"[SERIES] {series_folder} → ignorée (liste d'exclusion)")
                continue

            # Recherche dans Sonarr : exact → dossier normalisé → titre normalisé
            norm = _normalize_folder_name(series_folder)
            sonarr_info = (
                sonarr_by_folder.get(series_folder)
                or sonarr_by_folder_norm.get(norm)
                or sonarr_by_title_norm.get(norm)
            )

            is_orphan = False
            reason = ''
            sonarr_path = None
            in_active_dl = False
            sonarr_title = None

            if sonarr_info:
                sonarr_path = sonarr_info['path']
                sonarr_title = sonarr_info['title']
                series_id = sonarr_info['id']
                in_active_dl = series_id in active_series_ids
                has_files = sonarr_info['episodeFileCount'] > 0
                monitored = sonarr_info['monitored']

                if has_files:
                    print(f"[SERIES] {series_folder} → actif ({sonarr_info['episodeFileCount']} fichiers)")
                    continue
                elif monitored:
                    print(f"[SERIES] {series_folder} → monitoré (0 fichiers pour l'instant)")
                    continue
                elif in_active_dl:
                    print(f"[SERIES] {series_folder} → téléchargement actif (ID={series_id})")
                    continue
                else:
                    is_orphan = True
                    reason = 'Série non monitorée sans fichiers dans Sonarr'
            else:
                # Pas dans Sonarr → fallback filesystem (exact puis normalisé)
                if _resolve_source_path(series_folder, source_by_exact, source_by_norm):
                    print(f"[SERIES] {series_folder} → trouvée dans Source (fallback)")
                    continue
                is_orphan = True
                reason = ('Série absente de Sonarr' if sonarr_available
                          else f'Série absente de "{os.path.basename(series_source)}"')

            if is_orphan:
                file_count, total_size = _count_videos_in_tree(check_path)
                if file_count == 0:
                    if sonarr_info:
                        reason = f'{reason} (dossier Check vide)'
                    else:
                        reason = (
                            'Dossier Check vide — absente de Sonarr'
                            if sonarr_available
                            else f'Dossier Check vide — absente de "{os.path.basename(series_source)}"'
                        )
                else:
                    if not sonarr_info and sonarr_available:
                        reason = f'Série absente de Sonarr ({file_count} fichier(s) vidéo)'

                issues.append({
                    'series': series_folder,
                    'sonarrTitle': sonarr_title or series_folder,
                    'path': check_path,
                    'type': 'series_orphan',
                    'reason': reason,
                    'fileCount': file_count,
                    'size': total_size,
                    'sonarrPath': sonarr_path,
                    'inActiveDL': in_active_dl
                })

        print(f"[SERIES] {len(issues)} séries orphelines détectées")
        return issues

    except Exception as e:
        print(f"Erreur detect_series_issues: {e}")
        import traceback
        traceback.print_exc()
        return []


# --- FILM DETECTION ---

def detect_duplicates(config):
    """Détecte doublons, orphelins (source/Radarr/inode) et genres incorrects.
    Ne scanne que les dossiers genre/studio/platform mappés.
    Les films dans la liste d'ignorées sont exclus."""
    duplicates = []
    ignored = load_ignored()
    ignored_movies = set(ignored.get("movies", []))

    try:
        response = requests.get(
            f"{config['radarrUrl']}/api/v3/movie",
            headers={"X-Api-Key": config['radarrApiKey']},
            timeout=30
        )
        response.raise_for_status()
        movies = response.json()

        # Index Radarr : tous les films (pas seulement hasFile)
        radarr_by_folder = {}
        for movie in movies:
            folder_name = os.path.basename(movie.get('path') or '')
            if not folder_name:
                continue
            file_path = movie.get('movieFile', {}).get('relativePath', '') if movie.get('hasFile') else ''
            official_name = os.path.basename(file_path) if file_path else ''
            genres = [g['name'] if isinstance(g, dict) else g for g in movie.get('genres', [])]
            radarr_by_folder[folder_name] = {
                'official': official_name,
                'genres': genres,
                'title': movie.get('title', folder_name),
                'hasFile': bool(movie.get('hasFile')),
            }

        radarr_by_folder_norm = {
            _normalize_folder_name(k): v
            for k, v in radarr_by_folder.items()
        }

        def lookup_radarr(folder):
            info = radarr_by_folder.get(folder)
            if info is not None:
                return info
            return radarr_by_folder_norm.get(_normalize_folder_name(folder))

        genre_to_folder = {
            genre: settings['folder']
            for genre, settings in config.get('genreMapping', {}).items()
            if settings.get('enabled', False)
        }
        genre_folders = set(genre_to_folder.values())

        media_root = config.get('mediaRoot', '')
        source_root = config.get('sourceRoot', '')
        if not media_root or not os.path.isdir(media_root):
            return duplicates

        source_by_exact, source_by_norm = _build_source_folder_index(source_root)
        target_folders = _mapped_target_folders(config, media_root, source_root)

        # Fallback : si aucun mapping, scanner comme avant (hors source / A trier)
        if not target_folders:
            try:
                for name in os.listdir(media_root):
                    if name == 'A trier':
                        continue
                    if source_root and os.path.realpath(os.path.join(media_root, name)) == os.path.realpath(source_root):
                        continue
                    if os.path.isdir(os.path.join(media_root, name)):
                        target_folders.add(name)
            except OSError:
                pass

        for genre_folder in sorted(target_folders):
            genre_path = os.path.join(media_root, genre_folder)
            if not os.path.isdir(genre_path):
                continue

            try:
                movie_folders = os.listdir(genre_path)
            except OSError:
                continue

            for movie_folder in movie_folders:
                movie_path = os.path.join(genre_path, movie_folder)
                if not os.path.isdir(movie_path):
                    continue

                if movie_folder in ignored_movies:
                    continue

                source_path = _resolve_source_path(movie_folder, source_by_exact, source_by_norm)
                source_exists = bool(source_path)
                info = lookup_radarr(movie_folder)
                in_radarr = info is not None
                official = (info or {}).get('official', '')
                movie_genres = (info or {}).get('genres', [])
                movie_title = (info or {}).get('title', movie_folder)
                has_file = (info or {}).get('hasFile', False)

                try:
                    video_files = [f for f in os.listdir(movie_path) if _is_video_file(f)]
                except OSError:
                    continue

                if not video_files:
                    continue

                # --- Orphelin : source absente ---
                if not source_exists:
                    for vid in video_files:
                        full_path = os.path.join(movie_path, vid)
                        duplicates.append({
                            'movie': movie_folder, 'title': movie_title,
                            'genre': genre_folder, 'file': vid, 'path': full_path,
                            'isOfficial': True, 'inSource': False, 'wrongGenre': False,
                            'type': 'orphan',
                            'reason': 'Dossier source supprimé de "A trier"',
                            'size': os.path.getsize(full_path) if os.path.exists(full_path) else 0
                        })
                    continue

                # --- Orphelin : absent de Radarr (ou plus de fichier) ---
                if not in_radarr:
                    for vid in video_files:
                        full_path = os.path.join(movie_path, vid)
                        duplicates.append({
                            'movie': movie_folder, 'title': movie_title,
                            'genre': genre_folder, 'file': vid, 'path': full_path,
                            'isOfficial': False, 'inSource': True, 'wrongGenre': False,
                            'type': 'orphan',
                            'reason': 'Absent de Radarr',
                            'size': os.path.getsize(full_path) if os.path.exists(full_path) else 0
                        })
                    continue

                if not has_file:
                    for vid in video_files:
                        full_path = os.path.join(movie_path, vid)
                        duplicates.append({
                            'movie': movie_folder, 'title': movie_title,
                            'genre': genre_folder, 'file': vid, 'path': full_path,
                            'isOfficial': False, 'inSource': True, 'wrongGenre': False,
                            'type': 'orphan',
                            'reason': 'Film sans fichier dans Radarr (hasFile=false)',
                            'size': os.path.getsize(full_path) if os.path.exists(full_path) else 0
                        })
                    continue

                # --- Orphelin : fichier présent mais pas un hardlink vers la source ---
                src_inodes = _source_inodes(source_path)
                for vid in video_files:
                    full_path = os.path.join(movie_path, vid)
                    try:
                        dest_stat = os.stat(full_path)
                        dest_ino = dest_stat.st_ino
                    except OSError:
                        continue

                    same_name_src = os.path.join(source_path, vid)
                    is_hardlink = False
                    if os.path.isfile(same_name_src):
                        try:
                            is_hardlink = os.stat(same_name_src).st_ino == dest_ino
                        except OSError:
                            is_hardlink = False
                    elif dest_ino in src_inodes:
                        is_hardlink = True

                    if not is_hardlink:
                        duplicates.append({
                            'movie': movie_folder, 'title': movie_title,
                            'genre': genre_folder, 'file': vid, 'path': full_path,
                            'isOfficial': vid == official, 'inSource': os.path.exists(same_name_src),
                            'wrongGenre': False,
                            'type': 'orphan',
                            'reason': 'Pas un hardlink (copie ou lien cassé)',
                            'size': dest_stat.st_size
                        })

                # Skip duplicate/wrong_genre if all videos already flagged as non-hardlink orphans
                orphan_paths = {d['path'] for d in duplicates
                                if d.get('movie') == movie_folder and d.get('genre') == genre_folder
                                and d.get('type') == 'orphan'}
                remaining_videos = [v for v in video_files
                                    if os.path.join(movie_path, v) not in orphan_paths]
                if not remaining_videos:
                    continue

                allowed_folders = {genre_to_folder[g] for g in movie_genres if g in genre_to_folder}
                # wrong_genre only applies to genre-mapped folders (not studio/platform)
                is_wrong_genre = (
                    genre_folder in genre_folders
                    and bool(allowed_folders)
                    and genre_folder not in allowed_folders
                )
                # Doublons / mauvais genre sur les vidéos encore valides (hardlinks OK)
                mkv_like = remaining_videos

                if len(mkv_like) > 1:
                    for vid in mkv_like:
                        if vid != official:
                            full_path = os.path.join(movie_path, vid)
                            duplicates.append({
                                'movie': movie_folder, 'title': movie_title,
                                'genre': genre_folder, 'file': vid, 'path': full_path,
                                'isOfficial': False,
                                'inSource': os.path.exists(os.path.join(source_path, vid)),
                                'wrongGenre': is_wrong_genre,
                                'type': 'duplicate',
                                'reason': 'Ancienne version (pas le fichier officiel Radarr)',
                                'size': os.path.getsize(full_path) if os.path.exists(full_path) else 0
                            })
                elif len(mkv_like) == 1 and is_wrong_genre:
                    vid = mkv_like[0]
                    full_path = os.path.join(movie_path, vid)
                    duplicates.append({
                        'movie': movie_folder, 'title': movie_title,
                        'genre': genre_folder, 'file': vid, 'path': full_path,
                        'isOfficial': vid == official, 'inSource': True, 'wrongGenre': True,
                        'type': 'wrong_genre',
                        'reason': f'Mauvais genre ! Devrait être dans : {", ".join(sorted(allowed_folders))}',
                        'correctFolders': list(allowed_folders),
                        'size': os.path.getsize(full_path) if os.path.exists(full_path) else 0
                    })

        return duplicates
    except Exception as e:
        print(f"Erreur detect_duplicates: {e}")
        import traceback
        traceback.print_exc()
        return []


# --- JELLYSTAT ---

def get_jellystat_history(config):
    """Récupère tout l'historique de visionnage depuis Jellystat.
    Retourne un dict { titre_lower: [date_str, ...] } pour les films."""
    jellystat_url = config.get('jellystatUrl', '').rstrip('/')
    jellystat_key = config.get('jellystatApiKey', '')
    if not jellystat_url or not jellystat_key:
        return {}
    try:
        resp = requests.get(
            f"{jellystat_url}/api/getItemsPlaybackActivity",
            headers={"api-key": jellystat_key},
            timeout=30
        )
        resp.raise_for_status()
        raw = resp.json()
        # La réponse peut être une liste ou un dict avec une clé data/results
        items = raw if isinstance(raw, list) else raw.get('data', raw.get('results', []))
        history = {}

        # ⚡ Bolt Optimization: Pre-compile regex outside the loop to avoid redundant O(N) evaluation
        import re
        year_pattern = re.compile(r'\s*\(\d{4}\)$')

        for item in items:
            # Nom du film — plusieurs variantes de champ selon la version Jellystat
            name = (
                item.get('NomElement') or
                item.get('ItemName') or
                item.get('Name') or
                item.get('EpisodeName') or ''
            ).strip()
            # Date de visionnage
            date_str = (
                item.get('ActivityDateInserted') or
                item.get('DateEcoute') or
                item.get('Date') or
                item.get('PlaybackStart') or ''
            )
            # Type : on ne garde que les films
            item_type = (
                item.get('Type') or
                item.get('ItemType') or
                item.get('MediaType') or ''
            ).lower()
            if name and ('episode' not in item_type and 'series' not in item_type):
                clean_name = year_pattern.sub('', name).strip().lower()
                history.setdefault(clean_name, []).append(date_str)
                raw_key = name.lower()
                if raw_key != clean_name:
                    history.setdefault(raw_key, []).append(date_str)
        print(f"[JELLYSTAT] {len(history)} titre(s) avec historique")
        return history
    except requests.exceptions.HTTPError as e:
        if e.response.status_code == 401:
            print(f"[JELLYSTAT] Erreur 401: Non autorisé. Veuillez vérifier la clé API Jellystat.")
        else:
            print(f"[JELLYSTAT] Erreur HTTP: {e}")
        return {}
    except Exception as e:
        print(f"[JELLYSTAT] Erreur: {e}")
        return {}



import threading
def start_sync_thread():
    threading.Thread(target=sync_database, daemon=True).start()

# Sync on startup
start_sync_thread()

# --- SECURITY HEADERS ---
@app.after_request
def add_security_headers(response):
    response.headers['X-Content-Type-Options'] = 'nosniff'
    response.headers['X-Frame-Options'] = 'SAMEORIGIN'
    response.headers['X-XSS-Protection'] = '1; mode=block'
    return response

# --- ROUTES ---

@app.route('/')
def index():
    return send_from_directory(TEMPLATE_DIR, 'index.html')


@app.route('/api/settings', methods=['GET', 'POST'])
def settings():
    import copy
    secrets = ['radarrApiKey', 'sonarrApiKey', 'tmdbApiKey', 'webhookSecret', 'jellystatApiKey']

    if request.method == 'POST':
        new_config = request.json or {}
        old_config = load_config()
        for key in secrets:
            if new_config.get(key) == '********':
                new_config[key] = old_config.get(key, '')
        save_config(new_config)
        return jsonify({"status": "ok"})

    config = load_config()
    safe_config = copy.deepcopy(config)
    for key in secrets:
        if safe_config.get(key):
            safe_config[key] = '********'
    return jsonify(safe_config)


@app.route('/api/genres', methods=['GET'])
def get_all_genres():
    config = load_config()
    try:
        all_genres = set()
        # ⚡ Bolt Optimization: Prefer querying local SQLite cache to avoid blocking external API calls
        try:
            conn = get_db_connection()
            cursor = conn.cursor()
            cursor.execute('SELECT genres FROM movies WHERE genres IS NOT NULL AND genres != "[]"')
            for row in cursor.fetchall():
                try:
                    genres = json.loads(row['genres'])
                    for g in genres:
                        if g:
                            all_genres.add(g)
                except Exception:
                    pass
            conn.close()
        except Exception as e:
            print(f"[GENRES DB] Erreur: {e}")

        if not all_genres:
            response = requests.get(
                f"{config['radarrUrl']}/api/v3/movie",
                headers={"X-Api-Key": config['radarrApiKey']},
                timeout=30
            )
            response.raise_for_status()
            for movie in response.json():
                for genre in movie.get('genres', []):
                    all_genres.add(genre['name'] if isinstance(genre, dict) else genre)

        current_mapping = config.get('genreMapping', {})
        return jsonify([
            {
                'name': genre,
                'enabled': current_mapping.get(genre, {}).get('enabled', False),
                'folder': current_mapping.get(genre, {}).get('folder', genre)
            }
            for genre in sorted(all_genres)
        ])
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/studios', methods=['GET'])
def get_all_studios():
    config = load_config()
    try:
        all_studios = set()
        tmdb_ids_missing = []

        # ⚡ Bolt Optimization: Prefer querying local SQLite cache to avoid blocking external API calls
        try:
            conn = get_db_connection()
            cursor = conn.cursor()
            cursor.execute('SELECT studio, tmdb_id FROM movies')
            for row in cursor.fetchall():
                studio = (row['studio'] or '').strip()
                if studio:
                    all_studios.add(studio)
                elif config.get('tmdbApiKey') and row['tmdb_id']:
                    tmdb_ids_missing.append(row['tmdb_id'])
            conn.close()
        except Exception as e:
            print(f"[STUDIOS DB] Erreur: {e}")

        # Primary fallback: Radarr if local db is empty
        if not all_studios:
            response = requests.get(
                f"{config['radarrUrl']}/api/v3/movie",
                headers={"X-Api-Key": config['radarrApiKey']},
                timeout=30
            )
            response.raise_for_status()
            movies_data = response.json()
            tmdb_ids_missing = []

            for movie in movies_data:
                studio = movie.get('studio', '').strip()
                if studio:
                    all_studios.add(studio)
                elif config.get('tmdbApiKey') and movie.get('tmdbId'):
                    tmdb_ids_missing.append(movie['tmdbId'])

        # Fallback: TMDB for movies without studio in Radarr
        if tmdb_ids_missing and config.get('tmdbApiKey'):
            for tmdb_id in tmdb_ids_missing[:50]:  # limit to avoid rate limiting
                try:
                    tmdb_resp = requests.get(
                        f"https://api.themoviedb.org/3/movie/{tmdb_id}",
                        params={"api_key": config['tmdbApiKey']},
                        timeout=10
                    )
                    if tmdb_resp.ok:
                        companies = tmdb_resp.json().get('production_companies', [])
                        for company in companies:
                            name = company.get('name', '').strip()
                            if name:
                                all_studios.add(name)
                except Exception:
                    pass

        current_mapping = config.get('studioMapping', {})
        return jsonify([
            {
                'name': studio,
                'enabled': current_mapping.get(studio, {}).get('enabled', False),
                'folder': current_mapping.get(studio, {}).get('folder', studio)
            }
            for studio in sorted(all_studios)
        ])
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/scan', methods=['POST'])
def scan():
    config = load_config()
    try:
        return jsonify({"status": "success", "hardlinks": get_hardlink_status(config)})
    except Exception as e:
        return jsonify({"error": str(e)}), 500





@app.route('/api/status', methods=['GET'])
def get_status():
    force = request.args.get('force', 'false').lower() == 'true'
    config = load_config()

    if force:
        try:
            sync_database(config, throw_on_error=True)
        except Exception as e:
            return jsonify({"error": f"Erreur de synchronisation avec Radarr: {str(e)}"}), 500

    conn = get_db_connection()
    cursor = conn.cursor()

    cursor.execute('SELECT * FROM movies ORDER BY added_time DESC')
    movies = cursor.fetchall()

    # ⚡ Bolt Optimization: Fix N+1 query problem by batch fetching all hardlinks
    cursor.execute('SELECT * FROM hardlinks')
    all_hls = cursor.fetchall()
    hardlinks_by_movie = {}
    for h in all_hls:
        mf = h['movie_folder']
        if mf not in hardlinks_by_movie:
            hardlinks_by_movie[mf] = []
        hardlinks_by_movie[mf].append({
            "genre": h['genre'],
            "folder": h['folder'],
            "found": h['found'],
            "total": h['total'],
            "exists": bool(h['exists_bool']),
            "type": h['type']
        })

    result = []
    jellystat_enabled = bool(config.get('jellystatUrl') and config.get('jellystatApiKey'))

    for m in movies:
        folder_name = m['folder_name']
        hardlinks = hardlinks_by_movie.get(folder_name, [])

        result.append({
            "title": m['title'],
            "path": m['path'],
            "folderName": folder_name,
            "poster": m['poster'],
            "genres": json.loads(m['genres']) if m['genres'] else [],
            "studio": m['studio'],
            "platforms": json.loads(m['platforms']) if m['platforms'] else [],
            "hardlinks": hardlinks,
            "addedTime": m['added_time'],
            "addedToRadarr": m['added_to_radarr'],
            "fileSize": m['file_size'],
            "tmdbId": m['tmdb_id'],
            "watchCount": m['watch_count'],
            "watchDates": json.loads(m['watch_dates']) if m['watch_dates'] else [],
            "jellystatEnabled": jellystat_enabled
        })

    conn.close()
    return jsonify(result)

@app.route('/api/series-issues', methods=['GET'])
def get_series_issues():
    config = load_config()
    try:
        issues = detect_series_issues(config)
        if issues:
            append_log("warning", "series",
                       f"Scan séries — {len(issues)} orpheline(s) détectée(s)",
                       {"series": [i["series"] for i in issues]})
        else:
            append_log("success", "series", "Scan séries — aucune orpheline détectée")
        return jsonify(issues)
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/delete-series', methods=['POST'])
def delete_series():
    import shutil
    data = request.json or {}
    series_path = data.get('path', '')
    series_name = data.get('name', os.path.basename(series_path))

    config = load_config()
    if not is_safe_path(series_path, config):
        append_log("warning", "security", f"Tentative de suppression de chemin non autorisé: {series_path}")
        return jsonify({"error": "Chemin non autorisé"}), 403

    try:
        if series_path and os.path.isdir(series_path):
            shutil.rmtree(series_path)
            append_log("success", "delete", f"Série supprimée : {series_name}", {"path": series_path})
            return jsonify({"status": "ok", "message": f"Supprimé: {series_path}"})
        return jsonify({"error": "Dossier non trouvé"}), 404
    except Exception as e:
        append_log("error", "delete", f"Erreur suppression série {series_name}: {e}")
        return jsonify({"error": str(e)}), 500


@app.route('/api/delete-all-series', methods=['POST'])
def delete_all_series():
    import shutil
    config = load_config()
    try:
        issues = detect_series_issues(config)
        success, errors = [], []
        for issue in issues:
            try:
                if os.path.isdir(issue['path']):
                    shutil.rmtree(issue['path'])
                    success.append(issue['series'])
                else:
                    errors.append(f"Non trouvé: {issue['series']}")
            except Exception as e:
                errors.append(f"Erreur {issue['series']}: {e}")
        if success:
            append_log("success", "delete",
                       f"{len(success)} série(s) orpheline(s) supprimée(s)",
                       {"deleted": success, "errors": errors})
        return jsonify({"status": "ok", "deleted": len(success),
                        "errors": len(errors), "details": {"success": success, "errors": errors}})
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/duplicates', methods=['GET'])
def get_duplicates():
    config = load_config()
    try:
        dups = detect_duplicates(config)
        if dups:
            append_log("warning", "scan",
                       f"Scan films — {len(dups)} problème(s) détecté(s)",
                       {"orphans": sum(1 for d in dups if d["type"] == "orphan"),
                        "duplicates": sum(1 for d in dups if d["type"] == "duplicate"),
                        "wrong_genre": sum(1 for d in dups if d["type"] == "wrong_genre")})
        else:
            append_log("success", "scan", "Scan films — aucun problème détecté")
        return jsonify(dups)
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/delete-file', methods=['POST'])
def delete_file():
    data = request.json or {}
    file_path = data.get('path', '')

    config = load_config()
    if not is_safe_path(file_path, config):
        append_log("warning", "security", f"Tentative de suppression de chemin non autorisé: {file_path}")
        return jsonify({"error": "Chemin non autorisé"}), 403

    try:
        if file_path and os.path.exists(file_path):
            os.remove(file_path)
            parent = os.path.dirname(file_path)
            # Explicitly validate the derived parent directory before deletion to prevent unintended removal of application root folders (e.g., attacker passing <root>/dummy.txt)
            if os.path.isdir(parent) and not os.listdir(parent) and is_safe_path(parent, config):
                os.rmdir(parent)
            append_log("success", "delete", f"Fichier supprimé : {os.path.basename(file_path)}", {"path": file_path})
            return jsonify({"status": "ok"})
        return jsonify({"error": "Fichier non trouvé"}), 404
    except Exception as e:
        append_log("error", "delete", f"Erreur suppression fichier: {e}")
        return jsonify({"error": str(e)}), 500


@app.route('/api/delete-duplicates', methods=['POST'])
def delete_duplicates():
    data = request.json or {}
    file_paths = data.get('paths', [])
    if not file_paths:
        return jsonify({"error": "Aucun fichier"}), 400

    config = load_config()
    for file_path in file_paths:
        if not is_safe_path(file_path, config):
            append_log("warning", "security", f"Tentative de suppression de chemin non autorisé: {file_path}")
            return jsonify({"error": "Chemin non autorisé"}), 403

    success, errors = [], []
    for file_path in file_paths:
        try:
            if file_path and os.path.exists(file_path):
                os.remove(file_path)
                success.append(file_path)
                parent = os.path.dirname(file_path)
                # Explicitly validate the derived parent directory before deletion to prevent unintended removal of application root folders (e.g., attacker passing <root>/dummy.txt)
                if os.path.isdir(parent) and not os.listdir(parent) and is_safe_path(parent, config):
                    os.rmdir(parent)
            else:
                errors.append(f"Non trouvé: {file_path}")
        except Exception as e:
            errors.append(f"Erreur {file_path}: {e}")

    if success:
        append_log("success", "delete",
                   f"{len(success)} fichier(s) supprimé(s)",
                   {"count": len(success), "errors": len(errors)})
    return jsonify({"status": "ok", "deleted": len(success), "errors": len(errors),
                    "details": {"success": success, "errors": errors}})


@app.route('/api/delete-issues', methods=['POST'])
def delete_issues():
    import shutil
    data = request.json or {}
    issues = data.get('issues', [])
    config = load_config()
    media_root = config.get('mediaRoot', '')

    if not media_root or not os.path.isdir(media_root):
        return jsonify({"error": "mediaRoot non configuré"}), 500

    deleted = 0
    errors = []

    for issue in issues:
        issue_type = issue.get('type')
        issue_path = issue.get('path')
        if not issue_path or not is_safe_path(issue_path, config):
            errors.append(f"Chemin invalide: {issue_path}")
            continue

        try:
            if issue_type == 'duplicate':
                # Remove just the file
                if os.path.isfile(issue_path):
                    os.remove(issue_path)
                    deleted += 1
            elif issue_type in ['orphan', 'wrong_genre']:
                # Remove the directory containing the file
                target_dir = os.path.dirname(issue_path)

                # Ensure we don't delete any of the configured roots directly
                is_root_dir = False
                target_real = os.path.realpath(target_dir)
                for k in ['mediaRoot', 'sourceRoot', 'seriesSourceRoot', 'seriesCheckRoot']:
                    root_val = config.get(k)
                    if root_val and os.path.realpath(root_val) == target_real:
                        is_root_dir = True
                        break

                if is_root_dir:
                    errors.append(f"Erreur de sécurité sur {issue_path}: Impossible de supprimer un dossier racine {target_dir}")
                    continue

                # Ensure target_dir is safe before deletion
                if not is_safe_path(target_dir, config):
                    errors.append(f"Erreur de sécurité sur {issue_path}: Impossible de supprimer {target_dir}")
                    continue
                if os.path.isdir(target_dir):
                    shutil.rmtree(target_dir)
                    deleted += 1
        except Exception as e:
            errors.append(f"Erreur sur {issue_path}: {str(e)}")

    if errors:
        append_log("warning", "delete", f"Suppression avec des erreurs ({deleted} OK, {len(errors)} erreurs)")
        return jsonify({"status": "partial", "deleted": deleted, "errors": errors}), 207

    append_log("success", "delete", f"{deleted} problème(s) supprimé(s)")
    return jsonify({"status": "ok", "deleted": deleted})


@app.route('/api/delete-movie', methods=['POST'])
def delete_movie():
    """Supprime un film : dossier source (A trier) + tous les hardlinks dans les dossiers genre."""
    import shutil
    data = request.json or {}
    source_path = data.get('sourcePath', '')
    folder_name = data.get('folderName', '') or (os.path.basename(source_path) if source_path else '')
    title = data.get('title', folder_name)
    config = load_config()
    media_root = config.get('mediaRoot', '')

    if source_path and not is_safe_path(source_path, config):
        append_log("warning", "security", f"Tentative de suppression de chemin non autorisé: {source_path}")
        return jsonify({"error": "Chemin non autorisé"}), 403

    deleted = []
    errors = []

    # 1. Suppression du dossier source
    if source_path and os.path.isdir(source_path):
        try:
            shutil.rmtree(source_path)
            deleted.append(source_path)
        except Exception as e:
            errors.append(f"Source '{source_path}': {e}")
    elif source_path:
        errors.append(f"Source non trouvée: {source_path}")

    # 2. Suppression des hardlinks dans chaque sous-dossier genre de mediaRoot
    if folder_name and media_root and os.path.isdir(media_root):
        for genre_folder in os.listdir(media_root):
            genre_path = os.path.join(media_root, genre_folder)
            if not os.path.isdir(genre_path) or genre_folder == os.path.basename(config.get('sourceRoot', '')):
                continue
            movie_genre_path = os.path.join(genre_path, folder_name)
            if not is_safe_path(movie_genre_path, config):
                errors.append(f"Hardlink '{genre_folder}/{folder_name}': Chemin non autorisé")
                continue
            if os.path.isdir(movie_genre_path):
                try:
                    shutil.rmtree(movie_genre_path)
                    deleted.append(movie_genre_path)
                except Exception as e:
                    errors.append(f"Hardlink '{genre_folder}/{folder_name}': {e}")

    if deleted:
        append_log("success", "delete",
                   f"Film supprimé (source + hardlinks) : {title}",
                   {"deleted": deleted, "errors": errors, "count": len(deleted)})
        return jsonify({"status": "ok", "deleted": deleted, "errors": errors})

    append_log("error", "delete", f"Suppression film échouée : {title}", {"errors": errors})
    return jsonify({"error": "Aucun dossier supprimé", "errors": errors}), 404


@app.route('/api/run', methods=['POST'])
def run_action():
    start_sync_thread()  # Sync DB in background
    data = request.json or {}
    config = load_config()
    movie_paths = data.get('movie_paths', [])

    if not movie_paths:
        mp = data.get('movie_path', '')
        result = execute_hardlinks(config, mp, data.get('genres', ''))
        create_platform_hardlinks(config, mp)
        return jsonify(result)

    results = []
    for mp in movie_paths:
        r = execute_hardlinks(config, mp)
        create_platform_hardlinks(config, mp)
        results.append({"movie": os.path.basename(mp), **r})
    return jsonify({"status": "ok", "results": results})


@app.route('/api/run-all', methods=['POST'])
def run_all():
    start_sync_thread()  # Sync DB in background
    config = load_config()
    result = execute_hardlinks(config)
    create_platform_hardlinks(config)
    return jsonify(result)


@app.route('/api/run-by-genre', methods=['POST'])
def run_by_genre():
    start_sync_thread()  # Sync DB in background
    data = request.json or {}
    genres = data.get('genres', [])
    if not genres:
        return jsonify({"error": "Aucun genre"}), 400
    config = load_config()
    results = [{"genre": g, **execute_hardlinks(config, '', g)} for g in genres]
    return jsonify({"status": "ok", "results": results})


@app.route('/api/run-by-studio', methods=['POST'])
def run_by_studio():
    start_sync_thread()  # Sync DB in background
    data = request.json or {}
    studios = data.get('studios', [])
    if not studios:
        return jsonify({"error": "Aucun studio"}), 400
    config = load_config()
    results = [{"studio": s, **execute_hardlinks(config, '', '', s)} for s in studios]
    return jsonify({"status": "ok", "results": results})


@app.route('/api/webhook/jellyfin', methods=['POST'])
def jellyfin_webhook():
    config = load_config()
    if not config.get('webhookEnabled', False):
        return jsonify({"error": "Webhook désactivé"}), 403
    secret = config.get('webhookSecret', '')
    if secret:
        header_secret = request.headers.get('X-Webhook-Secret', '')
        if not hmac.compare_digest(header_secret, secret):
            return jsonify({"error": "Secret invalide"}), 403
    try:
        data = request.json
        notif_type = data.get('NotificationType', '')
        if notif_type in ['ItemAdded', 'MovieAdded']:
            item = data.get('Item', {})
            item_path = item.get('Path', '')
            append_log("info", "webhook", f"Webhook Jellyfin reçu : {item.get('Name', '?')} ({notif_type})")
            time.sleep(5)
            movie_path = os.path.join(config['sourceRoot'],
                                      os.path.basename(os.path.dirname(item_path))) if item_path else ''
            result = execute_hardlinks(config, movie_path)
            return jsonify({"status": "ok", "message": f"Hardlinks créés pour {item.get('Name','')}", "result": result})
        return jsonify({"status": "ignored"})
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/webhook/radarr', methods=['POST'])
def radarr_webhook():
    config = load_config()
    if not config.get('webhookEnabled', False):
        return jsonify({"error": "Webhook désactivé"}), 403
    secret = config.get('webhookSecret', '')
    if secret:
        header_secret = request.headers.get('X-Webhook-Secret', '')
        if not hmac.compare_digest(header_secret, secret):
            return jsonify({"error": "Secret invalide"}), 403
    try:
        data = request.json
        event_type = data.get('eventType', '')
        if event_type in ['Download', 'Rename', 'MovieFileDelete']:
            movie = data.get('movie', {})
            append_log("info", "webhook",
                       f"Webhook Radarr reçu : {movie.get('title', '?')} ({event_type})")
            time.sleep(5)
            folder_name = os.path.basename(movie.get('folderPath', ''))
            movie_path = os.path.join(config['sourceRoot'], folder_name)
            result = execute_hardlinks(config, movie_path)
            return jsonify({"status": "ok", "message": f"Hardlinks créés pour {movie.get('title','')}", "result": result})
        return jsonify({"status": "ignored"})
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/cron/status', methods=['GET'])
def cron_status():
    jobs = scheduler.get_jobs()
    return jsonify({
        "enabled": len(jobs) > 0,
        "jobs": [{
            "id": job.id,
            "next_run": job.next_run_time.isoformat() if job.next_run_time else None,
            "trigger": str(job.trigger)
        } for job in jobs]
    })


@app.route('/api/cron/trigger', methods=['POST'])
def trigger_cron():
    try:
        cron_job_handler()
        return jsonify({"status": "ok"})
    except Exception as e:
        return jsonify({"error": str(e)}), 500


@app.route('/api/cron/series-trigger', methods=['POST'])
def trigger_series_cron():
    try:
        series_cron_handler()
        return jsonify({"status": "ok"})
    except Exception as e:
        return jsonify({"error": str(e)}), 500


# --- LOGS API ---

@app.route('/api/logs', methods=['GET'])
def get_logs():
    logs = load_logs()
    level = request.args.get('level', '')
    category = request.args.get('category', '')
    limit = min(int(request.args.get('limit', 200)), 1000)

    if level:
        logs = [l for l in logs if l.get('level') == level]
    if category:
        logs = [l for l in logs if l.get('category') == category]

    # Most recent first
    return jsonify(list(reversed(logs[-limit:])))


@app.route('/api/logs', methods=['DELETE'])
def clear_logs():
    save_logs([])
    append_log("info", "scan", "Journal effacé")
    return jsonify({"status": "ok"})


# --- IGNORE API ---

@app.route('/api/ignore', methods=['GET'])
def get_ignored():
    return jsonify(load_ignored())


@app.route('/api/ignore', methods=['POST'])
def add_ignored():
    data = request.json or {}
    item_type = data.get('type', '')   # "series" or "movies"
    item_name = data.get('name', '')
    label = data.get('label', item_name)

    if not item_type or not item_name:
        return jsonify({"error": "type et name requis"}), 400

    ignored = load_ignored()
    if item_type not in ignored:
        ignored[item_type] = []
    if item_name not in ignored[item_type]:
        ignored[item_type].append(item_name)
        save_ignored(ignored)
        append_log("info", "ignore",
                   f"{'Série' if item_type == 'series' else 'Film'} ignoré(e) : {label}")
    return jsonify({"status": "ok", "ignored": ignored})


@app.route('/api/ignore/<item_type>/<path:item_name>', methods=['DELETE'])
def remove_ignored(item_type, item_name):
    ignored = load_ignored()
    if item_type in ignored and item_name in ignored[item_type]:
        ignored[item_type].remove(item_name)
        save_ignored(ignored)
        append_log("info", "ignore",
                   f"{'Série' if item_type == 'series' else 'Film'} retiré(e) de la liste d'exclusion : {item_name}")
    return jsonify({"status": "ok", "ignored": ignored})


@app.route('/api/platforms', methods=['GET'])
def get_all_platforms():
    """Returns all unique streaming platforms for the library (from TMDB watch providers)."""
    config = load_config()
    tmdb_api_key = config.get('tmdbApiKey', '')
    if not tmdb_api_key:
        return jsonify([])

    all_platforms = set()

    # ⚡ Bolt Optimization: Prefer querying local SQLite cache to avoid blocking external API calls
    try:
        conn = get_db_connection()
        cursor = conn.cursor()
        cursor.execute('SELECT platforms FROM movies WHERE platforms IS NOT NULL AND platforms != "[]"')
        for row in cursor.fetchall():
            try:
                platforms = json.loads(row['platforms'])
                for p in platforms:
                    if p:
                        all_platforms.add(p)
            except Exception:
                pass
        conn.close()
    except Exception as e:
        print(f"[PLATFORMS DB] Erreur: {e}")

    if not all_platforms:
        try:
            resp = requests.get(
                f"{config['radarrUrl']}/api/v3/movie",
                headers={"X-Api-Key": config['radarrApiKey']},
                timeout=30
            )
            resp.raise_for_status()
            movies = resp.json()
        except Exception as e:
            return jsonify({"error": str(e)}), 500

        tmdb_country = config.get('tmdbCountry', 'FR')
        count = 0
        limit = 150

        for movie in movies:
            if not movie.get('hasFile') or not movie.get('tmdbId'):
                continue
            if count >= limit:
                break
            count += 1
            for p in get_movie_platforms_from_tmdb(movie['tmdbId'], tmdb_api_key, tmdb_country):
                all_platforms.add(p)

    current_mapping = config.get('platformMapping', {})
    return jsonify([
        {
            'name': p,
            'enabled': current_mapping.get(p, {}).get('enabled', False),
            'folder': current_mapping.get(p, {}).get('folder', p)
        }
        for p in sorted(all_platforms)
    ])




@app.route('/api/stats', methods=['GET'])
def get_library_stats():
    conn = get_db_connection()
    cursor = conn.cursor()

    cursor.execute('SELECT COUNT(*) as total, SUM(file_size) as total_size FROM movies')
    row = cursor.fetchone()
    total = row['total'] or 0
    total_size = row['total_size'] or 0

    # Un film est "linked" si tous ses hardlinks existent (et qu'il a des hardlinks configurés).
    # Et ce total "linked" est un peu différent, on va le recalculer :
    cursor.execute('SELECT folder_name, file_size FROM movies')
    movies = cursor.fetchall()

    # ⚡ Bolt Optimization: Fix N+1 query problem by batch fetching all hardlinks
    cursor.execute('SELECT * FROM hardlinks')
    all_hls = cursor.fetchall()
    hls_by_movie = {}
    for h in all_hls:
        mf = h['movie_folder']
        if mf not in hls_by_movie:
            hls_by_movie[mf] = []
        hls_by_movie[mf].append(h)

    total_linked = 0

    by_genre = {}
    by_studio = {}
    by_platform = {}

    for m in movies:
        hls = hls_by_movie.get(m['folder_name'], [])

        if hls and all(h['exists_bool'] for h in hls):
            total_linked += 1

        file_size = m['file_size'] or 0

        for hl in hls:
            folder = hl['folder']
            htype = hl['type']
            exists = hl['exists_bool']

            if htype == 'genre':
                if folder not in by_genre:
                    by_genre[folder] = {"name": folder, "count": 0, "size": 0, "linked": 0}
                by_genre[folder]["count"] += 1
                by_genre[folder]["size"] += file_size
                if exists:
                    by_genre[folder]["linked"] += 1
            elif htype == 'studio':
                if folder not in by_studio:
                    by_studio[folder] = {"name": folder, "count": 0, "size": 0, "linked": 0}
                by_studio[folder]["count"] += 1
                by_studio[folder]["size"] += file_size
                if exists:
                    by_studio[folder]["linked"] += 1
            elif htype == 'platform':
                if folder not in by_platform:
                    by_platform[folder] = {"name": folder, "count": 0, "size": 0, "linked": 0}
                by_platform[folder]["count"] += 1
                by_platform[folder]["size"] += file_size
                if exists:
                    by_platform[folder]["linked"] += 1

    conn.close()

    return jsonify({
        "total": total,
        "totalSize": total_size,
        "linked": total_linked,
        "missing": total - total_linked,
        "byGenre": sorted([v for v in by_genre.values() if v["count"] > 0],
                          key=lambda x: x["count"], reverse=True),
        "byStudio": sorted([v for v in by_studio.values() if v["count"] > 0],
                           key=lambda x: x["count"], reverse=True),
        "byPlatform": sorted([v for v in by_platform.values() if v["count"] > 0],
                             key=lambda x: x["count"], reverse=True),
    })

@app.route('/api/delete-hardlink', methods=['POST'])
def delete_hardlink_folder():
    """Supprime le dossier hardlink d'un film dans un dossier cible spécifique."""
    import shutil
    data = request.json or {}
    folder_name = data.get('folderName', '')
    target_folder = data.get('targetFolder', '')
    config = load_config()
    media_root = config.get('mediaRoot', '')

    if not folder_name or not target_folder or not media_root:
        return jsonify({"error": "Paramètres manquants"}), 400

    target_path = os.path.join(media_root, target_folder, folder_name)
    if not is_safe_path(target_path, config):
        append_log("warning", "security", f"Tentative de suppression de chemin non autorisé: {target_path}")
        return jsonify({"error": "Chemin non autorisé"}), 403

    try:
        if os.path.isdir(target_path):
            shutil.rmtree(target_path)
            append_log("success", "delete",
                       f"Hardlink supprimé : {folder_name} dans {target_folder}",
                       {"path": target_path})
            return jsonify({"status": "ok"})
        return jsonify({"error": "Dossier non trouvé"}), 404
    except Exception as e:
        append_log("error", "delete", f"Erreur suppression hardlink: {e}")
        return jsonify({"error": str(e)}), 500


@app.route('/api/run-by-platform', methods=['POST'])
def run_by_platform():
    start_sync_thread()  # Sync DB in background
    data = request.json or {}
    platforms = data.get('platforms', [])
    if not platforms:
        return jsonify({"error": "Aucune plateforme"}), 400
    config = load_config()
    result = create_platform_hardlinks(config)
    return jsonify({"status": "ok", "result": result})


if __name__ == '__main__':
    app.run(host='0.0.0.0', port=5000)
