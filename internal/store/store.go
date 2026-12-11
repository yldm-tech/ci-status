// Package store persists CI metrics in PostgreSQL.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yldm-tech/ci-status/internal/model"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store wraps a PostgreSQL connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// openPingBudget is how long Open keeps retrying a dial the network refused. In Kubernetes a new pod's first packets can be dropped before the CNI has programmed its NetworkPolicy, and a database failover refuses connections for a few seconds; both pass well within this, which still fits the deployment's startup probe.
const openPingBudget = 30 * time.Second

// Open connects to PostgreSQL and verifies the connection, retrying a refused or unreachable dial for up to openPingBudget.
func Open(ctx context.Context, dsn string) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("open pool: %w", err)
	}
	if err := pingUntilReady(ctx, pool.Ping, time.Second, openPingBudget); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Store{pool: pool}, nil
}

// pingUntilReady calls ping until it succeeds, retrying every wait while the error is a network-level dial failure and budget has not run out. Any other error, such as a failed authentication or a missing database, is returned at once, since waiting cannot fix it. Each ping gets at most 10 seconds.
func pingUntilReady(ctx context.Context, ping func(context.Context) error, wait, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := ping(pingCtx)
		cancel()
		var opErr *net.OpError
		if err == nil || !errors.As(err, &opErr) || time.Now().Add(wait).After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last attempt: %v)", ctx.Err(), err)
		case <-time.After(wait):
		}
	}
}

// Close releases the pool.
func (s *Store) Close() {
	s.pool.Close()
}

// Ping checks the database connection.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// migrateLockClass and migrateLockID are the advisory lock key pair that serializes Migrate. The two-key form keeps it apart from the single-key project locks.
const migrateLockClass, migrateLockID = 0x63690001, 1

// Migrate applies embedded migrations once each. Concurrent callers, such as the server and the sync CLI starting together, take turns on an advisory lock.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1, $2)`, migrateLockClass, migrateLockID); err != nil {
		return fmt.Errorf("lock migrations: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1, $2)`, migrateLockClass, migrateLockID); err != nil {
			// A pooled connection must not keep the lock; closing it ends the session and releases it.
			_ = conn.Conn().Close(unlockCtx)
		}
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var applied bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, name,
		).Scan(&applied); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if applied {
			continue
		}
		sqlBytes, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1)`, name,
		); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

const projectColumns = `p.id, p.org_id, o.login, p.full_name, p.enabled, p.archived,
	p.default_branch, p.workflows_synced_at, p.last_synced_at, p.watermark_run_id, p.runs_etag,
	COALESCE(p.github_id, 0)`

func scanProject(row pgx.Row) (model.Project, error) {
	var project model.Project
	err := row.Scan(&project.ID, &project.OrgID, &project.OrgLogin, &project.FullName,
		&project.Enabled, &project.Archived, &project.DefaultBranch, &project.WorkflowsSyncedAt,
		&project.LastSyncedAt, &project.WatermarkRunID, &project.RunsETag, &project.GitHubID)
	return project, err
}

// UpsertOrg returns the org id, creating the org when needed.
func (s *Store) UpsertOrg(ctx context.Context, login string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO orgs (login) VALUES ($1)
		 ON CONFLICT (login) DO UPDATE SET login = EXCLUDED.login
		 RETURNING id`, login,
	).Scan(&id)
	return id, err
}

// FindOrgLogin returns the login of the stored org matching login in any letter case, as GitHub matches it, or "" when there is none. Of several spellings, the org that has projects wins, then the exact spelling, then the oldest.
func (s *Store) FindOrgLogin(ctx context.Context, login string) (string, error) {
	var stored string
	err := s.pool.QueryRow(ctx,
		`SELECT o.login FROM orgs o
		 WHERE lower(o.login) = lower($1)
		 ORDER BY EXISTS (SELECT 1 FROM projects p WHERE p.org_id = o.id) DESC, o.login = $1 DESC, o.id
		 LIMIT 1`, login).Scan(&stored)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return stored, err
}

