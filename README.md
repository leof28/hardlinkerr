# hardlinkerr

Range automatiquement les films Radarr dans des **dossiers de genre, de studio ou de plateforme** grâce à des hardlinks, pour que chaque dossier devienne **une rangée sur l'accueil Jellyfin**, sans dupliquer un seul octet. Il nettoie aussi les hardlinks devenus orphelins.

```text
/media/movies/A trier/Matrix (1999)/Matrix.mkv   ← fichier source (Radarr)
/media/movies/Sci-Fi/Matrix (1999)/Matrix.mkv    ← hardlink → rangée « Sci-Fi »
/media/movies/Action/Matrix (1999)/Matrix.mkv    ← hardlink → rangée « Action »
```

![Accueil : aperçu des rangées Jellyfin](docs/apercu-rangees.png)

> Les suppressions sont réelles. Le mode manuel et la quarantaine sont activés par défaut : testez d'abord avec `--dry-run`.

## Ce qu'il fait

- **Crée les hardlinks** du fichier vidéo officiel Radarr (+ sous-titres, nfo, images) dans chaque dossier mappé. Le remplacement est atomique et l'erreur EXDEV est détectée.
- **Détecte et nettoie** :
  - *Source supprimée* : le film n'est plus dans « A trier » ;
  - *Ancienne version* : Radarr a remplacé le fichier (upgrade), l'ancien lien traîne encore ;
  - *Doublon* : vidéo liée à un fichier source qui n'est pas le fichier officiel ;
  - *Mauvais dossier* : le genre, le studio ou la plateforme a changé, ou le mapping a été désactivé ;
  - *Inconnu de Radarr* / *Sans fichier Radarr*.
  - *Dossier sans vidéo* : dossier (dans « A trier » ou une rangée) qui ne contient plus que des métadonnées (`movie.nfo`, `folder.jpg`…). Un dossier contenant un sous-dossier ou un fichier inconnu, ou modifié il y a moins de 2 h, n'est jamais proposé.
- **Nettoyage manuel ou automatique**, au choix dans l'interface. Une **quarantaine** (`.hardlinkerr-trash`, ignorée par Jellyfin) est purgée après N jours, et un **garde-fou** bloque le mode auto si une part anormale de la bibliothèque serait supprimée (source démontée, Radarr en panne…).
- Séries orphelines (Sonarr + dossier Check), historique Jellystat, plateformes de streaming TMDB (cache expirant).
- **Visionnage (Tracearr + Jellyseerr)** : pour chaque film, qui l'a vu, combien de temps, jusqu'où (film abandonné à 41 %…), et si **le demandeur** l'a regardé. Filtres « Jamais vus », « Abandonnés » et « Pas vus par le demandeur » dans la bibliothèque. Le demandeur Jellyseerr est relié à son compte Tracearr par son identifiant Jellyfin, sinon par son nom. L'historique est mis en cache : un rechargement complet par jour, puis seules les nouvelles lectures.
- Cron, webhooks Radarr/Jellyfin (synchro ciblée du film concerné, rafales regroupées), CLI.

## Performances

L'index se construit par inode, en parallèle (`workers`), avec un seul `lstat` par fichier. Le plan (liens manquants, orphelins, statistiques) est un calcul pur en mémoire, recalculé instantanément quand on modifie un mapping.

Mesuré sur 8 000 films / 21 000 fichiers : scan complet en **0,26 s** (0,6 s cache froid), 9 800 hardlinks créés en moins d'une seconde. Les données TMDB sont mises en cache et sauvegardées une seule fois par scan.

## Démarrage (Docker)

1. `cp .env.example .env` puis renseignez : `MEDIA_PATH`, `APP_PATH`, `NAS_IP`, `RADARR_API`, `UID`, `GID`.
2. `docker compose up -d --build`
3. Ouvrez `http://NAS_IP:5550`, puis dans l'ordre : **Paramètres** (Radarr), **Dossiers** (cochez les genres), **Rangées** → *Synchroniser*.

`SOURCE_ROOT` et `MEDIA_ROOT` doivent être sur **le même système de fichiers** (même dataset ZFS) et visibles par un seul montage Docker.

### Webhook Radarr

Paramètres Radarr → Connexions → Webhook : `http://NAS_IP:5550/api/webhook/radarr`, événements *Import*, *Upgrade*, *Renommage*, *Suppression*. Ajoutez l'en-tête `X-Webhook-Secret` (ou `?secret=`) si un secret est défini.

## CLI

```bash
hardlinkerr serve                       # interface + cron + webhooks (défaut)
hardlinkerr analyze                     # scan sans rien modifier, résumé
hardlinkerr sync [--movie "Dossier"]    # scan + hardlinks (+ nettoyage si mode auto)
hardlinkerr cleanup [--apply]           # liste les orphelins ; --apply les traite
hardlinkerr status                      # état par film (TSV)
```

Options : `--config PATH`, `--dry-run`, `--log-level DEBUG|INFO|WARN|ERROR`, `--log-format json|console`.

## Configuration

`config.json` dans `CONFIG_DIR` (par défaut `/app/config`) est modifié par l'interface. Un ancien `config.yaml` est migré automatiquement au premier démarrage. Les variables d'environnement l'emportent : `RADARR_URL`, `RADARR_API_KEY` (ou `API_KEY`), `SONARR_URL`, `SONARR_API_KEY`, `TMDB_API_KEY`, `JELLYSTAT_URL`, `JELLYSTAT_API_KEY`, `TRACEARR_URL`, `TRACEARR_API_KEY`, `SEERR_URL` (ou `JELLYSEERR_URL`), `SEERR_API_KEY`, `SOURCE_ROOT`, `MEDIA_ROOT`, `SERIES_SOURCE_ROOT`, `SERIES_CHECK_ROOT`, `OWNER_USER`, `OWNER_GROUP`, `LISTEN_ADDR`, `WORKERS`, `DRY_RUN`.

Voir [configs/config.example.json](configs/config.example.json).

## Depuis la v1

- Plus de SQLite : l'état est un instantané `state.json.gz`. Vous pouvez supprimer `hardlinkerr.db`.
- `platforms_cache.json` est repris dans `tmdb_cache.json` (avec expiration).
- `scanOptimization` disparaît : le scan complet est assez rapide pour tourner à chaque fois.
- Seul le fichier vidéo **officiel** Radarr est lié ; les autres vidéos du dossier source apparaissent comme *doublons*.
- `ownerUser`/`ownerGroup` s'appliquent aux dossiers créés. Changer le propriétaire d'un hardlink changerait aussi celui du fichier source.
- Interface Go + HTMX embarquée (aucun CDN, fonctionne hors ligne), mise à jour en direct par SSE.

## Développement

```bash
go test -race ./...
go build -o hardlinkerr ./cmd/hardlinkerr
./hardlinkerr --config ./configs/config.example.json --dry-run serve
```

Dépendances : bibliothèque standard + `robfig/cron`. Polices : Bricolage Grotesque et Atkinson Hyperlegible (OFL), htmx (BSD).

## Licence

MIT, voir [LICENSE](LICENSE).
