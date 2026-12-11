// Package ingest pulls GitHub Actions runs into the store, one workflow at a
// time.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/yldm-tech/ci-status/internal/github"
	"github.com/yldm-tech/ci-status/internal/metrics"
	"github.com/yldm-tech/ci-status/internal/model"
)

const (
	runsPerPage       = 100
	globalConcurrency = 2
	// maxRunPages is how deep a workflow's runs listing is read: GitHub exposes about the newest 1,000 runs.
	maxRunPages = 10
	// unfinishedRunsPerWorkflow caps how many stored queued or running runs outside the listed pages are re-read per sync.
	unfinishedRunsPerWorkflow = 5
	// priorAttemptsPerSync caps how many earlier attempts of re-run runs, finished before any sync saw them, are read per project sync.
	priorAttemptsPerSync = 5
)

var (
	// errRateLimitPause stops a sync while GitHub's rate limit is in force.
	errRateLimitPause = errors.New("paused by a GitHub rate limit")
	// errNotPublic stops a sync of a repository that is private or no longer visible: its runs must not be stored or served.
	errNotPublic = errors.New("the repository is not public")
	// errMoved stops a sync of a project whose name GitHub now answers with another repository, or with the repository moved to another owner: it is no longer this project of the org.
	errMoved = errors.New("the repository moved or was replaced")
	// errInvalidProjectName is a stored project name that is not owner/repo.
	errInvalidProjectName = errors.New("invalid project name")
)

// publicError is the text of err that may be stored in sync_runs, which the API serves to anyone. GitHub's API errors, the rate-limit pause and timeouts are kept; any other error, such as a database or network error that can name hosts, users and addresses, becomes "internal error" and stays in the logs only.
func publicError(err error) string {
	var apiErr *github.APIError
	switch {
	case errors.As(err, &apiErr):
		return apiErr.Error()
	case errors.Is(err, errRateLimitPause), errors.Is(err, errNotPublic), errors.Is(err, errMoved), errors.Is(err, errInvalidProjectName):
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	}
	return "internal error"
}

// isNotFound reports whether GitHub answered 404, which it also does for a private repository the token cannot read.
func isNotFound(err error) bool {
	var apiErr *github.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 404
}

// isRepoUnavailable reports whether GitHub's answer for a repository shows it is out of public sight for good: 404 for one deleted or made private, 451 for one blocked for legal reasons such as a DMCA takedown, and 403 "Repository access blocked" for one disabled for a terms-of-service violation. A rate limit or any other 403 is not.
func isRepoUnavailable(err error) bool {
	var apiErr *github.APIError
	if !errors.As(err, &apiErr) || apiErr.RateLimited {
		return false
	}
	switch apiErr.Status {
	case 404, 451:
		return true
	case 403:
		return strings.Contains(strings.ToLower(apiErr.Message), "access blocked")
	}
	return false
}

// Store is the write side needed by ingestion.
type Store interface {
	AcquireProjectLock(ctx context.Context, projectID int64) (acquired bool, release func(), err error)
	UpsertOrg(ctx context.Context, login string) (int64, error)
	FindOrgLogin(ctx context.Context, login string) (string, error)
	UpsertProject(ctx context.Context, orgID, githubID int64, fullName string, archived bool) (model.Project, error)
	ListOrgProjects(ctx context.Context, orgID int64) ([]model.Project, error)
	DeleteProject(ctx context.Context, projectID int64) error
	ListProjectsForSync(ctx context.Context, limit int) ([]model.Project, error)
	ListProjectsForTick(ctx context.Context, neverSynced, synced int) ([]model.Project, error)
	SetProjectRepo(ctx context.Context, projectID int64, defaultBranch string, syncedAt time.Time) error
	UpsertWorkflow(ctx context.Context, projectID, workflowID int64, name, workflowPath string, selected bool) error
	DeselectUnlistedWorkflows(ctx context.Context, projectID int64, listed []int64) error
	ListSelectedWorkflows(ctx context.Context, projectID int64) ([]model.Workflow, error)
	UpsertRun(ctx context.Context, projectID int64, rawRun, rawJobs []byte, m model.Metric) (bool, error)
	JobCandidates(ctx context.Context, projectID, workflowID int64, since time.Time, limit int) ([]int64, error)
	JobsFetched(ctx context.Context, projectID int64, runIDs []int64) (map[int64]bool, error)
	UnfinishedRuns(ctx context.Context, projectID, workflowID, skipFrom, skipTo int64, limit int) ([]int64, error)
	DeleteRun(ctx context.Context, projectID, runID int64) error
	TouchRun(ctx context.Context, projectID, runID int64) error
	PriorAttemptsWanted(ctx context.Context, projectID int64, limit int) ([]model.PriorAttempt, error)
	SetPriorAttempt(ctx context.Context, projectID, runID int64, attempt int, conclusion string, completedAt *time.Time) error
	DeferPriorAttempts(ctx context.Context, projectID, runID int64) error
	SaveJobs(ctx context.Context, projectID, runID int64, total, failed int, rawJobs []byte, jobs []model.Job) error
	UpdateProjectSync(ctx context.Context, projectID, watermark int64, syncedAt time.Time) error
	UpdateWorkflowSync(ctx context.Context, projectID, workflowID, watermark int64, syncedAt time.Time) error
	SaveWorkflowETag(ctx context.Context, projectID, workflowID int64, etag string) error
	SetWorkflowBackfill(ctx context.Context, projectID, workflowID, topRunID int64, page int) error
	StartSyncRun(ctx context.Context, projectID *int64, kind, workflow string) (int64, error)
	FinishSyncRun(ctx context.Context, id int64, result model.SyncResult) error
}

// Options configures one service instance.
type Options struct {
	MaxPages        int
	ProjectTimeout  time.Duration
	ProjectsPerTick int
	// FirstSyncsPerTick is the number of extra slots per tick for projects that have never been synced; zero means 3*ProjectsPerTick. A first sync in RunOnce fetches runs only, so these slots stay cheap.
	FirstSyncsPerTick int
	JobsPerSync       int
	JobsPerProject    int
	JobTrendDays      int
	WorkflowRefresh   time.Duration
	// AllowPrivate stores and syncs the org's private and internal repositories too, for an instance behind an access gate; see config.Config.AllowPrivateRepos. Off, a repository that is not public is never stored and one that stops being public is removed.
	AllowPrivate bool
	Now          func() time.Time
	Logf         func(format string, args ...any)
}

// Service coordinates discovery and workflow ingestion.
type Service struct {
	gh  github.Client
	st  Store
	opt Options

	mu sync.Mutex
	// pausedUntil is when GitHub's last rate limit ends; no requests are sent before it.
	pausedUntil time.Time
}