// UpsertProject returns the project, creating or refreshing it. A non-zero githubID is GitHub's repository id: a project already holding it is renamed to fullName instead of a second project being created. Zero matches by name only.
func (s *Store) UpsertProject(ctx context.Context, orgID, githubID int64, fullName string, archived bool) (model.Project, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Project{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	if githubID != 0 {
		err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE github_id = $1`, githubID).Scan(&id)
		if err != nil && err != pgx.ErrNoRows {
			return model.Project{}, err
		}
		var holder int64
		var holderGitHubID *int64
		err = tx.QueryRow(ctx, `SELECT id, github_id FROM projects WHERE full_name = $1`, fullName).Scan(&holder, &holderGitHubID)
		if err != nil && err != pgx.ErrNoRows {
			return model.Project{}, err
		}
		switch {
		case holder == 0 || holder == id:
		case holderGitHubID != nil:
			// The name belonged to another repository, which was renamed, deleted or moved away and whose history must not pass to this one. Move it aside to a name GitHub never answers: its own id renames it back once listed under its new name, and discovery deletes it when GitHub does not know the name.
			if _, err := tx.Exec(ctx,
				`UPDATE projects SET full_name = full_name || '#' || id WHERE id = $1`, holder); err != nil {
				return model.Project{}, err
			}
		case id != 0:
			// Another row still holds the new name without an id, such as a duplicate created before ids were recorded; keep that row and let it take the id below.
			if _, err := tx.Exec(ctx, `UPDATE projects SET github_id = NULL WHERE id = $1`, id); err != nil {
				return model.Project{}, err
			}
			id = 0
		}
	}

	var project model.Project
	var gid any
	if githubID != 0 {
		gid = githubID
	}
	const returning = ` RETURNING id, org_id, full_name, enabled, archived, default_branch,
		           workflows_synced_at, last_synced_at, watermark_run_id, runs_etag,
		           COALESCE(github_id, 0)`
	var row pgx.Row
	if id != 0 {
		row = tx.QueryRow(ctx,
			`UPDATE projects SET org_id = $2, full_name = $3, archived = $4 WHERE id = $1`+returning,
			id, orgID, fullName, archived)
	} else {
		row = tx.QueryRow(ctx,
			`INSERT INTO projects (org_id, full_name, archived, github_id) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (full_name) DO UPDATE
			 SET org_id = EXCLUDED.org_id, archived = EXCLUDED.archived,
			     github_id = COALESCE(EXCLUDED.github_id, projects.github_id)`+returning,
			orgID, fullName, archived, gid)
	}
	if err := row.Scan(&project.ID, &project.OrgID, &project.FullName, &project.Enabled,
		&project.Archived, &project.DefaultBranch, &project.WorkflowsSyncedAt,
		&project.LastSyncedAt, &project.WatermarkRunID, &project.RunsETag, &project.GitHubID); err != nil {
		return model.Project{}, err
	}
	return project, tx.Commit(ctx)
}

// GetProjectByFullName returns one project or pgx.ErrNoRows.
func (s *Store) GetProjectByFullName(ctx context.Context, fullName string) (model.Project, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 WHERE p.full_name = $1`, fullName)
	return scanProject(row)
}

// ListProjectsForSync returns enabled projects, least recently synced first.
func (s *Store) ListProjectsForSync(ctx context.Context, limit int) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 WHERE p.enabled AND NOT p.archived
		 ORDER BY p.last_synced_at NULLS FIRST, p.id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// ListOrgProjectsForSync is ListProjectsForSync for the projects of one org, whose login is matched in any letter case as GitHub does.
func (s *Store) ListOrgProjectsForSync(ctx context.Context, login string, limit int) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 WHERE p.enabled AND NOT p.archived AND lower(o.login) = lower($1)
		 ORDER BY p.last_synced_at NULLS FIRST, p.id
		 LIMIT $2`, login, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// ListProjectsForTick returns up to neverSynced enabled projects that have never been synced, oldest first, plus up to synced enabled projects that have, least recently synced first.
func (s *Store) ListProjectsForTick(ctx context.Context, neverSynced, synced int) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx,
		`(SELECT `+projectColumns+`
		  FROM projects p JOIN orgs o ON o.id = p.org_id
		  WHERE p.enabled AND NOT p.archived AND p.last_synced_at IS NULL
		  ORDER BY p.id
		  LIMIT $1)
		 UNION ALL
		 (SELECT `+projectColumns+`
		  FROM projects p JOIN orgs o ON o.id = p.org_id
		  WHERE p.enabled AND NOT p.archived AND p.last_synced_at IS NOT NULL
		  ORDER BY p.last_synced_at, p.id
		  LIMIT $2)`, neverSynced, synced)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// ListOrgProjects returns every project of one org, enabled or not.
func (s *Store) ListOrgProjects(ctx context.Context, orgID int64) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 WHERE p.org_id = $1
		 ORDER BY p.id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// DeleteProject deletes a project; its workflows, runs, jobs and sync rows go with it through the foreign keys.
func (s *Store) DeleteProject(ctx context.Context, projectID int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID)
	return err
}

// ListProjects returns every project for the API.
func (s *Store) ListProjects(ctx context.Context) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 ORDER BY o.login, p.full_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// ProjectByID returns one project for the API.
func (s *Store) ProjectByID(ctx context.Context, id int64) (model.Project, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+projectColumns+`
		 FROM projects p JOIN orgs o ON o.id = p.org_id
		 WHERE p.id = $1`, id)
	return scanProject(row)
}

// UpsertRun stores the raw payload and the derived metric. It reports whether
// the metric row was inserted rather than updated.
func (s *Store) UpsertRun(ctx context.Context, projectID int64, rawRun, rawJobs []byte, m model.Metric) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var jobs any
	if len(rawJobs) > 0 {
		jobs = string(rawJobs)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO ci_logs (project_id, run_id, raw_run, raw_jobs, fetched_at)
		 VALUES ($1, $2, $3, $4, now())
		 ON CONFLICT (project_id, run_id) DO UPDATE
		 SET raw_run = EXCLUDED.raw_run,
		     raw_jobs = COALESCE(EXCLUDED.raw_jobs, ci_logs.raw_jobs),
		     fetched_at = now()`,
		projectID, m.RunID, string(rawRun), jobs,
	); err != nil {
		return false, err
	}

	var inserted bool
	if err := tx.QueryRow(ctx,
		`INSERT INTO ci_metrics (
		    project_id, run_id, workflow_id, workflow_path, workflow, display_title,
		    head_sha, event, branch, status, conclusion, run_created_at,
		    run_started_at, run_completed_at, duration_s, jobs_total, jobs_failed,
		    pr_number, html_url, run_attempt, attempts_wanted, attempts_wanted_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
		         $15, $16, $17, $18, $19, $20,
		         -- A run first seen on a later attempt has every attempt before it to read, unless the attempt started before the horizon.
		         CASE WHEN $20::integer > 1 AND $13::timestamptz >= $21::timestamptz
		             THEN ARRAY(SELECT generate_series(1, $20::integer - 1)) ELSE '{}'::integer[] END,
		         CASE WHEN $20::integer > 1 AND $13::timestamptz >= $21::timestamptz THEN now() END)
		 ON CONFLICT (project_id, run_id) DO UPDATE
		 SET workflow_id = EXCLUDED.workflow_id,
		     -- A later attempt replacing the stored one means the attempts between them finished unseen, and so did the stored one unless it was stored completed (it then becomes the prior result below); their results have to be read from GitHub. Attempts still wanted stay wanted. A stored attempt of unknown number (0, from before attempts were recorded) adds only the attempt just before the new one.
		     attempts_wanted = CASE WHEN EXCLUDED.run_attempt > GREATEST(ci_metrics.run_attempt, 1) AND EXCLUDED.run_started_at >= $21::timestamptz
		         THEN ARRAY(SELECT DISTINCT a FROM unnest(ci_metrics.attempts_wanted || ARRAY(SELECT generate_series(
		              CASE WHEN ci_metrics.run_attempt = 0
		                   THEN CASE WHEN ci_metrics.status = 'completed' THEN EXCLUDED.run_attempt ELSE EXCLUDED.run_attempt - 1 END
		                   WHEN ci_metrics.status = 'completed' THEN ci_metrics.run_attempt + 1
		                   ELSE ci_metrics.run_attempt END,
		              EXCLUDED.run_attempt - 1))) a ORDER BY a)
		         ELSE ci_metrics.attempts_wanted END,
		     -- Attempts newly wanted put the run ahead of older ones and give it a fresh try.
		     attempts_wanted_at = CASE WHEN EXCLUDED.run_attempt > GREATEST(ci_metrics.run_attempt, 1) AND EXCLUDED.run_started_at >= $21::timestamptz
		              AND NOT (ci_metrics.status = 'completed' AND (ci_metrics.run_attempt = 0 OR ci_metrics.run_attempt = EXCLUDED.run_attempt - 1))
		         THEN now() ELSE ci_metrics.attempts_wanted_at END,
		     attempts_failed_at = CASE WHEN EXCLUDED.run_attempt > GREATEST(ci_metrics.run_attempt, 1) AND EXCLUDED.run_started_at >= $21::timestamptz
		              AND NOT (ci_metrics.status = 'completed' AND (ci_metrics.run_attempt = 0 OR ci_metrics.run_attempt = EXCLUDED.run_attempt - 1))
		         THEN NULL ELSE ci_metrics.attempts_failed_at END,
		     -- A completed attempt replaced by a re-run, seen running or with a higher attempt number than a known stored one, becomes the prior result, and the prior result it displaces joins the earlier attempts.
		     earlier_attempts = CASE WHEN ci_metrics.status = 'completed' AND ci_metrics.prior_conclusion <> ''
		              AND (EXCLUDED.status <> 'completed' OR (ci_metrics.run_attempt > 0 AND EXCLUDED.run_attempt > ci_metrics.run_attempt))
		         THEN ci_metrics.earlier_attempts || jsonb_build_array(jsonb_build_object(
		              'conclusion', ci_metrics.prior_conclusion, 'completed_at', ci_metrics.prior_completed_at))
		         ELSE ci_metrics.earlier_attempts END,
		     prior_conclusion = CASE WHEN ci_metrics.status = 'completed'
		              AND (EXCLUDED.status <> 'completed' OR (ci_metrics.run_attempt > 0 AND EXCLUDED.run_attempt > ci_metrics.run_attempt))
		         THEN ci_metrics.conclusion ELSE ci_metrics.prior_conclusion END,
		     prior_completed_at = CASE WHEN ci_metrics.status = 'completed'
		              AND (EXCLUDED.status <> 'completed' OR (ci_metrics.run_attempt > 0 AND EXCLUDED.run_attempt > ci_metrics.run_attempt))
		         THEN ci_metrics.run_completed_at ELSE ci_metrics.prior_completed_at END,
		     run_attempt = GREATEST(EXCLUDED.run_attempt, ci_metrics.run_attempt),
		     workflow_path = EXCLUDED.workflow_path,
		     workflow = EXCLUDED.workflow,
		     display_title = EXCLUDED.display_title,
		     head_sha = EXCLUDED.head_sha,
		     event = EXCLUDED.event,
		     branch = EXCLUDED.branch,
		     status = EXCLUDED.status,
		     conclusion = EXCLUDED.conclusion,
		     run_created_at = EXCLUDED.run_created_at,
		     -- Timing taken from stored jobs excludes runner queue time; keep it while the run attempt is the same one, recognised by its completion time.
		     run_started_at = CASE WHEN ci_metrics.jobs_fetched_at IS NOT NULL
		              AND EXCLUDED.jobs_total IS NULL
		              AND ci_metrics.run_completed_at IS NOT DISTINCT FROM EXCLUDED.run_completed_at
		         THEN ci_metrics.run_started_at ELSE EXCLUDED.run_started_at END,
		     duration_s = CASE WHEN ci_metrics.jobs_fetched_at IS NOT NULL
		              AND EXCLUDED.jobs_total IS NULL
		              AND ci_metrics.run_completed_at IS NOT DISTINCT FROM EXCLUDED.run_completed_at
		         THEN ci_metrics.duration_s ELSE EXCLUDED.duration_s END,
		     run_completed_at = EXCLUDED.run_completed_at,
		     -- A new attempt or a run that finished since its jobs were read needs its jobs again.
		     jobs_fetched_at = CASE WHEN ci_metrics.run_completed_at IS NOT DISTINCT FROM EXCLUDED.run_completed_at
		         THEN ci_metrics.jobs_fetched_at END,
		     jobs_total = COALESCE(EXCLUDED.jobs_total, ci_metrics.jobs_total),
		     jobs_failed = COALESCE(EXCLUDED.jobs_failed, ci_metrics.jobs_failed),
		     pr_number = COALESCE(EXCLUDED.pr_number, ci_metrics.pr_number),
		     html_url = EXCLUDED.html_url
		 RETURNING (xmax = 0)`,
		projectID, m.RunID, m.WorkflowID, m.WorkflowPath, m.Workflow,
		m.DisplayTitle, m.HeadSHA, m.Event, m.Branch, m.Status, m.Conclusion,
		m.CreatedAt, m.StartedAt, m.CompletedAt, m.DurationSec, m.JobsTotal,
		m.JobsFailed, m.PRNumber, m.HTMLURL, m.RunAttempt, time.Now().Add(-attemptsHorizon),
	).Scan(&inserted); err != nil {
		return false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// attemptsHorizon bounds which re-runs have their unseen earlier attempts read: only attempts started within it, as the game's boss lasts at most as long, so a new project's backlog of old re-runs costs no requests.
const attemptsHorizon = 7 * 24 * time.Hour

// PriorAttemptsWanted returns up to limit earlier attempts of a project's runs that finished before any sync saw them completed, each run's in attempt order. Runs whose attempts were wanted most recently come first, so a fresh re-run of an old run is not stuck behind a backlog; runs whose read last failed come after all others, least recently failed first.
func (s *Store) PriorAttemptsWanted(ctx context.Context, projectID int64, limit int) ([]model.PriorAttempt, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.run_id, a.attempt FROM ci_metrics m, unnest(m.attempts_wanted) AS a(attempt)
		 WHERE m.project_id = $1 AND cardinality(m.attempts_wanted) > 0
		 ORDER BY m.attempts_failed_at ASC NULLS FIRST, m.attempts_wanted_at DESC NULLS LAST,
		          m.run_id DESC, a.attempt
		 LIMIT $2`, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var wanted []model.PriorAttempt
	for rows.Next() {
		var attempt model.PriorAttempt
		if err := rows.Scan(&attempt.RunID, &attempt.Attempt); err != nil {
			return nil, err
		}
		wanted = append(wanted, attempt)
	}
	return wanted, rows.Err()
}

// SetPriorAttempt stores the result of a wanted earlier attempt of a run and stops wanting it. The result takes its place among the run's earlier results by completion time, attempts of a run finishing in order: the latest becomes the prior result and the rest the earlier attempts. An empty conclusion, for an attempt GitHub cannot give, only stops wanting it. Nothing changes when the attempt is not wanted.
func (s *Store) SetPriorAttempt(ctx context.Context, projectID, runID int64, attempt int, conclusion string, completedAt *time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		wanted  []int32
		prior   string
		priorAt *time.Time
		earlier []model.AttemptResult
	)
	err = tx.QueryRow(ctx,
		`SELECT attempts_wanted, prior_conclusion, prior_completed_at, earlier_attempts
		 FROM ci_metrics WHERE project_id = $1 AND run_id = $2 FOR UPDATE`,
		projectID, runID).Scan(&wanted, &prior, &priorAt, &earlier)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	remaining := make([]int32, 0, len(wanted))
	for _, want := range wanted {
		if int(want) != attempt {
			remaining = append(remaining, want)
		}
	}
	if len(remaining) == len(wanted) {
		return nil
	}
	if conclusion != "" {
		results := earlier
		if prior != "" {
			results = append(results, model.AttemptResult{Conclusion: prior, CompletedAt: priorAt})
		}
		results = append(results, model.AttemptResult{Conclusion: conclusion, CompletedAt: completedAt})
		// A result without a completion time cannot be placed; it stays ahead of the timed ones.
		sort.SliceStable(results, func(i, j int) bool {
			a, b := results[i].CompletedAt, results[j].CompletedAt
			return b != nil && (a == nil || a.Before(*b))
		})
		last := results[len(results)-1]
		prior, priorAt, earlier = last.Conclusion, last.CompletedAt, results[:len(results)-1]
	}
	if earlier == nil {
		earlier = []model.AttemptResult{}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE ci_metrics
		 SET attempts_wanted = $3, prior_conclusion = $4, prior_completed_at = $5, earlier_attempts = $6
		 WHERE project_id = $1 AND run_id = $2`,
		projectID, runID, remaining, prior, priorAt, earlier); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DeferPriorAttempts puts a run whose earlier attempt could not be read now behind the project's other wanted attempts.
func (s *Store) DeferPriorAttempts(ctx context.Context, projectID, runID int64) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE ci_metrics SET attempts_failed_at = now()
		 WHERE project_id = $1 AND run_id = $2 AND cardinality(attempts_wanted) > 0`, projectID, runID)
	return err
}

// SaveJobs replaces one run's jobs, updates its counters, and marks it
// fetched.
func (s *Store) SaveJobs(ctx context.Context, projectID, runID int64, total, failed int, rawJobs []byte, jobs []model.Job) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`DELETE FROM ci_jobs WHERE project_id = $1 AND run_id = $2`, projectID, runID); err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := tx.Exec(ctx,
			`INSERT INTO ci_jobs (project_id, run_id, workflow_id, job_id, name, status,
			    conclusion, started_at, completed_at, duration_s, runner_name)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			 ON CONFLICT (project_id, job_id) DO UPDATE
			 SET run_id = EXCLUDED.run_id, workflow_id = EXCLUDED.workflow_id,
			     name = EXCLUDED.name, status = EXCLUDED.status,
			     conclusion = EXCLUDED.conclusion, started_at = EXCLUDED.started_at,
			     completed_at = EXCLUDED.completed_at, duration_s = EXCLUDED.duration_s,
			     runner_name = EXCLUDED.runner_name`,
			projectID, runID, job.WorkflowID, job.JobID, job.Name, job.Status,
			job.Conclusion, job.StartedAt, job.CompletedAt, job.DurationSec,
			job.RunnerName); err != nil {
			return err
		}
	}
	// The run's own start is when it was queued; its first job start leaves the runner queue time out. The stored start is no earlier than the latest attempt's, and a re-run of failed jobs keeps the earlier attempt's passing jobs, so jobs that started before it do not count; otherwise the gap before the re-run would count as build time.
	if _, err := tx.Exec(ctx,
		`UPDATE ci_metrics m
		 SET jobs_total = $3, jobs_failed = $4, jobs_fetched_at = now(),
		     run_started_at = COALESCE(j.first_start, m.run_started_at),
		     duration_s = CASE WHEN j.first_start IS NOT NULL AND m.run_completed_at > j.first_start
		         THEN extract(epoch FROM m.run_completed_at - j.first_start)::bigint
		         ELSE m.duration_s END
		 FROM (SELECT min(c.started_at) AS first_start
		       FROM ci_jobs c JOIN ci_metrics r ON r.project_id = c.project_id AND r.run_id = c.run_id
		       WHERE c.project_id = $1 AND c.run_id = $2
		         AND (r.run_started_at IS NULL OR c.started_at >= r.run_started_at)) j
		 WHERE m.project_id = $1 AND m.run_id = $2`,
		projectID, runID, total, failed); err != nil {
		return err
	}
	if len(rawJobs) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE ci_logs SET raw_jobs = $3 WHERE project_id = $1 AND run_id = $2`,
			projectID, runID, string(rawJobs)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// JobCandidates returns completed runs that need job data, newest first within each group: runs whose stored jobs belong to an earlier attempt, whatever their age, and, within the window from since, the two newest runs per day, failed runs, and runs that took more than twice the workflow's median duration. A run's own duration includes the wait for a runner until its jobs are read, so an unusually long run is read to take that wait out.
func (s *Store) JobCandidates(ctx context.Context, projectID, workflowID int64, since time.Time, limit int) ([]int64, error) {
	// The rank covers every run of the day, fetched or not, so the slots stay with the two newest runs instead of moving down once those are fetched. A run still in progress keeps its slot but is read only once it completes, so its jobs are final.
	rows, err := s.pool.Query(ctx,
		`WITH typical AS (
		    SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_s) AS median_s
		    FROM ci_metrics
		    WHERE project_id = $1 AND workflow_id = $2 AND run_created_at >= $3
		      AND status = 'completed' AND duration_s > 0
		 )
		 SELECT run_id FROM (
		    SELECT m.run_id, m.run_created_at, m.conclusion, m.status, m.jobs_fetched_at,
		           -- jobs_total survives a new attempt resetting jobs_fetched_at, so it marks jobs read from an earlier attempt.
		           (m.jobs_total IS NOT NULL) AS reread,
		           (m.run_created_at >= $3) AS recent,
		           (m.duration_s > 2 * t.median_s) AS slow,
		           row_number() OVER (
		               PARTITION BY date_trunc('day', m.run_created_at)
		               ORDER BY m.run_created_at DESC, m.run_id DESC
		           ) AS day_rank
		    FROM ci_metrics m CROSS JOIN typical t
		    WHERE m.project_id = $1 AND m.workflow_id = $2
		      -- A re-run of a run older than the window still replaces the jobs read from its earlier attempt.
		      AND (m.run_created_at >= $3 OR (m.jobs_total IS NOT NULL AND m.jobs_fetched_at IS NULL))
		 ) ranked
		 WHERE jobs_fetched_at IS NULL AND status = 'completed'
		   AND (reread OR (recent AND (day_rank <= 2 OR slow
		        OR conclusion IN ('failure', 'timed_out', 'startup_failure', 'action_required'))))
		 ORDER BY (day_rank <= 2 OR reread) DESC,
		          (conclusion IN ('failure', 'timed_out', 'startup_failure', 'action_required')) DESC,
		          slow IS TRUE DESC,
		          run_created_at DESC, run_id DESC
		 LIMIT $4`, projectID, workflowID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// JobsFetched reports which of the given runs already have their jobs stored.
func (s *Store) JobsFetched(ctx context.Context, projectID int64, runIDs []int64) (map[int64]bool, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT run_id FROM ci_metrics
		 WHERE project_id = $1 AND run_id = ANY($2) AND jobs_fetched_at IS NOT NULL`,
		projectID, runIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fetched := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		fetched[id] = true
	}
	return fetched, rows.Err()
}

// UnfinishedRuns returns stored runs of a workflow that are not completed, outside the run id range [skipFrom, skipTo] a sync just listed, least recently fetched first.
func (s *Store) UnfinishedRuns(ctx context.Context, projectID, workflowID, skipFrom, skipTo int64, limit int) ([]int64, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.run_id FROM ci_metrics m
		 JOIN ci_logs l ON l.project_id = m.project_id AND l.run_id = m.run_id
		 WHERE m.project_id = $1 AND m.workflow_id = $2 AND m.status <> 'completed'
		   AND NOT (m.run_id BETWEEN $3 AND $4)
		 ORDER BY l.fetched_at, m.run_id
		 LIMIT $5`, projectID, workflowID, skipFrom, skipTo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteRun removes one run with its log and jobs, for a run GitHub no longer has.
func (s *Store) DeleteRun(ctx context.Context, projectID, runID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, table := range []string{"ci_jobs", "ci_metrics", "ci_logs"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE project_id = $1 AND run_id = $2`, projectID, runID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// TouchRun marks a run as fetched now without changing it, which moves it to the back of UnfinishedRuns.
func (s *Store) TouchRun(ctx context.Context, projectID, runID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE ci_logs SET fetched_at = now() WHERE project_id = $1 AND run_id = $2`, projectID, runID)
	return err
}

// AllJobComponents aggregates job durations by workflow and job name.
func (s *Store) AllJobComponents(ctx context.Context, since time.Time) (map[int64]map[int64][]model.JobComponent, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT j.project_id, j.workflow_id, j.name, count(*),
		        avg(j.duration_s)::bigint,
		        percentile_cont(0.5) WITHIN GROUP (ORDER BY j.duration_s)::bigint
		 FROM ci_jobs j
		 JOIN project_workflows w ON w.project_id = j.project_id
		      AND w.workflow_id = j.workflow_id AND w.selected
		 WHERE j.started_at >= $1 AND j.duration_s > 0
		 GROUP BY 1, 2, 3
		 ORDER BY 1, 2, 5 DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]map[int64][]model.JobComponent)
	for rows.Next() {
		var projectID int64
		var component model.JobComponent
		var average, p50 int64
		if err := rows.Scan(&projectID, &component.WorkflowID, &component.Name,
			&component.Samples, &average, &p50); err != nil {
			return nil, err
		}
		component.AverageSeconds = &average
		component.P50Seconds = &p50
		if result[projectID] == nil {
			result[projectID] = make(map[int64][]model.JobComponent)
		}
		result[projectID][component.WorkflowID] = append(result[projectID][component.WorkflowID], component)
	}
	return result, rows.Err()
}

// AllLatestJobs returns the jobs of the latest completed run per workflow.
func (s *Store) AllLatestJobs(ctx context.Context) (map[int64]map[int64][]model.Job, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT j.project_id, j.workflow_id, j.job_id, j.run_id, j.name, j.status,
		        j.conclusion, j.started_at, j.completed_at, j.duration_s, j.runner_name
		 FROM ci_jobs j
		 JOIN (
		     SELECT DISTINCT ON (m.project_id, m.workflow_id)
		            m.project_id, m.workflow_id, m.run_id
		     FROM ci_metrics m
		     JOIN project_workflows w ON w.project_id = m.project_id
		          AND w.workflow_id = m.workflow_id AND w.selected
		     WHERE m.status = 'completed' AND m.jobs_fetched_at IS NOT NULL
		     ORDER BY m.project_id, m.workflow_id, m.run_created_at DESC, m.run_id DESC
		 ) latest ON latest.project_id = j.project_id
		          AND latest.workflow_id = j.workflow_id
		          AND latest.run_id = j.run_id
		 ORDER BY j.project_id, j.workflow_id, j.started_at NULLS LAST`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]map[int64][]model.Job)
	for rows.Next() {
		var projectID int64
		var job model.Job
		if err := rows.Scan(&projectID, &job.WorkflowID, &job.JobID, &job.RunID,
			&job.Name, &job.Status, &job.Conclusion, &job.StartedAt,
			&job.CompletedAt, &job.DurationSec, &job.RunnerName); err != nil {
			return nil, err
		}
		if result[projectID] == nil {
			result[projectID] = make(map[int64][]model.Job)
		}
		result[projectID][job.WorkflowID] = append(result[projectID][job.WorkflowID], job)
	}
	return result, rows.Err()
}

// UpdateProjectSync advances the watermark and records the sync time.
func (s *Store) UpdateProjectSync(ctx context.Context, projectID, watermark int64, syncedAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE projects
		 SET last_synced_at = $2, watermark_run_id = GREATEST(watermark_run_id, $3)
		 WHERE id = $1`, projectID, syncedAt, watermark)
	return err
}

// AcquireProjectLock takes a session advisory lock for one project. The
// returned release function must be called by the same caller.
func (s *Store) AcquireProjectLock(ctx context.Context, projectID int64) (bool, func(), error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, nil, err
	}
	var acquired bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, projectID).Scan(&acquired); err != nil {
		conn.Release()
		return false, nil, err
	}
	if !acquired {
		conn.Release()
		return false, func() {}, nil
	}
	release := func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, projectID)
		conn.Release()
	}
	return true, release, nil
}

