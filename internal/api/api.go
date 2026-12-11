// Package api serves the status JSON API and the built web page.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yldm-tech/ci-status/internal/metrics"
	"github.com/yldm-tech/ci-status/internal/model"
)

const (
	defaultDays      = 30
	defaultWindow    = 1
	days30           = 30 * 24 * time.Hour
	maxDays          = 90
	defaultRunLimit  = 20
	maxRunLimit      = 100
	defaultSyncLimit = 20
	maxSyncLimit     = 100
	maxSyncAge       = 15 * time.Minute
)

// Store is the read side needed by the API.
type Store interface {
	Ping(ctx context.Context) error
	ListProjects(ctx context.Context) ([]model.Project, error)
	ProjectByID(ctx context.Context, id int64) (model.Project, error)
	ListMetricRows(ctx context.Context, projectID *int64, since time.Time) ([]model.MetricRow, error)
	ListRuns(ctx context.Context, projectID int64, limit, offset int) ([]model.RunRow, error)
	ListRecentRuns(ctx context.Context, limit int) ([]model.RunRow, error)
	ListLatestCompletedRuns(ctx context.Context, org string, limit, perProject int) ([]model.RunRow, error)
	ListSyncs(ctx context.Context, limit int) ([]model.SyncRun, error)
	LatestSyncs(ctx context.Context) (map[int64]model.SyncRun, error)
	LastRuns(ctx context.Context) (map[int64]model.RunRow, error)
	LastRunsByWorkflow(ctx context.Context) (map[int64]map[int64]model.RunRow, error)
	AllSelectedWorkflows(ctx context.Context) (map[int64][]model.Workflow, error)
	AllJobComponents(ctx context.Context, since time.Time) (map[int64]map[int64][]model.JobComponent, error)
	AllLatestJobs(ctx context.Context) (map[int64]map[int64][]model.Job, error)
	CountMetrics(ctx context.Context) (int, error)
	JobPlatformRows(ctx context.Context, since time.Time) ([]model.JobPlatformRow, error)
	ListAllMetricRows(ctx context.Context) ([]model.MetricRow, error)
	ListActiveRuns(ctx context.Context, since time.Time) ([]model.RunRow, error)
}

// Server serves the JSON API and static assets.
type Server struct {
	st     Store
	webDir string
	now    func() time.Time
	org    string
	// syncInterval is the scheduler tick; zero means unknown, which keeps the plain maxSyncAge threshold.
	syncInterval time.Duration
	// private marks an instance that stores private repositories and sits behind an access gate: nothing it serves may be indexed or kept by a shared cache.
	private bool
}

// New returns a server for the given store and web build directory.
func New(st Store, webDir string) *Server {
	return &Server{st: st, webDir: webDir, now: time.Now}
}

// WithOrg sets the org the observatory and game report; without it the first stored project's org is used.
func (s *Server) WithOrg(org string) *Server {
	s.org = org
	return s
}

// WithPrivate marks the instance as one that serves private repositories (config.Config.AllowPrivateRepos): robots.txt disallows everything, there is no sitemap, every response carries X-Robots-Tag: noindex, and API responses are not to be stored by any cache.
func (s *Server) WithPrivate(private bool) *Server {
	s.private = private
	return s
}

// WithSyncInterval sets the scheduler tick, so /api/status judges sync freshness against the configured SYNC_INTERVAL.
func (s *Server) WithSyncInterval(interval time.Duration) *Server {
	s.syncInterval = interval
	return s
}