// projectSync is the state shared by the workflows of one project sync.
type projectSync struct {
	// pages is the page budget left for the project; a 304 costs nothing.
	pages int
	// jobs is the budget left for listing the jobs of failed runs met while paging.
	jobs int
	// rateLimited is set once GitHub rate-limits a request; nothing more is sent.
	rateLimited bool
}

// noteErr records a rate limit from err: it stops the current sync and, when GitHub said how long to wait, pauses every sync until then.
func (s *Service) noteErr(state *projectSync, err error) {
	var apiErr *github.APIError
	if !errors.As(err, &apiErr) || !apiErr.RateLimited {
		return
	}
	if state != nil {
		state.rateLimited = true
	}
	if apiErr.RetryAfter > 0 {
		until := s.opt.Now().Add(apiErr.RetryAfter)
		s.mu.Lock()
		if until.After(s.pausedUntil) {
			s.pausedUntil = until
		}
		s.mu.Unlock()
	}
}

// halted reports whether the sync must stop sending requests: GitHub rate-limited it or another sync, or the context ended.
func (s *Service) halted(ctx context.Context, state *projectSync) bool {
	if ctx.Err() != nil {
		return true
	}
	if !state.rateLimited && s.paused() {
		state.rateLimited = true
	}
	return state.rateLimited
}

func (s *Service) paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opt.Now().Before(s.pausedUntil)
}

// New returns a service with defaults for zero option fields.
func New(gh github.Client, st Store, opt Options) *Service {
	if opt.MaxPages <= 0 {
		opt.MaxPages = 3
	}
	if opt.ProjectTimeout <= 0 {
		opt.ProjectTimeout = time.Minute
	}
	if opt.ProjectsPerTick <= 0 {
		opt.ProjectsPerTick = 6
	}
	if opt.FirstSyncsPerTick <= 0 {
		opt.FirstSyncsPerTick = 3 * opt.ProjectsPerTick
	}
	if opt.JobsPerSync <= 0 {
		opt.JobsPerSync = 20
	}
	if opt.JobsPerProject <= 0 {
		opt.JobsPerProject = 6
	}
	if opt.JobTrendDays <= 0 {
		opt.JobTrendDays = 14
	}
	if opt.WorkflowRefresh <= 0 {
		opt.WorkflowRefresh = 24 * time.Hour
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}
	return &Service{gh: gh, st: st, opt: opt}
}

// DiscoverOrg upserts the org and its public repositories.
func (s *Service) DiscoverOrg(ctx context.Context, login string) (int, error) {
	syncID, err := s.st.StartSyncRun(ctx, nil, "discovery", "")
	if err != nil {
		return 0, err
	}
	result := model.SyncResult{Status: "done"}
	defer func() {
		// The caller's context may have ended, which is often why discovery failed; the row must still leave "running".
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.st.FinishSyncRun(finishCtx, syncID, result); err != nil {
			s.opt.Logf("finish discovery telemetry %d: %v", syncID, err)
		}
	}()

	repos, err := s.gh.ListOrgRepos(ctx, login, s.opt.AllowPrivate)
	if err != nil {
		// The pages read before the failure are not reported; at least the failed request was sent.
		result.Requests = 1
		result.Status = "failed"
		result.Error = publicError(err)
		return 0, err
	}
	result.Pages = (len(repos) + runsPerPage - 1) / runsPerPage
	result.Requests = listingRequests(len(repos), github.MaxOrgRepos)
	result.RunsSeen = len(repos)

	// GitHub matches the org name in any letter case; store its own spelling so a differently typed login does not create a second org and move every project onto it.
	spelled := false
	for _, repo := range repos {
		if owner, _, ok := strings.Cut(repo.FullName, "/"); ok && strings.EqualFold(owner, login) {
			login, spelled = owner, true
			break
		}
	}
	if !spelled {
		// A listing with no repositories does not show GitHub's spelling; an org already stored under another letter case is that org, whose projects the listing must be checked against.
		stored, err := s.st.FindOrgLogin(ctx, login)
		if err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			return 0, err
		}
		if stored != "" {
			login = stored
		}
	}
	orgID, err := s.st.UpsertOrg(ctx, login)
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return 0, err
	}
	// A disabled repository is out of public sight even though the listing holds it, so it is treated as unlisted: never stored, and removed once GitHub confirms it if it was stored before it was blocked.
	public := make([]github.Repo, 0, len(repos))
	for _, repo := range repos {
		if !repo.Disabled {
			public = append(public, repo)
		}
	}
	for _, repo := range public {
		if _, err := s.st.UpsertProject(ctx, orgID, repo.ID, repo.FullName, repo.Archived); err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			return 0, err
		}
	}
	// A listing as long as the client reads may be cut short, so it cannot show which repositories left.
	if len(repos) < github.MaxOrgRepos {
		if err := s.removeUnlisted(ctx, orgID, public, &result); err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			return 0, err
		}
	}
	return len(public), nil
}

// removeUnlisted deletes, with all their runs, the stored projects of the org that its public listing no longer holds and that GitHub confirms are not public: a repository made private, deleted or moved out of sight must stop syncing and leave the public API. A repository GitHub still shows as public is kept, and one it cannot be asked about now is checked again next discovery.
func (s *Service) removeUnlisted(ctx context.Context, orgID int64, repos []github.Repo, result *model.SyncResult) error {
	listed := make(map[string]bool, len(repos))
	for _, repo := range repos {
		listed[strings.ToLower(repo.FullName)] = true
	}
	stored, err := s.st.ListOrgProjects(ctx, orgID)
	if err != nil {
		return err
	}
	for _, project := range stored {
		if listed[strings.ToLower(project.FullName)] {
			continue
		}
		if _, _, ok := splitFullName(project.FullName); !ok || s.paused() {
			continue
		}
		info, err := s.lookupRepo(ctx, project)
		result.Requests++
		if err != nil && !isRepoUnavailable(err) {
			s.noteErr(nil, err)
			s.opt.Logf("check visibility of %s: %v", project.FullName, err)
			continue
		}
		if err == nil && s.visible(info) {
			same, err := s.followRename(ctx, &project, info)
			if err != nil {
				return err
			}
			if same {
				continue
			}
		}
		if err := s.removeProject(ctx, project); err != nil {
			return err
		}
	}
	return nil
}

// listingRequests is how many requests a paged GitHub listing of n items took: it reads 100-item pages until a shorter one, up to limit items.
func listingRequests(n, limit int) int {
	return min(n/runsPerPage+1, limit/runsPerPage)
}

// movedAside reports whether a stored name is one UpsertProject gave a project whose name another repository took: GitHub never answers it, so the project is found by its repository id instead.
func movedAside(fullName string) bool {
	return strings.Contains(fullName, "#")
}