// SaveETag stores the conditional request tag for the first runs page.
func (s *Store) SaveETag(ctx context.Context, projectID int64, etag string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE projects SET runs_etag = $2 WHERE id = $1`, projectID, etag)
	return err
}

// SetProjectRepo records the default branch and when workflows were read.
func (s *Store) SetProjectRepo(ctx context.Context, projectID int64, defaultBranch string, syncedAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE projects SET default_branch = $2, workflows_synced_at = $3 WHERE id = $1`,
		projectID, defaultBranch, syncedAt)
	return err
}

// UpsertWorkflow stores a workflow and whether the heuristic counts it as CI. A selection changed by hand in project_workflows.selected is kept: auto_selected follows the heuristic only while the selection matches it, so it keeps the value the selection was changed away from and the change stays recognisable however often the heuristic flips. Setting selected back to auto_selected hands the workflow back to the heuristic.
func (s *Store) UpsertWorkflow(ctx context.Context, projectID, workflowID int64, name, path string, selected bool) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO project_workflows (project_id, workflow_id, name, path, selected, auto_selected)
		 VALUES ($1, $2, $3, $4, $5, $5)
		 ON CONFLICT (project_id, workflow_id) DO UPDATE
		 SET name = EXCLUDED.name, path = EXCLUDED.path,
		     -- A selection that differs from the last heuristic one was changed by hand; keep it, and keep the marker with it.
		     selected = CASE WHEN project_workflows.selected = project_workflows.auto_selected
		         THEN EXCLUDED.selected ELSE project_workflows.selected END,
		     auto_selected = CASE WHEN project_workflows.selected = project_workflows.auto_selected
		         THEN EXCLUDED.auto_selected ELSE project_workflows.auto_selected END`,
		projectID, workflowID, name, path, selected)
	return err
}

// DeselectUnlistedWorkflows deselects the workflows of a project that are not in listed, the ids GitHub lists now, including ones selected by hand: GitHub has no runs left for them. The heuristic takes such a workflow back if it is listed again.
func (s *Store) DeselectUnlistedWorkflows(ctx context.Context, projectID int64, listed []int64) error {
	if listed == nil {
		listed = []int64{}
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE project_workflows SET selected = false, auto_selected = false
		 WHERE project_id = $1 AND NOT (workflow_id = ANY($2)) AND (selected OR auto_selected)`,
		projectID, listed)
	return err
}

