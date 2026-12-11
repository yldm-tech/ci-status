// Command sync runs one ingestion pass for local testing and demos.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/yldm-tech/ci-status/internal/config"
	"github.com/yldm-tech/ci-status/internal/github"
	"github.com/yldm-tech/ci-status/internal/ingest"
	"github.com/yldm-tech/ci-status/internal/model"
	"github.com/yldm-tech/ci-status/internal/store"
)

type projectList []string

func (p *projectList) String() string {
	return strings.Join(*p, ",")
}

func (p *projectList) Set(value string) error {
	*p = append(*p, value)
	return nil
}

func main() {
	ctx, stop := signalContext(context.Background())
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, func(token string) github.Client { return github.New(token) })
	stop()
	os.Exit(code)
}

// signalContext is cancelled by Ctrl-C or SIGTERM, so the sync in progress stops and still records its outcome and progress. Once cancelled, a second signal kills the process as usual.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx, stop
}

// run executes the command and returns its exit code: 0 on success, 1 when a sync fails, 2 for invalid arguments.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, newClient func(token string) github.Client) int {
	flags := flag.NewFlagSet("sync", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var projects projectList
	org := flags.String("org", "", "discover this org and sync its projects")
	all := flags.Bool("all", false, "sync every enabled project")
	maxPages := flags.Int("max-pages", 0, "page budget per project; 0 uses the configured default")
	timeout := flags.Duration("timeout", 5*time.Minute, "time budget per project for this run")
	jobs := flags.Int("jobs", 0, "job samples per project this run; 0 uses the configured default")
	migrateOnly := flags.Bool("migrate-only", false, "apply migrations and exit")
	asJSON := flags.Bool("json", false, "print results as JSON")
	flags.Var(&projects, "project", "sync one project, for example owner/repo; repeatable")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 {
		// Parsing stops at the first non-flag argument, so it and every flag after it would be ignored.
		fmt.Fprintf(stderr, "unexpected argument %q; use -project owner/repo\n", flags.Arg(0))
		flags.Usage()
		return 2
	}
	for _, fullName := range projects {
		// Rejected before the database is opened, so a typo never runs -org discovery or reports a missing token instead.
		if !ingest.ValidProjectName(strings.TrimSpace(fullName)) {
			fmt.Fprintf(stderr, "invalid project %q; want owner/repo\n", fullName)
			flags.Usage()
			return 2
		}
	}
	logger := log.New(stderr, "", log.LstdFlags)
	// With -json, stdout carries only the JSON results.
	notices := stdout
	if *asJSON {
		notices = stderr
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Print(err)
		return 1
	}
	if cfg.DatabaseURL == "" {
		logger.Print("DATABASE_URL is required")
		return 1
	}

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Print(err)
		return 1
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		logger.Print(err)
		return 1
	}
	if *migrateOnly {
		fmt.Fprintln(notices, "migrations applied")
		if *asJSON {
			// No project was synced, so the JSON results are empty.
			fmt.Fprintln(stdout, "[]")
		}
		return 0
	}

	if cfg.GitHubToken == "" {
		logger.Print("GITHUB_TOKEN is required for sync")
		return 1
	}
	jobsPerProject := cfg.JobsPerProject
	if *jobs > 0 {
		jobsPerProject = *jobs
	}
	service := ingest.New(newClient(cfg.GitHubToken), db, ingest.Options{
		MaxPages:        cfg.SyncMaxPages,
		ProjectTimeout:  *timeout,
		ProjectsPerTick: cfg.SyncProjectLimit,
		JobsPerProject:  jobsPerProject,
		AllowPrivate:    cfg.AllowPrivateRepos,
		Logf:            logger.Printf,
	})

	if *org != "" {
		count, err := service.DiscoverOrg(ctx, *org)
		if err != nil {
			logger.Print(err)
			return 1
		}
		fmt.Fprintf(notices, "discovered %d repositories in %s\n", count, *org)
	}

	targets, err := collectTargets(ctx, db, service, projects, *org, *all, cfg.SyncProjectLimit)
	if err != nil {
		logger.Print(err)
		return 1
	}
	if len(targets) == 0 {
		if *asJSON {
			fmt.Fprintln(stdout, "[]")
		} else {
			fmt.Fprintln(stdout, "no projects to sync")
		}
		return 0
	}

	pageBudget := *maxPages
	if pageBudget <= 0 {
		pageBudget = cfg.SyncMaxPages
	}

	results, failed := syncTargets(ctx, service, targets, pageBudget, stderr)
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(results)
	} else {
		for _, result := range results {
			fmt.Fprintf(stdout, "%-42s status=%-15s pages=%d requests=%d seen=%d inserted=%d updated=%d\n",
				result.ProjectFullName, result.Status, result.Pages, result.Requests,
				result.RunsSeen, result.RunsInserted, result.RunsUpdated)
			if result.Error != "" {
				fmt.Fprintf(stdout, "  error: %s\n", result.Error)
			}
		}
	}
	if failed {
		return 1
	}
	return 0
}

type projectSyncer interface {
	SyncProject(ctx context.Context, project model.Project, maxPages int) (model.SyncResult, error)
}

// syncTargets syncs each target in turn and reports whether any sync failed: a "failed" status, a "skipped" status (another sync held the project lock, so nothing was synced), an error returned with any other status, or an interrupt, which also stops the remaining targets.
func syncTargets(ctx context.Context, syncer projectSyncer, targets []model.Project, pageBudget int, stderr io.Writer) ([]model.SyncResult, bool) {
	results := make([]model.SyncResult, 0, len(targets))
	failed := false
	for _, project := range targets {
		result, err := syncer.SyncProject(ctx, project, pageBudget)
		if err != nil {
			fmt.Fprintf(stderr, "sync %s: %v\n", project.FullName, err)
			failed = true
		}
		if result.Status == "failed" || result.Status == "skipped" {
			failed = true
		}
		results = append(results, result)
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "interrupted; skipped %d remaining projects\n", len(targets)-len(results))
			failed = true
			break
		}
	}
	return results, failed
}

func collectTargets(ctx context.Context, db *store.Store, service *ingest.Service, projects projectList, org string, all bool, limit int) ([]model.Project, error) {
	if len(projects) > 0 {
		seen := make(map[int64]bool)
		var targets []model.Project
		for _, fullName := range projects {
			// GitHub resolves the name, so a differently cased name finds the stored project and an archived repository stays archived.
			project, err := service.ResolveProject(ctx, strings.TrimSpace(fullName))
			if err != nil {
				return nil, err
			}
			if !seen[project.ID] {
				seen[project.ID] = true
				targets = append(targets, project)
			}
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i].FullName < targets[j].FullName })
		return targets, nil
	}

	projectLimit := limit
	if all {
		projectLimit = math.MaxInt32
	}
	if org != "" {
		return db.ListOrgProjectsForSync(ctx, org, projectLimit)
	}
	return db.ListProjectsForSync(ctx, projectLimit)
}
