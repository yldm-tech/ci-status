package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/yldm-tech/ci-status/internal/api"
	"github.com/yldm-tech/ci-status/internal/config"
	"github.com/yldm-tech/ci-status/internal/github"
	"github.com/yldm-tech/ci-status/internal/ingest"
	"github.com/yldm-tech/ci-status/internal/store"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.DatabaseURL == "" {
		log.Fatal("DATABASE_URL is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		log.Fatal(err)
	}

	service := ingest.New(github.New(cfg.GitHubToken), db, ingest.Options{
		MaxPages:        cfg.SyncMaxPages,
		ProjectTimeout:  cfg.SyncTimeout,
		ProjectsPerTick: cfg.SyncProjectLimit,
		JobsPerProject:  cfg.JobsPerProject,
		AllowPrivate:    cfg.AllowPrivateRepos,
	})

	webDir := os.Getenv("WEB_DIR")
	if webDir == "" {
		webDir = "web/dist/site"
	}
	if _, err := os.Stat(webDir); err != nil {
		log.Printf("web dir %q not found; build the frontend with make web-build", webDir)
	}

	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.New(db, webDir).WithOrg(cfg.DemoOrg).WithSyncInterval(cfg.SyncInterval).WithPrivate(cfg.AllowPrivateRepos).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if err := serve(ctx, server, func(ctx context.Context) { runSync(ctx, cfg, service) }); err != nil {
		db.Close()
		log.Fatalf("serve: %v", err)
	}
}

// serve runs the HTTP server and the sync loop until ctx is done or the server fails. It returns only after the sync loop has stopped, so an in-flight sync can record its result before the database is closed, and it returns the server's error so a failed listen exits non-zero.
func serve(ctx context.Context, server *http.Server, syncLoop func(context.Context)) error {
	syncCtx, cancelSync := context.WithCancel(ctx)
	defer cancelSync()
	var syncs sync.WaitGroup
	syncs.Go(func() { syncLoop(syncCtx) })

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("listening on %s", server.Addr)
		serveErr <- server.ListenAndServe()
	}()

	var err error
	select {
	case <-ctx.Done():
	case err = <-serveErr:
	}
	cancelSync()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		log.Printf("shutdown: %v", shutdownErr)
	}
	syncs.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runSync(ctx context.Context, cfg config.Config, service *ingest.Service) {
	if cfg.GitHubToken == "" {
		log.Printf("GITHUB_TOKEN is empty; periodic sync is disabled")
		return
	}
	sync := func() {
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute+time.Duration(service.MaxProjectsPerTick())*cfg.SyncTimeout)
		defer cancel()
		results := service.RunOnce(runCtx, []string{cfg.DemoOrg})
		for _, result := range results {
			log.Printf("sync %s: status=%s pages=%d requests=%d seen=%d inserted=%d updated=%d error=%q",
				result.ProjectFullName, result.Status, result.Pages, result.Requests,
				result.RunsSeen, result.RunsInserted, result.RunsUpdated, result.Error)
		}
	}
	sync()

	ticker := time.NewTicker(cfg.SyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sync()
		}
	}
}