// ListSelectedWorkflows returns the CI workflows of one project.
func (s *Store) ListSelectedWorkflows(ctx context.Context, projectID int64) ([]model.Workflow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT workflow_id, name, path, selected, watermark_run_id, runs_etag, last_synced_at,
		        backfill_top_run_id, backfill_page
		 FROM project_workflows
		 WHERE project_id = $1 AND selected
		 ORDER BY name, workflow_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workflows []model.Workflow
	for rows.Next() {
		var workflow model.Workflow
		if err := rows.Scan(&workflow.WorkflowID, &workflow.Name, &workflow.Path,
			&workflow.Selected, &workflow.WatermarkRunID, &workflow.RunsETag,
			&workflow.LastSyncedAt, &workflow.BackfillTopRunID, &workflow.BackfillPage); err != nil {
			return nil, err
		}
		workflows = append(workflows, workflow)
	}
	return workflows, rows.Err()
}

// AllSelectedWorkflows returns the selected workflows of every project.
func (s *Store) AllSelectedWorkflows(ctx context.Context) (map[int64][]model.Workflow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT project_id, workflow_id, name, path, selected, watermark_run_id,
		        runs_etag, last_synced_at
		 FROM project_workflows
		 WHERE selected
		 ORDER BY project_id, name, workflow_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64][]model.Workflow)
	for rows.Next() {
		var projectID int64
		var workflow model.Workflow
		if err := rows.Scan(&projectID, &workflow.WorkflowID, &workflow.Name,
			&workflow.Path, &workflow.Selected, &workflow.WatermarkRunID,
			&workflow.RunsETag, &workflow.LastSyncedAt); err != nil {
			return nil, err
		}
		result[projectID] = append(result[projectID], workflow)
	}
	return result, rows.Err()
}