// maxSyncAge is how old the newest finished pass may be before ingestion counts as stale: three scheduler ticks, and never less than the default maxSyncAge.
func (s *Server) maxSyncAge() time.Duration {
	return max(maxSyncAge, 3*s.syncInterval)
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/projects", s.handleProjects)
	mux.HandleFunc("GET /api/projects/{id}/metrics", s.handleProjectMetrics)
	mux.HandleFunc("GET /api/projects/{id}/runs", s.handleProjectRuns)
	mux.HandleFunc("GET /api/runs", s.handleRuns)
	mux.HandleFunc("GET /api/syncs", s.handleSyncs)
	mux.HandleFunc("GET /api/observatory", s.handleObservatory)
	mux.HandleFunc("GET /robots.txt", s.handleRobots)
	mux.HandleFunc("GET /sitemap.xml", s.handleSitemap)
	mux.HandleFunc("GET /"+orgIconFile, s.handleOrgIcon)
	mux.HandleFunc("GET /{path...}", s.handleWeb)
	if !s.private {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		mux.ServeHTTP(w, r)
	})
}

type syncInfo struct {
	At         time.Time `json:"at"`
	Status     string    `json:"status"`
	Pages      int       `json:"pages"`
	Requests   int       `json:"requests"`
	DurationMS int64     `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
	AgeSeconds int64     `json:"age_seconds"`
}

type statusResponse struct {
	Overall          string              `json:"overall"`
	GeneratedAt      time.Time           `json:"generated_at"`
	WindowDays       int                 `json:"window_days"`
	Totals           metrics.WindowStats `json:"totals"`
	IngestionHealthy bool                `json:"ingestion_healthy"`
	LastSync         *syncInfo           `json:"last_sync"`
	StoredRuns       int                 `json:"stored_runs"`
	Projects         int                 `json:"projects"`
	Workflows        int                 `json:"workflows"`
}

type runInfo struct {
	RunID       int64     `json:"run_id"`
	Project     string    `json:"project"`
	Workflow    string    `json:"workflow"`
	Title       string    `json:"title"`
	SHA         string    `json:"sha"`
	PRNumber    *int      `json:"pr_number"`
	Event       string    `json:"event"`
	Branch      string    `json:"branch"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	CreatedAt   time.Time `json:"created_at"`
	DurationSec int64     `json:"duration_s"`
	HTMLURL     string    `json:"html_url"`
}

type durationDay struct {
	Date           string `json:"date"`
	Runs           int    `json:"runs"`
	AverageSeconds *int64 `json:"average_s"`
	P50Seconds     *int64 `json:"p50_s"`
	MaxSeconds     *int64 `json:"max_s"`
}

type jobComponentInfo struct {
	Name           string `json:"name"`
	Samples        int    `json:"samples"`
	AverageSeconds *int64 `json:"average_s"`
	P50Seconds     *int64 `json:"p50_s"`
}

type jobInfo struct {
	JobID       int64      `json:"job_id"`
	Name        string     `json:"name"`
	Conclusion  string     `json:"conclusion"`
	DurationSec int64      `json:"duration_s"`
	StartedAt   *time.Time `json:"started_at"`
}

type workflowInfo struct {
	WorkflowID    int64               `json:"workflow_id"`
	Name          string              `json:"name"`
	Path          string              `json:"path"`
	Stats         metrics.WindowStats `json:"stats"`
	LastRun       *runInfo            `json:"last_run"`
	DurationTrend []durationDay       `json:"duration_trend"`
	Components    []jobComponentInfo  `json:"components"`
	LatestJobs    []jobInfo           `json:"latest_jobs"`
}