// lookupRepo asks GitHub for a stored project's repository: by name, or by repository id for a project moved aside, so that one is renamed to its current name rather than deleted for the name GitHub cannot answer.
// visible reports whether a repository GitHub answered for may be stored and served: a public one always, a private or internal one only with Options.AllowPrivate.
func (s *Service) visible(info *github.RepoInfo) bool {
	return s.opt.AllowPrivate || info.Public()
}

func (s *Service) lookupRepo(ctx context.Context, project model.Project) (*github.RepoInfo, error) {
	if movedAside(project.FullName) && project.GitHubID != 0 {
		return s.gh.GetRepoByID(ctx, project.GitHubID)
	}
	owner, repo, _ := splitFullName(project.FullName)
	return s.gh.GetRepo(ctx, owner, repo)
}

// followRename reports whether GetRepo's answer for a stored project's name is still that project. GitHub answers the old name of a renamed or transferred repository with the repository under its new name, and Go's client follows that redirect, so a public answer alone does not show the project is still there. An answer with another repository id, or with the repository under another owner, is not the project. A repository renamed within the same owner that the project's id identifies is renamed in place; when another row already holds the new name, such as a duplicate made by a rename before ids were stored, that row is the project and this one is not.
func (s *Service) followRename(ctx context.Context, project *model.Project, info *github.RepoInfo) (bool, error) {
	if project.GitHubID != 0 && info.ID != 0 && info.ID != project.GitHubID {
		return false, nil
	}
	if project.GitHubID == 0 && info.ID != 0 {
		// A project stored before repository ids were recorded, or by name only, takes the id under its stored name first, so a later rename is followed instead of deleting it. GitHub answers a name with another name only through the redirect of a rename or transfer, so the answer is this repository. When another row already holds the new name, the rename below still hands it the id and this row is not the project.
		identified, err := s.st.UpsertProject(ctx, project.OrgID, info.ID, project.FullName, info.Archived)
		if err != nil {
			return false, err
		}
		if identified.ID == project.ID {
			project.GitHubID = identified.GitHubID
		}
	}
	if info.FullName == "" || strings.EqualFold(info.FullName, project.FullName) {
		return true, nil
	}
	newOwner, _, ok := splitFullName(info.FullName)
	oldOwner, _, _ := splitFullName(project.FullName)
	if !ok || !strings.EqualFold(newOwner, oldOwner) || project.GitHubID == 0 {
		return false, nil
	}
	renamed, err := s.st.UpsertProject(ctx, project.OrgID, info.ID, info.FullName, info.Archived)
	if err != nil {
		return false, err
	}
	if renamed.ID != project.ID {
		return false, nil
	}
	s.opt.Logf("renamed %s to %s", project.FullName, renamed.FullName)
	project.FullName = renamed.FullName
	return true, nil
}

// removeProject deletes a project that is no longer public under its sync lock, so a sync in progress cannot store runs into it; a project locked by another sync is left to that sync's own visibility check or the next discovery.
func (s *Service) removeProject(ctx context.Context, project model.Project) error {
	acquired, release, err := s.st.AcquireProjectLock(ctx, project.ID)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}
	defer release()
	if err := s.st.DeleteProject(ctx, project.ID); err != nil {
		return err
	}
	s.opt.Logf("removed %s: %v", project.FullName, errNotPublic)
	return nil
}

// ResolveProject looks up an owner/repo name on GitHub and stores the repository under GitHub's spelling, id and archived state, so a name typed in another letter case finds the existing project instead of creating a duplicate, and an archived repository stays archived. A malformed name is rejected before anything is stored.
func (s *Service) ResolveProject(ctx context.Context, fullName string) (model.Project, error) {
	owner, repo, ok := splitProjectName(fullName)
	if !ok {
		return model.Project{}, fmt.Errorf("invalid project %q; want owner/repo", fullName)
	}
	if s.paused() {
		return model.Project{}, fmt.Errorf("look up %s: %w", fullName, errRateLimitPause)
	}
	info, err := s.gh.GetRepo(ctx, owner, repo)
	if err != nil {
		s.noteErr(nil, err)
		return model.Project{}, fmt.Errorf("look up %s: %w", fullName, err)
	}
	if !s.visible(info) {
		// Everything stored is served to anyone, so a private repository is never stored unless the instance is behind an access gate.
		return model.Project{}, fmt.Errorf("%s: %w", fullName, errNotPublic)
	}
	canonical := info.FullName
	if canonical == "" {
		canonical = owner + "/" + repo
	}
	owner, _, ok = splitProjectName(canonical)
	if !ok {
		return model.Project{}, fmt.Errorf("github returned invalid repository name %q for %s", canonical, fullName)
	}
	orgID, err := s.st.UpsertOrg(ctx, owner)
	if err != nil {
		return model.Project{}, err
	}
	project, err := s.st.UpsertProject(ctx, orgID, info.ID, canonical, info.Archived)
	if err != nil {
		return model.Project{}, err
	}
	project.OrgLogin = owner
	return project, nil
}

// splitProjectName splits owner/repo, accepting only the characters GitHub allows in account and repository names.
// ValidProjectName reports whether fullName is a well-formed owner/repo name, so callers can reject a malformed name before doing any work.
func ValidProjectName(fullName string) bool {
	_, _, ok := splitProjectName(fullName)
	return ok
}

func splitProjectName(fullName string) (owner, repo string, ok bool) {
	owner, repo, ok = strings.Cut(fullName, "/")
	if !ok || !validNamePart(owner) || !validNamePart(repo) {
		return "", "", false
	}
	return owner, repo, true
}