// UpdateWorkflowSync advances one workflow's watermark.
func (s *Store) UpdateWorkflowSync(ctx context.Context, projectID, workflowID, watermark int64, syncedAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE project_workflows
		 SET last_synced_at = $4, watermark_run_id = GREATEST(watermark_run_id, $3)
		 WHERE project_id = $1 AND workflow_id = $2`,
		projectID, workflowID, watermark, syncedAt)
	return err
}

// SetWorkflowBackfill records an unfinished catch-up, or clears it with zeros.
func (s *Store) SetWorkflowBackfill(ctx context.Context, projectID, workflowID, topRunID int64, page int) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE project_workflows SET backfill_top_run_id = $3, backfill_page = $4
		 WHERE project_id = $1 AND workflow_id = $2`,
		projectID, workflowID, topRunID, page)
	return err
}

// SaveWorkflowETag stores the conditional request tag for a workflow's first page.
func (s *Store) SaveWorkflowETag(ctx context.Context, projectID, workflowID int64, etag string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE project_workflows SET runs_etag = $3 WHERE project_id = $1 AND workflow_id = $2`,
		projectID, workflowID, etag)
	return err
}

// StartSyncRun opens a telemetry row.
func (s *Store) StartSyncRun(ctx context.Context, projectID *int64, kind, workflow string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO sync_runs (project_id, kind, workflow, status)
		 VALUES ($1, $2, $3, 'running')
		 RETURNING id`, projectID, kind, workflow,
	).Scan(&id)
	return id, err
}

