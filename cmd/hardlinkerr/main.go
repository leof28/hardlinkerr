// Command hardlinkerr organises Radarr movies into Jellyfin category folders using hardlinks.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/leof28/hardlinkerr/internal/app"
	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/library"
	"github.com/leof28/hardlinkerr/internal/logger"
	"github.com/leof28/hardlinkerr/internal/scheduler"
	"github.com/leof28/hardlinkerr/internal/web"
)

var version = "2.0.0"

const usage = `hardlinkerr — rangées Jellyfin par hardlinks

Usage :
  hardlinkerr [options] serve                 interface web + cron + webhooks (par défaut)
  hardlinkerr [options] sync [--movie DOSSIER] scan + création des hardlinks (+ nettoyage si mode auto)
  hardlinkerr [options] analyze               scan sans aucune modification, affiche le résumé
  hardlinkerr [options] cleanup [--apply]     liste les orphelins ; --apply les supprime
  hardlinkerr [options] status                état des hardlinks par film (TSV)
  hardlinkerr version

Options :
`

func main() {
	configPath := flag.String("config", "", "chemin vers config.json (ou ancien config.yaml)")
	logLevel := flag.String("log-level", envOr("LOG_LEVEL", "INFO"), "DEBUG|INFO|WARN|ERROR")
	logFormat := flag.String("log-format", envOr("LOG_FORMAT", "console"), "json|console")
	dryRun := flag.Bool("dry-run", false, "simulation : n'écrit rien sur le disque")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage); flag.PrintDefaults() }
	flag.Parse()

	log := logger.Setup(*logLevel, *logFormat)
	args := flag.Args()
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	if cmd == "healthcheck" { // used by the Docker HEALTHCHECK (no curl in distroless)
		addr := envOr("LISTEN_ADDR", ":5000")
		if strings.HasPrefix(addr, ":") {
			addr = "127.0.0.1" + addr
		}
		c := http.Client{Timeout: 4 * time.Second}
		resp, err := c.Get("http://" + addr + "/api/health")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}

	store, err := config.Load(*configPath)
	if err != nil {
		log.Error("configuration", "err", err)
		os.Exit(1)
	}
	a := app.New(store, log, *dryRun)
	a.Version = version

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = serve(ctx, a, log)
	case "sync":
		fs := flag.NewFlagSet("sync", flag.ExitOnError)
		movie := fs.String("movie", "", "nom du dossier d'un film (synchro ciblée)")
		_ = fs.Parse(args)
		opt := app.SyncOptions{Trigger: "cli", Link: true, Clean: true}
		if *movie != "" {
			opt.Folders = []string{*movie}
		}
		var summary string
		summary, err = a.Sync(ctx, cliProgress(), opt)
		fmt.Fprintln(os.Stderr)
		fmt.Println(summary)
	case "analyze":
		var summary string
		summary, err = a.Sync(ctx, cliProgress(), app.SyncOptions{Trigger: "cli"})
		fmt.Fprintln(os.Stderr)
		if err == nil {
			_, plan := a.Snapshot()
			fmt.Println(summary)
			fmt.Printf("Complets: %d  À lier: %d  Sans rangée: %d  Hardlinks manquants: %d  À nettoyer: %d\n",
				plan.Stats.Complete, plan.Stats.Partial+plan.Stats.Missing, plan.Stats.Uncategorized, len(plan.Links), len(plan.Issues))
		}
	case "cleanup":
		fs := flag.NewFlagSet("cleanup", flag.ExitOnError)
		apply := fs.Bool("apply", false, "supprimer réellement (sinon liste seulement)")
		_ = fs.Parse(args)
		err = cleanup(ctx, a, *apply)
	case "status":
		if _, err = a.Sync(ctx, nil, app.SyncOptions{Trigger: "cli"}); err == nil {
			_, plan := a.Snapshot()
			for _, v := range plan.Views {
				for _, t := range v.Targets {
					fmt.Printf("%s\t%s\t%d/%d\t%s\n", v.SourceDir, t.Folder, t.Have, t.Want, t.State)
				}
			}
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		log.Error(cmd, "err", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, a *app.App, log *slog.Logger) error {
	cfg := a.Cfg.Get()
	sched := scheduler.New(log, scheduler.Runner{
		Movies: func() {
			if err := a.StartSync(app.SyncOptions{Trigger: "cron", Link: true, Clean: true}); err != nil {
				log.Warn("cron films ignoré", "err", err)
			}
		},
		Series: func() {
			if err := a.StartSeriesCheck("cron"); err != nil {
				log.Warn("cron séries ignoré", "err", err)
			}
		},
		Purge: func() { _, _ = a.PurgeTrash(false) },
	})
	sched.Setup(cfg)
	defer sched.Stop()

	srv, err := web.New(a, sched)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Refresh data in the background at startup (read-only analysis), the UI
	// is usable immediately with the persisted state.
	if cfg.RadarrConfigured() {
		go func() {
			time.Sleep(2 * time.Second)
			_ = a.StartSync(app.SyncOptions{Trigger: "démarrage"})
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("hardlinkerr démarré", "version", version, "adresse", cfg.ListenAddr, "config", a.Cfg.Path(), "simulation", a.DryRun)
		errCh <- httpSrv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Info("arrêt en cours")
		a.Jobs.Cancel()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(sctx)
	}
}

func cleanup(ctx context.Context, a *app.App, apply bool) error {
	if _, err := a.Sync(ctx, cliProgress(), app.SyncOptions{Trigger: "cli"}); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr)
	ix, plan := a.Snapshot()
	for _, iss := range plan.Issues {
		fmt.Printf("%-16s %s\t%s\n", library.IssueLabel(iss.Type), iss.Path, iss.Reason)
	}
	fmt.Printf("%d élément(s) à nettoyer\n", len(plan.Issues))
	if !apply || len(plan.Issues) == 0 {
		return nil
	}
	cfg := a.Cfg.Get()
	if err := library.SafetyCheck(ix, plan, cfg.Cleanup.SafetyPercent); err != nil {
		return err
	}
	ex := &library.Executor{Cfg: cfg, Log: a.Log, DryRun: a.DryRun}
	r := ex.Clean(ctx, plan.Issues)
	fmt.Printf("%d nettoyé(s), %d erreur(s), %s\n", r.Done, r.Errors, app.HumanBytes(r.Bytes))
	for _, s := range r.Samples {
		fmt.Println("  !", s)
	}
	return nil
}

func cliProgress() func(string, int, int) {
	last := time.Time{}
	return func(phase string, done, total int) {
		if time.Since(last) < 150*time.Millisecond && done != total {
			return
		}
		last = time.Now()
		if total > 0 {
			fmt.Fprintf(os.Stderr, "\r\033[K%s %d/%d", phase, done, total)
		} else {
			fmt.Fprintf(os.Stderr, "\r\033[K%s…", phase)
		}
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
