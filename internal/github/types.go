package github

import (
	"context"
	"encoding/json"
	"time"
)

// Repo is a public repository returned by the org listing.
type Repo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
	// Disabled marks a repository GitHub has blocked, for a DMCA takedown or a terms-of-service violation. The org listing still holds it, while every request for it answers 451 or 403.
	Disabled bool       `json:"disabled"`
	PushedAt *time.Time `json:"pushed_at"`
}

// RepoInfo is the repository fields ingestion needs.
type RepoInfo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Archived      bool   `json:"archived"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	// Visibility is public, private or internal; GitHub Enterprise's internal repositories are not public either.
	Visibility string `json:"visibility"`
}

// Public reports whether anyone can see the repository, so its runs may be published.
func (r *RepoInfo) Public() bool {
	return !r.Private && (r.Visibility == "" || r.Visibility == "public")
}

// Workflow is one GitHub Actions workflow of a repository.
type Workflow struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	State string `json:"state"`
}

// RunPayload is one workflow run from the runs listing.
type RunPayload struct {
	ID           int64           `json:"id"`
	WorkflowID   int64           `json:"workflow_id"`
	Name         string          `json:"name"`
	Path         string          `json:"path"`
	DisplayTitle string          `json:"display_title"`
	HeadSHA      string          `json:"head_sha"`
	Event        string          `json:"event"`
	HeadBranch   string          `json:"head_branch"`
	Status       string          `json:"status"`
	Conclusion   *string         `json:"conclusion"`
	CreatedAt    time.Time       `json:"created_at"`
	RunStartedAt *time.Time      `json:"run_started_at"`
	RunAttempt   int             `json:"run_attempt"`
	UpdatedAt    time.Time       `json:"updated_at"`
	HTMLURL      string          `json:"html_url"`
	PullRequests []PullRequest   `json:"pull_requests"`
	Raw          json.RawMessage `json:"-"`
}

// PullRequest links a run to a pull request.
type PullRequest struct {
	Number int `json:"number"`
}

// JobPayload is one job from the run jobs listing.
type JobPayload struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  *string    `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	RunnerName  string     `json:"runner_name"`
}

// ListRunsOptions controls one page request.
type ListRunsOptions struct {
	Page int
	ETag string
	// Status filters the listing by run status, such as in_progress.
	Status string
}

// RunsPage is one page of the runs listing.
type RunsPage struct {
	TotalCount  int
	Runs        []RunPayload
	ETag        string
	NotModified bool
	Remaining   *int
}

// JobsPage holds the jobs of one run.
type JobsPage struct {
	TotalCount int
	Jobs       []JobPayload
	Raw        []json.RawMessage
	// Requests is the number of page requests the listing took.
	Requests int
}

// RawJSON returns the raw jobs array for storage.
func (p *JobsPage) RawJSON() ([]byte, error) {
	if len(p.Raw) == 0 {
		return nil, nil
	}
	return json.Marshal(p.Raw)
}

// Client is the subset of the GitHub API used by ingestion.
type Client interface {
	// ListOrgRepos lists the org's public repositories, or with includePrivate every repository the token can see, private and internal ones included.
	ListOrgRepos(ctx context.Context, org string, includePrivate bool) ([]Repo, error)
	GetRepo(ctx context.Context, owner, repo string) (*RepoInfo, error)
	GetRepoByID(ctx context.Context, id int64) (*RepoInfo, error)
	ListWorkflows(ctx context.Context, owner, repo string) ([]Workflow, error)
	ListWorkflowRuns(ctx context.Context, owner, repo string, workflowID int64, opts ListRunsOptions) (*RunsPage, error)
	ListJobs(ctx context.Context, owner, repo string, runID int64) (*JobsPage, error)
	ListRepoRuns(ctx context.Context, owner, repo string, opts ListRunsOptions) (*RunsPage, error)
	GetRun(ctx context.Context, owner, repo string, runID int64) (*RunPayload, error)
	GetRunAttempt(ctx context.Context, owner, repo string, runID int64, attempt int) (*RunPayload, error)
}