// FinishSyncRun closes a telemetry row.
func (s *Store) FinishSyncRun(ctx context.Context, id int64, result model.SyncResult) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sync_runs
		 SET finished_at = now(), status = $2, pages = $3, requests = $4,
		     runs_seen = $5, runs_inserted = $6, runs_updated = $7, error = $8,
		     duration_ms = GREATEST(0, (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::bigint)
		 WHERE id = $1`,
		id, result.Status, result.Pages, result.Requests, result.RunsSeen,
		result.RunsInserted, result.RunsUpdated, result.Error)
	return err
}

// CountMetrics returns how many selected-workflow runs are stored.
func (s *Store) CountMetrics(ctx context.Context) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*)
		 FROM ci_metrics m
		 JOIN project_workflows w ON w.project_id = m.project_id
		      AND w.workflow_id = m.workflow_id AND w.selected`).Scan(&count)
	return count, err
}

// ListMetricRows returns metric rows for selected CI workflows since the given
// time, optionally for one project.
func (s *Store) ListMetricRows(ctx context.Context, projectID *int64, since time.Time) ([]model.MetricRow, error) {
	return s.queryMetricRows(ctx, projectID, &since)
}

// ListAllMetricRows returns metric rows for selected CI workflows in run order.
func (s *Store) ListAllMetricRows(ctx context.Context) ([]model.MetricRow, error) {
	return s.queryMetricRows(ctx, nil, nil)
}