type projectInfo struct {
	ID        int64               `json:"id"`
	Org       string              `json:"org"`
	FullName  string              `json:"full_name"`
	Enabled   bool                `json:"enabled"`
	Archived  bool                `json:"archived"`
	Stats     metrics.WindowStats `json:"stats"`
	Daily     []metrics.DayBucket `json:"daily"`
	Workflows []workflowInfo      `json:"workflows"`
	LastRun   *runInfo            `json:"last_run"`
	LastSync  *syncInfo           `json:"last_sync"`
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.st.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	days := queryInt(r, "days", defaultWindow, 1, maxDays)
	rows, err := s.st.ListMetricRows(r.Context(), nil, now.Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		s.serverError(w, "list metric rows", err)
		return
	}
	latestSyncs, err := s.st.LatestSyncs(r.Context())
	if err != nil {
		s.serverError(w, "latest syncs", err)
		return
	}
	projects, err := s.st.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, "list projects", err)
		return
	}
	workflows, err := s.st.AllSelectedWorkflows(r.Context())
	if err != nil {
		s.serverError(w, "selected workflows", err)
		return
	}
	storedRuns, err := s.st.CountMetrics(r.Context())
	if err != nil {
		s.serverError(w, "count metrics", err)
		return
	}
	workflowCount := 0
	for _, list := range workflows {
		workflowCount += len(list)
	}

	// Projects sync concurrently and each writes a project row plus per-workflow rows, so the newest row of any kind is an arbitrary one. Health is judged on every project's latest finished pass instead: the newest must be fresh, and fewer than half of the fresh ones may have failed. One repository GitHub keeps refusing fails only its own pass, while a broken token, database or rate limit fails most of them.
	maxAge := s.maxSyncAge()
	var newest *model.SyncRun
	fresh, freshFailed := 0, 0
	for _, run := range latestSyncs {
		if run.Status == "running" {
			continue
		}
		if newest == nil || run.StartedAt.After(newest.StartedAt) || (run.StartedAt.Equal(newest.StartedAt) && run.ID > newest.ID) {
			newest = &run
		}
		// A repository without selected workflows finishes its pass without calling GitHub, so the pass says nothing about whether ingestion works and must not outvote the passes that did fail.
		if run.Status == "no_workflows" && run.Requests == 0 {
			continue
		}
		if now.Sub(run.StartedAt) <= maxAge {
			fresh++
			if run.Status == "failed" {
				freshFailed++
			}
		}
	}
	failed := fresh > 0 && 2*freshFailed >= fresh
	if newest == nil {
		// No project pass has finished yet, for example before the first project sync: fall back to the newest finished row of any kind, such as discovery.
		syncs, err := s.st.ListSyncs(r.Context(), maxSyncLimit)
		if err != nil {
			s.serverError(w, "list syncs", err)
			return
		}
		for i := range syncs {
			if syncs[i].Status != "running" {
				newest = &syncs[i]
				failed = syncs[i].Status == "failed"
				break
			}
		}
	}
	var lastSync *syncInfo
	if newest != nil {
		info := syncInfoFrom(*newest, now)
		lastSync = &info
	}

	healthy := lastSync != nil && !failed && lastSync.AgeSeconds <= int64(maxAge.Seconds())
	totals := metrics.Summarize(rows)
	response := statusResponse{
		Overall:          metrics.Overall(totals),
		GeneratedAt:      now.UTC(),
		WindowDays:       days,
		Totals:           totals,
		IngestionHealthy: healthy,
		LastSync:         lastSync,
		StoredRuns:       storedRuns,
		Projects:         len(projects),
		Workflows:        workflowCount,
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	days := queryInt(r, "days", defaultWindow, 1, maxDays)
	projects, err := s.st.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, "list projects", err)
		return
	}
	// Rows cover both the requested window and the 30-day buckets and trends, whichever reaches further back.
	windowStart := now.Add(-time.Duration(days) * 24 * time.Hour)
	since := now.Add(-1 * days30)
	if windowStart.Before(since) {
		since = windowStart
	}
	rows, err := s.st.ListMetricRows(r.Context(), nil, since)
	if err != nil {
		s.serverError(w, "list metric rows", err)
		return
	}
	windowRows := filterSince(rows, windowStart)
	trendRows := filterSince(rows, now.Add(-1*days30))
	lastRuns, err := s.st.LastRuns(r.Context())
	if err != nil {
		s.serverError(w, "last runs", err)
		return
	}
	lastByWorkflow, err := s.st.LastRunsByWorkflow(r.Context())
	if err != nil {
		s.serverError(w, "last runs by workflow", err)
		return
	}
	workflows, err := s.st.AllSelectedWorkflows(r.Context())
	if err != nil {
		s.serverError(w, "selected workflows", err)
		return
	}
	components, err := s.st.AllJobComponents(r.Context(), now.Add(-1*days30))
	if err != nil {
		s.serverError(w, "job components", err)
		return
	}
	latestJobs, err := s.st.AllLatestJobs(r.Context())
	if err != nil {
		s.serverError(w, "latest jobs", err)
		return
	}
	latestSyncs, err := s.st.LatestSyncs(r.Context())
	if err != nil {
		s.serverError(w, "latest syncs", err)
		return
	}

	byProject := groupRows(trendRows)
	windowByProject := groupRows(windowRows)
	infos := make([]projectInfo, 0, len(projects))
	for _, project := range projects {
		projectRows := windowByProject[project.ID]
		info := projectInfo{
			ID:       project.ID,
			Org:      project.OrgLogin,
			FullName: project.FullName,
			Enabled:  project.Enabled,
			Archived: project.Archived,
			Stats:    metrics.Summarize(projectRows),
			Daily:    metrics.DailyBuckets(byProject[project.ID], now, 30),
			Workflows: workflowInfos(workflows[project.ID], projectRows, byProject[project.ID],
				lastByWorkflow[project.ID], components[project.ID], latestJobs[project.ID], now),
		}
		if run, ok := lastRuns[project.ID]; ok {
			converted := runInfoFrom(run)
			info.LastRun = &converted
		}
		if sync, ok := latestSyncs[project.ID]; ok {
			converted := syncInfoFrom(sync, now)
			info.LastSync = &converted
		}
		infos = append(infos, info)
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": infos, "days": days, "generated_at": now.UTC()})
}