func validNamePart(part string) bool {
	// "." and ".." are path segments, not names: GitHub would resolve /repos/../x to an unrelated endpoint.
	if part == "" || part == "." || part == ".." {
		return false
	}
	for _, r := range part {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// MaxProjectsPerTick is the most projects one RunOnce call syncs: the regular round robin plus the first-sync slots.
func (s *Service) MaxProjectsPerTick() int {
	return s.opt.ProjectsPerTick + s.opt.FirstSyncsPerTick
}

// RunOnce discovers the given orgs and syncs a bounded set of projects.
func (s *Service) RunOnce(ctx context.Context, orgs []string) []model.SyncResult {
	if s.paused() {
		s.opt.Logf("skip tick: %v", errRateLimitPause)
		return nil
	}
	for _, org := range orgs {
		if strings.TrimSpace(org) == "" {
			continue
		}
		if _, err := s.DiscoverOrg(ctx, org); err != nil {
			s.opt.Logf("discover %s: %v", org, err)
			s.noteErr(nil, err)
		}
	}
	if s.paused() {
		s.opt.Logf("skip project syncs: %v", errRateLimitPause)
		return nil
	}

	candidates, err := s.st.ListProjectsForTick(ctx, s.MaxProjectsPerTick(), s.opt.ProjectsPerTick)
	if err != nil {
		s.opt.Logf("list projects: %v", err)
		return nil
	}
	// Already-synced projects keep their ProjectsPerTick round robin; never-synced projects get the first-sync slots plus any round-robin slots left unused.
	var neverSynced, projects []model.Project
	for _, p := range candidates {
		if p.LastSyncedAt == nil {
			neverSynced = append(neverSynced, p)
		} else {
			projects = append(projects, p)
		}
	}
	firstSyncs := min(len(neverSynced), s.MaxProjectsPerTick()-len(projects))
	projects = append(neverSynced[:firstSyncs], projects...)

	results := make([]model.SyncResult, 0, len(projects))
	var mu sync.Mutex
	sem := make(chan struct{}, globalConcurrency)
	var wg sync.WaitGroup
	for _, project := range projects {
		project := project
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if s.paused() {
				// Another project hit the rate limit; this one keeps its place in the queue.
				mu.Lock()
				results = append(results, model.SyncResult{ProjectFullName: project.FullName, Status: "skipped", Error: errRateLimitPause.Error()})
				mu.Unlock()
				return
			}
			// A first sync fetches runs only, keeping the first-sync burst cheap; later round-robin syncs sample the jobs.
			result, err := s.syncProject(ctx, project, s.opt.MaxPages, project.LastSyncedAt != nil)
			if err != nil {
				s.opt.Logf("sync %s: %v", project.FullName, err)
			}
			mu.Lock()
			results = append(results, result)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(results, func(i, j int) bool {
		return results[i].ProjectFullName < results[j].ProjectFullName
	})
	return results
}

// SyncProject refreshes the project's workflows when stale, then syncs each
// selected workflow.
func (s *Service) SyncProject(ctx context.Context, project model.Project, maxPages int) (model.SyncResult, error) {
	return s.syncProject(ctx, project, maxPages, true)
}

func (s *Service) syncProject(ctx context.Context, project model.Project, maxPages int, sampleJobs bool) (result model.SyncResult, err error) {
	if maxPages <= 0 {
		maxPages = s.opt.MaxPages
	}
	result = model.SyncResult{ProjectFullName: project.FullName, Status: "done"}

	acquired, release, err := s.st.AcquireProjectLock(ctx, project.ID)
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return result, err
	}
	if !acquired {
		result.Status = "skipped"
		result.Error = "another sync holds the project lock"
		return result, nil
	}
	defer release()

	// One "project" row records the outcome of the whole pass, so a failed workflow is not hidden by the one synced after it.
	if syncID, startErr := s.st.StartSyncRun(ctx, &project.ID, "project", ""); startErr != nil {
		s.opt.Logf("start project telemetry %s: %v", project.FullName, startErr)
	} else {
		defer func() {
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.st.FinishSyncRun(finishCtx, syncID, result); err != nil {
				s.opt.Logf("finish project telemetry %d: %v", syncID, err)
			}
		}()
	}

	runCtx, cancel := context.WithTimeout(ctx, s.opt.ProjectTimeout)
	defer cancel()

	state := &projectSync{pages: maxPages, jobs: s.opt.JobsPerSync}
	jobsPerWorkflow := s.opt.JobsPerProject
	if !sampleJobs {
		state.jobs, jobsPerWorkflow = 0, 0
	}

	// A rate limit met by another sync since this one was queued holds back the repository and workflow reads too; the project keeps its place in the queue.
	if s.halted(runCtx, state) {
		err := runCtx.Err()
		if err == nil {
			err = errRateLimitPause
		}
		result.Status = "failed"
		result.Error = publicError(err)
		return result, err
	}
	if s.workflowsStale(project) {
		if err := s.refreshWorkflows(runCtx, &project); err != nil {
			if errors.Is(err, errNotPublic) || errors.Is(err, errMoved) {
				// The lock is held, so no sync can store runs into the project while it is deleted.
				if delErr := s.st.DeleteProject(ctx, project.ID); delErr != nil {
					result.Status = "failed"
					result.Error = publicError(delErr)
					return result, delErr
				}
				s.opt.Logf("removed %s: %v", project.FullName, err)
				result.Status = "removed"
				result.Error = err.Error()
				return result, nil
			}
			s.noteErr(state, err)
			result.Status = "failed"
			result.Error = publicError(err)
			s.touchProject(ctx, project.ID, state.rateLimited)
			return result, err
		}
	}

	workflows, err := s.st.ListSelectedWorkflows(runCtx, project.ID)
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		s.touchProject(ctx, project.ID, false)
		return result, err
	}
	if len(workflows) == 0 {
		result.Status = "no_workflows"
		s.touchProject(ctx, project.ID, false)
		return result, nil
	}
	// Least recently synced first, so a workflow that uses up the time or page budget cannot keep the ones after it from ever syncing.
	sort.SliceStable(workflows, func(i, j int) bool {
		a, b := workflows[i].LastSyncedAt, workflows[j].LastSyncedAt
		if a == nil || b == nil {
			return a == nil && b != nil
		}
		return a.Before(*b)
	})

	var syncErr, lastErr error
	for _, workflow := range workflows {
		if err := runCtx.Err(); err != nil {
			result.Status = "failed"
			// Earlier workflows' errors stay in the row; the timeout is added unless the workflow it cut short already reported it.
			if !errors.Is(lastErr, err) {
				if result.Error != "" {
					result.Error += "; "
				}
				result.Error += publicError(err)
			}
			if syncErr == nil {
				syncErr = err
			}
			break
		}
		if s.halted(runCtx, state) {
			if syncErr == nil {
				syncErr = errRateLimitPause
				result.Status = "failed"
				if result.Error != "" {
					result.Error += "; "
				}
				result.Error += errRateLimitPause.Error()
			}
			break
		}
		if state.pages <= 0 {
			if result.Status == "done" {
				result.Status = "budget_exceeded"
			}
			break
		}
		jobRunBudget := jobsPerWorkflow
		workflowResult, err := s.syncWorkflow(runCtx, project, workflow, state, &jobRunBudget)
		lastErr = err
		mergeResult(&result, workflowResult)
		if err != nil {
			s.noteErr(state, err)
			if syncErr == nil {
				syncErr = err
			} else {
				// Only the first error is returned and logged by the caller; the result keeps only a public summary of this one.
				s.opt.Logf("sync %s %s: %v", project.FullName, workflow.Name, err)
			}
		}
	}
	if project.LastSyncedAt != nil {
		s.probeRunning(runCtx, project, workflows, state, &result)
		s.readPriorAttempts(runCtx, project, state, &result)
	}
	s.touchProject(ctx, project.ID, state.rateLimited)
	return result, syncErr
}

// readPriorAttempts reads the result of attempts that finished before any sync saw them completed: every attempt before a run's first seen one, and every attempt between a stored one and a later one seen, including the stored one unless it was stored completed. A re-run within the gap between two syncs of a project is common, and without the earlier attempt's failure the game would show no boss and credit no fix.
func (s *Service) readPriorAttempts(ctx context.Context, project model.Project, state *projectSync, result *model.SyncResult) {
	owner, repo, ok := splitFullName(project.FullName)
	if !ok || s.halted(ctx, state) {
		return
	}
	wanted, err := s.st.PriorAttemptsWanted(ctx, project.ID, priorAttemptsPerSync)
	if err != nil {
		s.opt.Logf("prior attempts for %s: %v", project.FullName, err)
		return
	}
	deferred := map[int64]bool{}
	for _, want := range wanted {
		if s.halted(ctx, state) {
			return
		}
		if deferred[want.RunID] {
			continue
		}
		run, err := s.gh.GetRunAttempt(ctx, owner, repo, want.RunID, want.Attempt)
		result.Requests++
		conclusion := ""
		var completedAt *time.Time
		switch {
		case err == nil:
			// The attempt's own completion is its updated_at, as for a run.
			if metric := buildMetric(*run); metric.Status == "completed" && metric.Conclusion != "" {
				conclusion, completedAt = metric.Conclusion, metric.CompletedAt
			}
		case isNotFound(err):
			// The run was deleted or its retention ended; the attempt will never be readable.
		default:
			s.noteErr(state, err)
			s.opt.Logf("attempt %d of %s#%d: %v", want.Attempt, project.FullName, want.RunID, err)
			// Its attempts wait behind the other runs' instead of being retried first on every sync; the later attempts of the run are read after this one.
			deferred[want.RunID] = true
			if err := s.st.DeferPriorAttempts(ctx, project.ID, want.RunID); err != nil {
				s.opt.Logf("defer attempts of %s#%d: %v", project.FullName, want.RunID, err)
				return
			}
			continue
		}
		if err := s.st.SetPriorAttempt(ctx, project.ID, want.RunID, want.Attempt, conclusion, completedAt); err != nil {
			s.opt.Logf("store attempt %d of %s#%d: %v", want.Attempt, project.FullName, want.RunID, err)
			return
		}
	}
}

// probeRunning stores the repository's queued and running runs of selected workflows. A re-run keeps its id and creation time, so it can sit below the pages a sync reads; seen queued or running here, it is then refreshed until it completes. A re-run that starts and finishes between two syncs of the project is not seen.
func (s *Service) probeRunning(ctx context.Context, project model.Project, workflows []model.Workflow, state *projectSync, result *model.SyncResult) {
	owner, repo, ok := splitFullName(project.FullName)
	if !ok || s.halted(ctx, state) {
		return
	}
	paths := make(map[int64]string, len(workflows))
	for _, workflow := range workflows {
		paths[workflow.WorkflowID] = workflow.Path
	}
	for _, status := range []string{"in_progress", "queued"} {
		if s.halted(ctx, state) {
			return
		}
		page, err := s.gh.ListRepoRuns(ctx, owner, repo, github.ListRunsOptions{Page: 1, Status: status})
		result.Requests++
		if err != nil {
			s.noteErr(state, err)
			s.opt.Logf("%s runs for %s: %v", status, project.FullName, err)
			return
		}
		for _, run := range page.Runs {
			path, ok := paths[run.WorkflowID]
			if !ok {
				continue
			}
			metric := buildMetric(run)
			metric.WorkflowID = run.WorkflowID
			metric.WorkflowPath = path
			inserted, err := s.st.UpsertRun(ctx, project.ID, run.Raw, nil, metric)
			if err != nil {
				s.opt.Logf("store %s run %s#%d: %v", status, project.FullName, run.ID, err)
				return
			}
			countRun(result, inserted)
		}
	}
}

func countRun(result *model.SyncResult, inserted bool) {
	result.RunsSeen++
	if inserted {
		result.RunsInserted++
	} else {
		result.RunsUpdated++
	}
}

func (s *Service) workflowsStale(project model.Project) bool {
	// A project moved aside is renamed back or deleted by the repository read before any of its runs are asked for under a name GitHub does not know.
	if project.DefaultBranch == "" || project.WorkflowsSyncedAt == nil || movedAside(project.FullName) {
		return true
	}
	return s.opt.Now().Sub(*project.WorkflowsSyncedAt) > s.opt.WorkflowRefresh
}

func (s *Service) refreshWorkflows(ctx context.Context, project *model.Project) error {
	if _, _, ok := splitFullName(project.FullName); !ok {
		return errInvalidProjectName
	}
	syncID, err := s.st.StartSyncRun(ctx, &project.ID, "workflows", "")
	if err != nil {
		return err
	}
	result := model.SyncResult{Status: "done"}
	defer func() {
		// ctx carries the project deadline, which is often why the refresh failed; the row must still leave "running".
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.st.FinishSyncRun(finishCtx, syncID, result); err != nil {
			s.opt.Logf("finish workflows telemetry %d: %v", syncID, err)
		}
	}()

	repoInfo, err := s.lookupRepo(ctx, *project)
	result.Requests++
	if isRepoUnavailable(err) || err == nil && !s.visible(repoInfo) {
		result.Status = "failed"
		result.Error = errNotPublic.Error()
		return errNotPublic
	}
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return err
	}
	same, err := s.followRename(ctx, project, repoInfo)
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return err
	}
	if !same {
		result.Status = "failed"
		result.Error = errMoved.Error()
		return errMoved
	}
	owner, repo, _ := splitFullName(project.FullName)
	workflows, err := s.gh.ListWorkflows(ctx, owner, repo)
	if err != nil {
		// The pages read before the failure are not reported; at least the failed request was sent.
		result.Requests++
		result.Status = "failed"
		result.Error = publicError(err)
		return err
	}
	result.Requests += listingRequests(len(workflows), github.MaxWorkflows)
	result.RunsSeen = len(workflows)

	selections := SelectWorkflows(workflows)
	listed := make([]int64, 0, len(workflows))
	for i, workflow := range workflows {
		active := strings.EqualFold(workflow.State, "active")
		if err := s.st.UpsertWorkflow(ctx, project.ID, workflow.ID, workflow.Name,
			workflow.Path, active && selections[i]); err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			return err
		}
		listed = append(listed, workflow.ID)
	}
	// A workflow GitHub no longer lists has no runs to read: every request for it would answer 404. A listing as long as the client reads may be cut short, so it cannot show which workflows left.
	if len(workflows) < github.MaxWorkflows {
		if err := s.st.DeselectUnlistedWorkflows(ctx, project.ID, listed); err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			return err
		}
	}
	now := s.opt.Now()
	if err := s.st.SetProjectRepo(ctx, project.ID, repoInfo.DefaultBranch, now); err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return err
	}
	project.DefaultBranch = repoInfo.DefaultBranch
	project.WorkflowsSyncedAt = &now
	return nil
}