func (s *Store) queryMetricRows(ctx context.Context, projectID *int64, since *time.Time) ([]model.MetricRow, error) {
	query := `SELECT m.project_id, m.run_id, m.workflow_id, m.workflow, m.event, m.branch, m.conclusion,
	                 m.status, m.duration_s, m.run_created_at, m.run_started_at,
	                 m.run_completed_at, m.prior_conclusion, m.prior_completed_at, m.earlier_attempts
	          FROM ci_metrics m
	          JOIN project_workflows w ON w.project_id = m.project_id
	               AND w.workflow_id = m.workflow_id AND w.selected
	          WHERE TRUE`
	var args []any
	if since != nil {
		args = append(args, *since)
		query += fmt.Sprintf(` AND m.run_created_at >= $%d`, len(args))
	}
	if projectID != nil {
		args = append(args, *projectID)
		query += fmt.Sprintf(` AND m.project_id = $%d`, len(args))
	}
	query += ` ORDER BY m.run_created_at, m.run_id`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []model.MetricRow
	for rows.Next() {
		var row model.MetricRow
		if err := rows.Scan(&row.ProjectID, &row.RunID, &row.WorkflowID, &row.Workflow, &row.Event,
			&row.Branch, &row.Conclusion, &row.Status, &row.DurationSec, &row.CreatedAt,
			&row.StartedAt, &row.CompletedAt, &row.PriorConclusion, &row.PriorCompletedAt, &row.EarlierAttempts); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// JobPlatformRows returns job durations in the window for platform estimates.
func (s *Store) JobPlatformRows(ctx context.Context, since time.Time) ([]model.JobPlatformRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT j.project_id, j.name, j.runner_name, j.duration_s, j.started_at
		 FROM ci_jobs j
		 JOIN project_workflows w ON w.project_id = j.project_id
		      AND w.workflow_id = j.workflow_id AND w.selected
		 WHERE j.started_at >= $1 AND j.duration_s > 0`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []model.JobPlatformRow
	for rows.Next() {
		var row model.JobPlatformRow
		if err := rows.Scan(&row.ProjectID, &row.Name, &row.RunnerName, &row.DurationSec, &row.StartedAt); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// ListRuns returns recent runs for one project.
func (s *Store) ListRuns(ctx context.Context, projectID int64, limit, offset int) ([]model.RunRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.run_id, m.project_id, m.workflow_id, p.full_name, m.workflow,
		        m.event, m.branch, m.status, m.conclusion, m.run_created_at,
		        m.duration_s, m.html_url, m.pr_number, m.display_title, m.head_sha
		 FROM ci_metrics m
		 JOIN projects p ON p.id = m.project_id
		 JOIN project_workflows w ON w.project_id = m.project_id
		      AND w.workflow_id = m.workflow_id AND w.selected
		 WHERE m.project_id = $1
		 ORDER BY m.run_created_at DESC, m.run_id DESC
		 LIMIT $2 OFFSET $3`, projectID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []model.RunRow
	for rows.Next() {
		var run model.RunRow
		if err := rows.Scan(&run.RunID, &run.ProjectID, &run.WorkflowID, &run.Project,
			&run.Workflow, &run.Event, &run.Branch, &run.Status, &run.Conclusion,
			&run.CreatedAt, &run.DurationSec, &run.HTMLURL, &run.PRNumber,
			&run.DisplayTitle, &run.HeadSHA); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// runRowsSQL selects run rows with the run number and actor from the stored
// payload, which keeps the schema unchanged.
const runRowsSQL = `SELECT m.run_id, m.project_id, m.workflow_id, p.full_name, m.workflow,
	        m.event, m.branch, m.status, m.conclusion, m.run_created_at,
	        m.run_started_at, m.run_completed_at, m.duration_s, m.html_url,
	        m.pr_number, m.display_title, m.head_sha,
	        COALESCE((l.raw_run->>'run_number')::bigint, 0),
	        COALESCE(l.raw_run->'actor'->>'login', ''), m.run_attempt
	 FROM ci_metrics m
	 JOIN projects p ON p.id = m.project_id
	 JOIN project_workflows w ON w.project_id = m.project_id
	      AND w.workflow_id = m.workflow_id AND w.selected
	 LEFT JOIN ci_logs l ON l.project_id = m.project_id AND l.run_id = m.run_id`

// ListRecentRuns returns the latest completed runs across all projects.
func (s *Store) ListRecentRuns(ctx context.Context, limit int) ([]model.RunRow, error) {
	return s.queryRunRows(ctx, runRowsSQL+`
	 WHERE m.status = 'completed'
	 ORDER BY m.run_created_at DESC, m.run_id DESC
	 LIMIT $1`, limit)
}

// ListLatestCompletedRuns returns, newest completion first, the limit most recently completed runs of the projects of org (its login matched in any letter case) together with the perProject latest of each of those projects, so a re-run of an old run that finished just now is among them, another org's runs never take the place of this one's, and a quiet project still has its own latest passed or failed runs, which its card lists, even when its newest runs were cancelled or skipped. The ids are collected first, as an array, so both limits walk their indexes and the rows are then read by primary key instead of a scan of every run.
func (s *Store) ListLatestCompletedRuns(ctx context.Context, org string, limit, perProject int) ([]model.RunRow, error) {
	return s.queryRunRows(ctx, runRowsSQL+`
	 WHERE m.id = ANY (ARRAY(
	       (SELECT m.id FROM ci_metrics m
	        JOIN projects p ON p.id = m.project_id
	        JOIN orgs o ON o.id = p.org_id
	        JOIN project_workflows w ON w.project_id = m.project_id
	             AND w.workflow_id = m.workflow_id AND w.selected
	        WHERE m.status = 'completed' AND lower(o.login) = lower($1)
	        ORDER BY m.run_completed_at DESC NULLS LAST, m.run_id DESC
	        LIMIT $2)
	       UNION
	       (SELECT latest.id FROM projects p
	        JOIN orgs o ON o.id = p.org_id
	        CROSS JOIN LATERAL (
	              SELECT m.id FROM ci_metrics m
	              JOIN project_workflows w ON w.project_id = m.project_id
	                   AND w.workflow_id = m.workflow_id AND w.selected
	              WHERE m.project_id = p.id AND m.status = 'completed'
	                AND m.conclusion IN ('success', 'failure', 'timed_out', 'startup_failure', 'action_required')
	              ORDER BY m.run_completed_at DESC NULLS LAST, m.run_id DESC
	              LIMIT $3) latest
	        WHERE lower(o.login) = lower($1))))
	 ORDER BY m.run_completed_at DESC NULLS LAST, m.run_id DESC`, org, limit, perProject)
}

// ListActiveRuns returns runs that have not completed, created or (re-)started since the given time, so a re-run of an older run counts.
func (s *Store) ListActiveRuns(ctx context.Context, since time.Time) ([]model.RunRow, error) {
	return s.queryRunRows(ctx, runRowsSQL+`
	 WHERE m.status <> 'completed' AND (m.run_created_at >= $1 OR m.run_started_at >= $1)
	 ORDER BY m.run_created_at DESC, m.run_id DESC`, since)
}

func (s *Store) queryRunRows(ctx context.Context, query string, args ...any) ([]model.RunRow, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []model.RunRow
	for rows.Next() {
		var run model.RunRow
		if err := rows.Scan(&run.RunID, &run.ProjectID, &run.WorkflowID, &run.Project,
			&run.Workflow, &run.Event, &run.Branch, &run.Status, &run.Conclusion,
			&run.CreatedAt, &run.StartedAt, &run.CompletedAt, &run.DurationSec,
			&run.HTMLURL, &run.PRNumber, &run.DisplayTitle, &run.HeadSHA,
			&run.RunNumber, &run.Actor, &run.RunAttempt); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// ListSyncs returns recent sync telemetry for all projects.
func (s *Store) ListSyncs(ctx context.Context, limit int) ([]model.SyncRun, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s.id, s.project_id, COALESCE(p.full_name, ''), s.workflow, s.kind,
		        s.started_at, s.finished_at, s.status, s.pages, s.requests,
		        s.runs_seen, s.runs_inserted, s.runs_updated, s.duration_ms, s.error
		 FROM sync_runs s LEFT JOIN projects p ON p.id = s.project_id
		 ORDER BY s.started_at DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var syncs []model.SyncRun
	for rows.Next() {
		var run model.SyncRun
		if err := rows.Scan(&run.ID, &run.ProjectID, &run.Project, &run.Workflow,
			&run.Kind, &run.StartedAt, &run.FinishedAt, &run.Status, &run.Pages,
			&run.Requests, &run.RunsSeen, &run.RunsInserted, &run.RunsUpdated,
			&run.DurationMS, &run.Error); err != nil {
			return nil, err
		}
		syncs = append(syncs, run)
	}
	return syncs, rows.Err()
}

// LatestSyncs returns the most recent finished project sync per project: its "project" row carries the outcome of every workflow in the pass. A project without one, such as one synced only before those rows were written or still in its first pass, falls back to its most recent row of any kind.
func (s *Store) LatestSyncs(ctx context.Context) (map[int64]model.SyncRun, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (s.project_id)
		        s.id, s.project_id, COALESCE(p.full_name, ''), s.workflow, s.kind,
		        s.started_at, s.finished_at, s.status, s.pages, s.requests,
		        s.runs_seen, s.runs_inserted, s.runs_updated, s.duration_ms, s.error
		 FROM sync_runs s LEFT JOIN projects p ON p.id = s.project_id
		 WHERE s.project_id IS NOT NULL
		 ORDER BY s.project_id, (s.kind = 'project' AND s.status <> 'running') DESC,
		          s.started_at DESC, s.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]model.SyncRun)
	for rows.Next() {
		var run model.SyncRun
		if err := rows.Scan(&run.ID, &run.ProjectID, &run.Project, &run.Workflow,
			&run.Kind, &run.StartedAt, &run.FinishedAt, &run.Status, &run.Pages,
			&run.Requests, &run.RunsSeen, &run.RunsInserted, &run.RunsUpdated,
			&run.DurationMS, &run.Error); err != nil {
			return nil, err
		}
		if run.ProjectID != nil {
			result[*run.ProjectID] = run
		}
	}
	return result, rows.Err()
}

// LastRuns returns the most recent run per project.
func (s *Store) LastRuns(ctx context.Context) (map[int64]model.RunRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (m.project_id)
		        m.run_id, m.project_id, m.workflow_id, p.full_name, m.workflow,
		        m.event, m.branch, m.status, m.conclusion, m.run_created_at,
		        m.duration_s, m.html_url, m.pr_number, m.display_title, m.head_sha
		 FROM ci_metrics m
		 JOIN projects p ON p.id = m.project_id
		 JOIN project_workflows w ON w.project_id = m.project_id
		      AND w.workflow_id = m.workflow_id AND w.selected
		 ORDER BY m.project_id, m.run_created_at DESC, m.run_id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]model.RunRow)
	for rows.Next() {
		var run model.RunRow
		if err := rows.Scan(&run.RunID, &run.ProjectID, &run.WorkflowID, &run.Project,
			&run.Workflow, &run.Event, &run.Branch, &run.Status, &run.Conclusion,
			&run.CreatedAt, &run.DurationSec, &run.HTMLURL, &run.PRNumber,
			&run.DisplayTitle, &run.HeadSHA); err != nil {
			return nil, err
		}
		result[run.ProjectID] = run
	}
	return result, rows.Err()
}

// LastRunsByWorkflow returns the most recent run per project and workflow.
func (s *Store) LastRunsByWorkflow(ctx context.Context) (map[int64]map[int64]model.RunRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (m.project_id, m.workflow_id)
		        m.run_id, m.project_id, m.workflow_id, p.full_name, m.workflow,
		        m.event, m.branch, m.status, m.conclusion, m.run_created_at,
		        m.duration_s, m.html_url, m.pr_number, m.display_title, m.head_sha
		 FROM ci_metrics m
		 JOIN projects p ON p.id = m.project_id
		 JOIN project_workflows w ON w.project_id = m.project_id
		      AND w.workflow_id = m.workflow_id AND w.selected
		 ORDER BY m.project_id, m.workflow_id, m.run_created_at DESC, m.run_id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]map[int64]model.RunRow)
	for rows.Next() {
		var run model.RunRow
		if err := rows.Scan(&run.RunID, &run.ProjectID, &run.WorkflowID, &run.Project,
			&run.Workflow, &run.Event, &run.Branch, &run.Status, &run.Conclusion,
			&run.CreatedAt, &run.DurationSec, &run.HTMLURL, &run.PRNumber,
			&run.DisplayTitle, &run.HeadSHA); err != nil {
			return nil, err
		}
		if result[run.ProjectID] == nil {
			result[run.ProjectID] = make(map[int64]model.RunRow)
		}
		result[run.ProjectID][run.WorkflowID] = run
	}
	return result, rows.Err()
}