func (s *Server) handleProjectMetrics(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	project, err := s.st.ProjectByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		s.serverError(w, "project by id", err)
		return
	}
	days := queryInt(r, "days", defaultDays, 1, maxDays)
	now := s.now()
	rows, err := s.st.ListMetricRows(r.Context(), &id, metrics.WindowStart(now, days))
	if err != nil {
		s.serverError(w, "list metric rows", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": map[string]any{"id": project.ID, "full_name": project.FullName},
		"days":    days,
		"stats":   metrics.Summarize(rows),
		"daily":   metrics.DailyBuckets(rows, now, days),
	})
}

func (s *Server) handleProjectRuns(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if _, err := s.st.ProjectByID(r.Context(), id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		s.serverError(w, "project by id", err)
		return
	}
	limit := queryInt(r, "limit", defaultRunLimit, 1, maxRunLimit)
	offset := queryInt(r, "offset", 0, 0, 1_000_000)
	runs, err := s.st.ListRuns(r.Context(), id, limit, offset)
	if err != nil {
		s.serverError(w, "list runs", err)
		return
	}
	infos := make([]runInfo, 0, len(runs))
	for _, run := range runs {
		infos = append(infos, runInfoFrom(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": infos, "limit": limit, "offset": offset})
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	limit := queryInt(r, "limit", defaultRunLimit, 1, maxRunLimit)
	runs, err := s.st.ListRecentRuns(r.Context(), limit)
	if err != nil {
		s.serverError(w, "list recent runs", err)
		return
	}
	infos := make([]runInfo, 0, len(runs))
	for _, run := range runs {
		infos = append(infos, runInfoFrom(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": infos})
}

func (s *Server) handleSyncs(w http.ResponseWriter, r *http.Request) {
	limit := queryInt(r, "limit", defaultSyncLimit, 1, maxSyncLimit)
	syncs, err := s.st.ListSyncs(r.Context(), limit)
	if err != nil {
		s.serverError(w, "list syncs", err)
		return
	}
	now := s.now()
	type syncRow struct {
		syncInfo
		ID           int64      `json:"id"`
		Project      string     `json:"project"`
		Workflow     string     `json:"workflow"`
		Kind         string     `json:"kind"`
		FinishedAt   *time.Time `json:"finished_at"`
		RunsSeen     int        `json:"runs_seen"`
		RunsInserted int        `json:"runs_inserted"`
		RunsUpdated  int        `json:"runs_updated"`
	}
	rows := make([]syncRow, 0, len(syncs))
	for _, sync := range syncs {
		rows = append(rows, syncRow{
			syncInfo:     syncInfoFrom(sync, now),
			ID:           sync.ID,
			Project:      sync.Project,
			Workflow:     sync.Workflow,
			Kind:         sync.Kind,
			FinishedAt:   sync.FinishedAt,
			RunsSeen:     sync.RunsSeen,
			RunsInserted: sync.RunsInserted,
			RunsUpdated:  sync.RunsUpdated,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"syncs": rows})
}

var hashedAsset = regexp.MustCompile(`\.[0-9a-f]{8,}\.`)

func (s *Server) handleWeb(w http.ResponseWriter, r *http.Request) {
	// Unknown API paths are API errors, not app routes.
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if s.webDir == "" {
		http.NotFound(w, r)
		return
	}
	clean := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if clean == "." {
		clean = ""
	}
	target := filepath.Join(s.webDir, clean)
	rel, err := filepath.Rel(s.webDir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		// A file asked for with a trailing slash, such as /index.html/, would load its relative assets under a directory that does not hold them; send it to the file's own URL. Cleaning dropped the slash, so the raw path decides.
		if strings.HasSuffix(r.URL.Path, "/") {
			// An escaped leading slash (%2F) survives the one TrimPrefix above, so strip every leading slash; otherwise the Location starts with // and browsers read it as another host.
			location := path.Clean("/" + strings.TrimLeft(filepath.ToSlash(clean), "/"))
			if location == "/index.html" {
				location = "/"
			}
			http.Redirect(w, r, (&url.URL{Path: location}).EscapedPath(), http.StatusFound)
			return
		}
		if s.brandedDocument(w, r, target) {
			return
		}
		serveStatic(w, r, target)
		return
	}
	// A missing path with an extension is an asset, not an app route.
	if filepath.Ext(clean) != "" {
		http.NotFound(w, r)
		return
	}
	index := filepath.Join(s.webDir, "index.html")
	if _, err := os.Stat(index); err != nil {
		http.NotFound(w, r)
		return
	}
	// index.html loads its assets by relative URL and the app has no path routes, so a nested path, including one segment with a trailing slash such as /foo/ or a directory such as /assets/, would resolve them under a directory that does not hold them; send it to the root instead. The raw path decides, because cleaning drops the trailing slash.
	if strings.Contains(strings.TrimPrefix(r.URL.Path, "/"), "/") {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if s.brandedDocument(w, r, index) {
		return
	}
	serveStatic(w, r, index)
}

func serveStatic(w http.ResponseWriter, r *http.Request, target string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	contentType := mime.TypeByExtension(filepath.Ext(target))
	switch filepath.Ext(target) {
	case ".wasm":
		contentType = "application/wasm"
	case ".webmanifest":
		contentType = "application/manifest+json"
	}
	revalidate := !hashedAsset.MatchString(filepath.Base(target))
	if revalidate {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	encoding, path, variants := precompressed(r, target)
	// Every response of a URL that has encoded variants depends on Accept-Encoding, the identity one included.
	if variants {
		w.Header().Add("Vary", "Accept-Encoding")
	}
	if encoding != "" {
		w.Header().Set("Content-Encoding", encoding)
		serveContent(w, r, path, contentType, revalidate)
		return
	}
	serveContent(w, r, target, contentType, revalidate)
}

// precompressed picks the encoded variant of target the request accepts; variants reports whether any variant exists.
func precompressed(r *http.Request, target string) (encoding, path string, variants bool) {
	candidates := []struct{ encoding, suffix string }{{"br", ".br"}, {"gzip", ".gz"}}
	for _, candidate := range candidates {
		path := target + candidate.suffix
		if _, err := os.Stat(path); err != nil {
			continue
		}
		variants = true
		if acceptsEncoding(r.Header.Get("Accept-Encoding"), candidate.encoding) {
			return candidate.encoding, path, true
		}
	}
	return "", "", variants
}

// acceptsEncoding reports whether an Accept-Encoding header allows encoding: coding names are case-insensitive, q=0 refuses a coding, and "*" covers codings not listed (RFC 9110 section 12.5.3).
func acceptsEncoding(header, encoding string) bool {
	wildcard := false
	for _, part := range strings.Split(header, ",") {
		params := strings.Split(part, ";")
		name := strings.TrimSpace(params[0])
		if name == "" {
			continue
		}
		accepted := true
		for _, param := range params[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			accepted = err == nil && q > 0
		}
		if strings.EqualFold(name, encoding) {
			return accepted
		}
		if name == "*" {
			wildcard = accepted
		}
	}
	return wildcard
}

type etagEntry struct {
	modTime time.Time
	size    int64
	etag    string
}

// etags caches content ETags of revalidated files by path, keyed again by mtime and size so a replaced file is hashed afresh.
var etags sync.Map

// contentETag returns a strong ETag from the file's content, so a rollback to an older build with an older mtime is still seen as a change.
func contentETag(file *os.File, path string, info os.FileInfo) (string, error) {
	if cached, ok := etags.Load(path); ok {
		entry := cached.(etagEntry)
		if entry.modTime.Equal(info.ModTime()) && entry.size == info.Size() {
			return entry.etag, nil
		}
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	etag := `"` + hex.EncodeToString(hash.Sum(nil)[:16]) + `"`
	etags.Store(path, etagEntry{modTime: info.ModTime(), size: info.Size(), etag: etag})
	return etag, nil
}

func serveContent(w http.ResponseWriter, r *http.Request, path, contentType string, revalidate bool) {
	file, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if revalidate {
		etag, err := contentETag(file, path, info)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", etag)
	}
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), file)
}

func (s *Server) serverError(w http.ResponseWriter, action string, err error) {
	log.Printf("api: %s: %v", action, err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func workflowInfos(workflows []model.Workflow, rows, trendRows []model.MetricRow, last map[int64]model.RunRow,
	components map[int64][]model.JobComponent, latestJobs map[int64][]model.Job, now time.Time) []workflowInfo {
	infos := make([]workflowInfo, 0, len(workflows))
	for _, workflow := range workflows {
		var workflowRows, workflowTrendRows []model.MetricRow
		for _, row := range rows {
			if row.WorkflowID == workflow.WorkflowID {
				workflowRows = append(workflowRows, row)
			}
		}
		for _, row := range trendRows {
			if row.WorkflowID == workflow.WorkflowID {
				workflowTrendRows = append(workflowTrendRows, row)
			}
		}
		info := workflowInfo{
			WorkflowID:    workflow.WorkflowID,
			Name:          workflow.Name,
			Path:          workflow.Path,
			Stats:         metrics.Summarize(workflowRows),
			DurationTrend: durationTrend(workflowTrendRows, now, defaultDays),
			Components:    componentInfos(components[workflow.WorkflowID]),
			LatestJobs:    jobInfos(latestJobs[workflow.WorkflowID]),
		}
		if run, ok := last[workflow.WorkflowID]; ok {
			converted := runInfoFrom(run)
			info.LastRun = &converted
		}
		infos = append(infos, info)
	}
	return infos
}

func durationTrend(rows []model.MetricRow, now time.Time, days int) []durationDay {
	if days <= 0 {
		return nil
	}
	start := metrics.WindowStart(now, days)
	buckets := make([]durationDay, days)
	index := make(map[string]int, days)
	sums := make([]int64, days)
	durations := make([][]int64, days)
	maxes := make([]int64, days)
	for i := range buckets {
		date := start.AddDate(0, 0, i).Format("2006-01-02")
		buckets[i].Date = date
		index[date] = i
	}
	for _, row := range rows {
		if row.Status != "completed" || row.DurationSec <= 0 {
			continue
		}
		if !metrics.IsSuccess(row.Conclusion) && !metrics.IsFailure(row.Conclusion) {
			continue
		}
		i, ok := index[row.CreatedAt.UTC().Format("2006-01-02")]
		if !ok {
			continue
		}
		buckets[i].Runs++
		sums[i] += row.DurationSec
		durations[i] = append(durations[i], row.DurationSec)
		if row.DurationSec > maxes[i] {
			maxes[i] = row.DurationSec
		}
	}
	for i := range buckets {
		if buckets[i].Runs == 0 {
			continue
		}
		average := sums[i] / int64(buckets[i].Runs)
		p50 := metrics.Percentile(durations[i], 0.5)
		maximum := maxes[i]
		buckets[i].AverageSeconds = &average
		buckets[i].P50Seconds = &p50
		buckets[i].MaxSeconds = &maximum
	}
	return buckets
}

func componentInfos(components []model.JobComponent) []jobComponentInfo {
	const limit = 6
	infos := make([]jobComponentInfo, 0, len(components))
	for _, component := range components {
		if len(infos) >= limit {
			break
		}
		infos = append(infos, jobComponentInfo{
			Name:           component.Name,
			Samples:        component.Samples,
			AverageSeconds: component.AverageSeconds,
			P50Seconds:     component.P50Seconds,
		})
	}
	return infos
}

func jobInfos(jobs []model.Job) []jobInfo {
	infos := make([]jobInfo, 0, len(jobs))
	for _, job := range jobs {
		infos = append(infos, jobInfo{
			JobID:       job.JobID,
			Name:        job.Name,
			Conclusion:  job.Conclusion,
			DurationSec: job.DurationSec,
			StartedAt:   job.StartedAt,
		})
	}
	return infos
}

func groupRows(rows []model.MetricRow) map[int64][]model.MetricRow {
	grouped := make(map[int64][]model.MetricRow)
	for _, row := range rows {
		grouped[row.ProjectID] = append(grouped[row.ProjectID], row)
	}
	return grouped
}

func filterSince(rows []model.MetricRow, since time.Time) []model.MetricRow {
	filtered := make([]model.MetricRow, 0, len(rows))
	for _, row := range rows {
		if !row.CreatedAt.Before(since) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func runInfoFrom(run model.RunRow) runInfo {
	return runInfo{
		RunID:       run.RunID,
		Project:     run.Project,
		Workflow:    run.Workflow,
		Title:       run.DisplayTitle,
		SHA:         run.HeadSHA,
		PRNumber:    run.PRNumber,
		Event:       run.Event,
		Branch:      run.Branch,
		Status:      run.Status,
		Conclusion:  run.Conclusion,
		CreatedAt:   run.CreatedAt.UTC(),
		DurationSec: run.DurationSec,
		HTMLURL:     run.HTMLURL,
	}
}

func syncInfoFrom(sync model.SyncRun, now time.Time) syncInfo {
	age := int64(now.Sub(sync.StartedAt).Seconds())
	if age < 0 {
		age = 0
	}
	return syncInfo{
		At:         sync.StartedAt.UTC(),
		Status:     sync.Status,
		Pages:      sync.Pages,
		Requests:   sync.Requests,
		DurationMS: sync.DurationMS,
		Error:      sync.Error,
		AgeSeconds: age,
	}
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid project id")
		return 0, false
	}
	return id, true
}

func queryInt(r *http.Request, key string, fallback, min, max int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	// An out-of-range number comes back clamped to the int range with ErrRange, so it is clamped below like any other value outside [min, max].
	value, err := strconv.Atoi(raw)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return fallback
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("api: write json: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