// SelectWorkflows marks a workflow as CI by its file path or by a word in
// its name. A project with no match selects none, and the page says so.
func SelectWorkflows(workflows []github.Workflow) []bool {
	selected := make([]bool, len(workflows))
	for i, workflow := range workflows {
		selected[i] = isCIWorkflow(workflow)
	}
	return selected
}

func isCIWorkflow(workflow github.Workflow) bool {
	base := strings.ToLower(path.Base(workflow.Path))
	switch base {
	case "ci.yml", "ci.yaml",
		"test.yml", "test.yaml",
		"tests.yml", "tests.yaml",
		"check.yml", "check.yaml",
		"build.yml", "build.yaml",
		"lint.yml", "lint.yaml":
		return true
	}
	for _, word := range strings.FieldsFunc(strings.ToLower(workflow.Name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		switch word {
		case "ci", "test", "tests", "check", "build", "lint", "verify":
			return true
		}
	}
	return false
}

// catchUpStepBack is how many pages above backfillPage a resumed catch-up starts: one whenever a page of budget is left for backfillPage itself. The re-read page is not charged to the budget, so it never takes the place of progress.
func catchUpStepBack(state *projectSync) int {
	if state.pages >= 1 {
		return 1
	}
	return 0
}

func (s *Service) syncWorkflow(ctx context.Context, project model.Project, workflow model.Workflow, state *projectSync, jobRunBudget *int) (model.SyncResult, error) {
	result := model.SyncResult{ProjectFullName: project.FullName, Workflow: workflow.Name, Status: "done"}
	owner, repo, ok := splitFullName(project.FullName)
	if !ok {
		result.Status = "failed"
		result.Error = errInvalidProjectName.Error()
		return result, errInvalidProjectName
	}

	syncID, err := s.st.StartSyncRun(ctx, &project.ID, "workflow", workflow.Name)
	if err != nil {
		result.Status = "failed"
		result.Error = publicError(err)
		return result, err
	}
	defer func() {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.st.FinishSyncRun(finishCtx, syncID, result); err != nil {
			s.opt.Logf("finish sync telemetry %d: %v", syncID, err)
		}
	}()

	// Runs are listed newest first. Everything at or below the watermark is stored. An unfinished catch-up (backfill) has stored the runs from backfillTop down to page backfillPage. New runs push older ones to later pages, but deleted runs pull them up to earlier ones, so the catch-up resumes one page above backfillPage: the page re-read overlaps the stored runs unless more than a page of runs above them were deleted. That step back is taken only when a page of budget is left for backfillPage itself, and the re-read page is not charged to the budget: a re-read page alone moves the catch-up no further, so a workflow left one page per sync would otherwise either re-read it forever or skip the runs it holds.
	watermark := workflow.WatermarkRunID
	backfillTop, backfillPage := workflow.BackfillTopRunID, workflow.BackfillPage
	storedTop := max(watermark, backfillTop)

	var syncErr error
	complete := false // the listing was read down to the watermark or its end
	inGap := false    // reading below backfillTop toward the watermark
	resumePage := 0   // the next page to read once the head of the listing is stored
	pageOneMax := int64(0)
	pageOneETag := ""
	// seenMin and seenMax span the pages read in one unbroken stretch from the first page read; a page after a jump is left out, since the skipped pages between lie inside its range.
	seenMin, seenMax := int64(0), int64(0)
	seenLast, seenBroken := 0, false
	stepBackPage := 0 // the page above backfillPage re-read for free when the catch-up resumes

	page := 1
	for {
		if page > maxRunPages {
			complete = true
			break
		}
		if state.pages <= 0 {
			result.Status = "budget_exceeded"
			break
		}
		if s.halted(ctx, state) {
			syncErr = ctx.Err()
			if syncErr == nil {
				syncErr = errRateLimitPause
			}
			result.Status = "failed"
			result.Error = publicError(syncErr)
			break
		}
		etag := ""
		if page == 1 {
			etag = workflow.RunsETag
		}
		pageData, err := s.gh.ListWorkflowRuns(ctx, owner, repo, workflow.WorkflowID,
			github.ListRunsOptions{Page: page, ETag: etag})
		result.Requests++
		if err != nil {
			if page != stepBackPage {
				state.pages--
			}
			s.noteErr(state, err)
			result.Status = "failed"
			result.Error = publicError(err)
			syncErr = err
			break
		}
		if pageData.NotModified {
			// Page 1 is unchanged since its runs were stored.
			if backfillPage == 0 {
				result.Status = "not_modified"
				complete = true
				break
			}
			inGap = true
			resumePage = backfillPage
			page = max(backfillPage-catchUpStepBack(state), 2)
			if page < backfillPage {
				stepBackPage = page
			}
			continue
		}
		if page != stepBackPage {
			state.pages--
		}
		if len(pageData.Runs) == 0 {
			if page == 1 {
				// An empty listing has nothing to store; its ETag is kept, so a workflow with no runs costs no page budget while it stays empty.
				pageOneETag = pageData.ETag
			}
			complete = true
			break
		}
		result.Pages++

		pageMin, pageMax, err := s.storePage(ctx, project, workflow, owner, repo, pageData.Runs, state, &result)
		if err != nil {
			result.Status = "failed"
			result.Error = publicError(err)
			syncErr = err
			break
		}
		if !seenBroken && (seenLast == 0 || page == seenLast+1) {
			if seenMin == 0 || pageMin < seenMin {
				seenMin = pageMin
			}
			seenMax = max(seenMax, pageMax)
			seenLast = page
		} else {
			seenBroken = true
		}
		if page == 1 {
			pageOneMax = pageMax
			pageOneETag = pageData.ETag
		}
		// Everything down to this page is stored; a later sync resumes below it.
		resumePage = page + 1

		if len(pageData.Runs) < runsPerPage {
			complete = true
			break
		}
		if !inGap {
			if storedTop > 0 && pageMin <= storedTop {
				if backfillPage == 0 {
					complete = true
					break
				}
				// The head reached the stored runs; continue the catch-up where it stopped, one page above it.
				inGap = true
				page = max(backfillPage-catchUpStepBack(state), page+1)
				if page < backfillPage {
					stepBackPage = page
				}
				resumePage = page
				continue
			}
		} else if pageMin <= watermark {
			complete = true
			break
		}
		page++
	}

	s.fetchJobs(ctx, project, workflow, jobRunBudget, state, &result)
	s.refreshUnfinished(ctx, project, workflow, seenMin, seenMax, state, &result)

	// Advance the watermark only over a gap-free stretch; otherwise record where the catch-up stopped.
	newWatermark, newTop, newPage := watermark, backfillTop, backfillPage
	switch {
	case complete:
		newWatermark = max(watermark, backfillTop, pageOneMax)
		newTop, newPage = 0, 0
	case inGap:
		newTop = max(backfillTop, pageOneMax)
		newPage = max(resumePage, backfillPage)
	case resumePage > 0:
		// Stopped in the head: re-reading from resumePage down to the watermark also covers any older gap.
		newTop, newPage = pageOneMax, resumePage
	}
	finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	stateErr := s.st.UpdateWorkflowSync(finishCtx, project.ID, workflow.WorkflowID, newWatermark, s.opt.Now())
	if stateErr == nil && (newTop != backfillTop || newPage != backfillPage) {
		stateErr = s.st.SetWorkflowBackfill(finishCtx, project.ID, workflow.WorkflowID, newTop, newPage)
	}
	if stateErr == nil && pageOneETag != "" {
		// Saved only once page 1's runs and the catch-up state are stored, so a later 304 cannot hide unsynced runs.
		if err := s.st.SaveWorkflowETag(finishCtx, project.ID, workflow.WorkflowID, pageOneETag); err != nil {
			s.opt.Logf("save etag for %s %s: %v", project.FullName, workflow.Name, err)
		}
	}
	if stateErr != nil {
		s.opt.Logf("update workflow %s %s: %v", project.FullName, workflow.Name, stateErr)
		if result.Status == "done" {
			result.Status = "failed"
			result.Error = publicError(stateErr)
		}
		if syncErr == nil {
			syncErr = stateErr
		}
	}
	return result, syncErr
}

// storePage stores one page of runs, listing the jobs of failed runs whose jobs are not stored yet, and returns the page's run id range.
func (s *Service) storePage(ctx context.Context, project model.Project, workflow model.Workflow, owner, repo string, runs []github.RunPayload, state *projectSync, result *model.SyncResult) (int64, int64, error) {
	pageMin, pageMax := runs[0].ID, runs[0].ID
	var failedIDs []int64
	for _, run := range runs {
		pageMin, pageMax = min(pageMin, run.ID), max(pageMax, run.ID)
		if run.Conclusion != nil && metrics.IsFailure(*run.Conclusion) {
			failedIDs = append(failedIDs, run.ID)
		}
	}
	fetched := map[int64]bool{}
	if len(failedIDs) > 0 && state.jobs > 0 {
		var err error
		if fetched, err = s.st.JobsFetched(ctx, project.ID, failedIDs); err != nil {
			return 0, 0, err
		}
	}

	for _, run := range runs {
		metric := buildMetric(run)
		metric.WorkflowID = workflow.WorkflowID
		metric.WorkflowPath = workflow.Path
		var jobs *github.JobsPage
		if metrics.IsFailure(metric.Conclusion) && !fetched[run.ID] && state.jobs > 0 && !s.halted(ctx, state) {
			state.jobs--
			var err error
			jobs, err = s.gh.ListJobs(ctx, owner, repo, run.ID)
			if err != nil {
				result.Requests++
				s.noteErr(state, err)
				// Jobs are auxiliary; keep the run metric.
				s.opt.Logf("jobs for %s %s#%d: %v", project.FullName, workflow.Name, run.ID, err)
				jobs = nil
			} else {
				result.Requests += max(jobs.Requests, 1)
			}
		}
		var rawJobs []byte
		var runJobs []model.Job
		failedJobs := 0
		if jobs != nil {
			rawJobs, _ = jobs.RawJSON()
			runJobs = modelJobs(workflow.WorkflowID, run.ID, jobs)
			for _, job := range runJobs {
				if metrics.IsFailure(job.Conclusion) {
					failedJobs++
				}
			}
			total := jobs.TotalCount
			if total == 0 {
				total = len(runJobs)
			}
			metric.JobsTotal, metric.JobsFailed = &total, &failedJobs
			applyJobTiming(&metric, runJobs)
		}
		inserted, err := s.st.UpsertRun(ctx, project.ID, run.Raw, rawJobs, metric)
		if err != nil {
			return 0, 0, err
		}
		countRun(result, inserted)
		if jobs != nil {
			if err := s.st.SaveJobs(ctx, project.ID, run.ID, *metric.JobsTotal, failedJobs, rawJobs, runJobs); err != nil {
				s.opt.Logf("save jobs for %s %s#%d: %v", project.FullName, workflow.Name, run.ID, err)
			}
		}
	}
	return pageMin, pageMax, nil
}

// refreshUnfinished re-reads stored runs that were queued or running and lie outside the run ids this sync listed, so a long-queued run or a re-run below the pages read still gets its final status.
func (s *Service) refreshUnfinished(ctx context.Context, project model.Project, workflow model.Workflow, seenMin, seenMax int64, state *projectSync, result *model.SyncResult) {
	owner, repo, ok := splitFullName(project.FullName)
	if !ok || s.halted(ctx, state) {
		return
	}
	runIDs, err := s.st.UnfinishedRuns(ctx, project.ID, workflow.WorkflowID, seenMin, seenMax, unfinishedRunsPerWorkflow)
	if err != nil {
		s.opt.Logf("unfinished runs for %s %s: %v", project.FullName, workflow.Name, err)
		return
	}
	for _, runID := range runIDs {
		if s.halted(ctx, state) {
			return
		}
		run, err := s.gh.GetRun(ctx, owner, repo, runID)
		result.Requests++
		if err != nil {
			s.noteErr(state, err)
			s.opt.Logf("refresh %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
			if github.IsRateLimited(err) || ctx.Err() != nil {
				continue
			}
			// A run that cannot be read must not keep its place at the front of the queue, or a few of them would use up the limit of every sync and hide the unfinished runs behind them. GitHub answers 404 for a run that was deleted or whose retention ended: it will never complete, so it is dropped. Any other failure moves the run to the back of the queue.
			if isNotFound(err) {
				err = s.st.DeleteRun(ctx, project.ID, runID)
			} else {
				err = s.st.TouchRun(ctx, project.ID, runID)
			}
			if err != nil {
				s.opt.Logf("set aside %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
				return
			}
			continue
		}
		metric := buildMetric(*run)
		metric.WorkflowID = workflow.WorkflowID
		metric.WorkflowPath = workflow.Path
		inserted, err := s.st.UpsertRun(ctx, project.ID, run.Raw, nil, metric)
		if err != nil {
			s.opt.Logf("store %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
			return
		}
		countRun(result, inserted)
	}
}

func (s *Service) fetchJobs(ctx context.Context, project model.Project, workflow model.Workflow, budget *int, state *projectSync, result *model.SyncResult) {
	owner, repo, ok := splitFullName(project.FullName)
	if !ok {
		return
	}
	remaining := *budget
	if remaining <= 0 || s.halted(ctx, state) {
		return
	}
	since := s.opt.Now().Add(-time.Duration(s.opt.JobTrendDays) * 24 * time.Hour)
	candidates, err := s.st.JobCandidates(ctx, project.ID, workflow.WorkflowID, since, remaining)
	if err != nil {
		s.opt.Logf("job candidates for %s %s: %v", project.FullName, workflow.Name, err)
		return
	}
	for _, runID := range candidates {
		if remaining <= 0 || s.halted(ctx, state) {
			break
		}
		jobs, err := s.gh.ListJobs(ctx, owner, repo, runID)
		if err != nil {
			result.Requests++
			s.noteErr(state, err)
			s.opt.Logf("jobs for %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
			// GitHub answers 404 for a run that was deleted or whose retention ended. Left stored, it would come back as a candidate every sync and take a slot, and still count in the metrics; it is dropped as refreshUnfinished drops one.
			if isNotFound(err) {
				if err := s.st.DeleteRun(ctx, project.ID, runID); err != nil {
					s.opt.Logf("drop %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
				}
			}
			continue
		}
		result.Requests += max(jobs.Requests, 1)
		remaining--
		*budget = remaining
		stored := modelJobs(workflow.WorkflowID, runID, jobs)
		failed := 0
		for _, job := range stored {
			if metrics.IsFailure(job.Conclusion) {
				failed++
			}
		}
		raw, _ := jobs.RawJSON()
		total := jobs.TotalCount
		if total == 0 {
			total = len(stored)
		}
		if err := s.st.SaveJobs(ctx, project.ID, runID, total, failed, raw, stored); err != nil {
			s.opt.Logf("save jobs for %s %s#%d: %v", project.FullName, workflow.Name, runID, err)
			continue
		}
	}
}

// buildMetric derives the metric row of a run from the runs listing. Its start is GitHub's run_started_at, which includes the wait for a runner; applyJobTiming narrows it once jobs are known.
func buildMetric(run github.RunPayload) model.Metric {
	conclusion := ""
	if run.Conclusion != nil {
		conclusion = *run.Conclusion
	}
	started := run.RunStartedAt
	if started == nil {
		created := run.CreatedAt
		started = &created
	}
	var completed *time.Time
	if run.Status == "completed" {
		updated := run.UpdatedAt
		completed = &updated
	}
	var duration int64
	if completed != nil && completed.After(*started) {
		duration = int64(completed.Sub(*started).Seconds())
	}

	metric := model.Metric{
		RunID:        run.ID,
		Workflow:     run.Name,
		DisplayTitle: run.DisplayTitle,
		HeadSHA:      run.HeadSHA,
		Event:        run.Event,
		Branch:       run.HeadBranch,
		Status:       run.Status,
		Conclusion:   conclusion,
		CreatedAt:    run.CreatedAt,
		StartedAt:    started,
		CompletedAt:  completed,
		DurationSec:  duration,
		HTMLURL:      run.HTMLURL,
		RunAttempt:   run.RunAttempt,
	}
	if len(run.PullRequests) > 0 {
		number := run.PullRequests[0].Number
		metric.PRNumber = &number
	}
	return metric
}

// applyJobTiming starts the run at its first job's start, which leaves out the time the run waited for a runner. GitHub's run_started_at is the start of the latest attempt, and a re-run of failed jobs keeps the earlier attempt's passing jobs, so only jobs that started at or after it count; otherwise the gap before the re-run would count as build time.
func applyJobTiming(metric *model.Metric, jobs []model.Job) {
	var first *time.Time
	for _, job := range jobs {
		if job.StartedAt == nil || (metric.StartedAt != nil && job.StartedAt.Before(*metric.StartedAt)) {
			continue
		}
		if first == nil || job.StartedAt.Before(*first) {
			first = job.StartedAt
		}
	}
	if first == nil {
		return
	}
	start := *first
	metric.StartedAt = &start
	if metric.CompletedAt != nil && metric.CompletedAt.After(start) {
		metric.DurationSec = int64(metric.CompletedAt.Sub(start).Seconds())
	}
}

func modelJobs(workflowID, runID int64, jobs *github.JobsPage) []model.Job {
	stored := make([]model.Job, 0, len(jobs.Jobs))
	for _, payload := range jobs.Jobs {
		conclusion := ""
		if payload.Conclusion != nil {
			conclusion = *payload.Conclusion
		}
		var duration int64
		if payload.StartedAt != nil && payload.CompletedAt != nil && payload.CompletedAt.After(*payload.StartedAt) {
			duration = int64(payload.CompletedAt.Sub(*payload.StartedAt).Seconds())
		}
		stored = append(stored, model.Job{
			JobID:       payload.ID,
			RunID:       runID,
			WorkflowID:  workflowID,
			Name:        payload.Name,
			Status:      payload.Status,
			Conclusion:  conclusion,
			StartedAt:   payload.StartedAt,
			CompletedAt: payload.CompletedAt,
			DurationSec: duration,
			RunnerName:  payload.RunnerName,
		})
	}
	return stored
}

// touchProject moves the project to the back of the round robin, unless GitHub rate-limited the sync: then the project keeps its place, so a throttled first sync is retried next tick instead of waiting a full round.
func (s *Service) touchProject(ctx context.Context, projectID int64, rateLimited bool) {
	if rateLimited {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.st.UpdateProjectSync(finishCtx, projectID, 0, s.opt.Now()); err != nil {
		s.opt.Logf("touch project %d: %v", projectID, err)
	}
}

func mergeResult(dst *model.SyncResult, src model.SyncResult) {
	dst.Pages += src.Pages
	dst.Requests += src.Requests
	dst.RunsSeen += src.RunsSeen
	dst.RunsInserted += src.RunsInserted
	dst.RunsUpdated += src.RunsUpdated
	if src.Error != "" {
		if dst.Error != "" {
			dst.Error += "; "
		}
		dst.Error += src.Workflow + ": " + src.Error
	}
	switch {
	case src.Status == "failed":
		dst.Status = "failed"
	case src.Status == "budget_exceeded" && dst.Status == "done":
		dst.Status = "budget_exceeded"
	}
}

func splitFullName(fullName string) (owner, repo string, ok bool) {
	owner, repo, ok = strings.Cut(fullName, "/")
	if owner == "" || repo == "" {
		return "", "", false
	}
	return owner, repo, true
}
