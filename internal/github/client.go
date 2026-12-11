// Package github is a small GitHub REST client for the endpoints used by
// ingestion.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://api.github.com"
	perPage        = 100
	maxOrgPages    = 10
	maxJobsPages   = 3
	maxBodyBytes   = 16 << 20
)

// MaxOrgRepos is the most repositories ListOrgRepos returns; a listing this long may be cut short.
const MaxOrgRepos = maxOrgPages * perPage

// MaxWorkflows is the most workflows ListWorkflows returns; a listing this long may be cut short.
const MaxWorkflows = maxOrgPages * perPage

// HTTPClient calls the GitHub REST API.
type HTTPClient struct {
	baseURL    string
	token      string
	http       *http.Client
	backoff    time.Duration
	maxRetries int
}

// New returns a client. An empty token still works, with the anonymous rate
// limit.
func New(token string) *HTTPClient {
	return &HTTPClient{
		baseURL:    defaultBaseURL,
		token:      token,
		http:       &http.Client{Timeout: 30 * time.Second},
		backoff:    500 * time.Millisecond,
		maxRetries: 2,
	}
}

type responseMeta struct {
	NotModified bool
	ETag        string
	Remaining   *int
}

// APIError reports a non-success response without any credential material.
type APIError struct {
	Status  int
	Message string
	// RateLimited is set for 429, for 403 with no requests remaining, and for GitHub's secondary rate limits.
	RateLimited bool
	// RetryAfter is how long GitHub asks clients to wait before the next request; set when RateLimited.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github api: status %d: %s", e.Status, e.Message)
}

// IsRateLimited reports whether err is a GitHub rate-limit response.
func IsRateLimited(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.RateLimited
}

// ListOrgRepos returns the public repositories of an org, or with includePrivate every repository the token can see, up to ten pages.
func (c *HTTPClient) ListOrgRepos(ctx context.Context, org string, includePrivate bool) ([]Repo, error) {
	path := "/orgs/" + url.PathEscape(org) + "/repos"
	listType := "public"
	if includePrivate {
		listType = "all"
	}
	var repos []Repo
	for page := 1; page <= maxOrgPages; page++ {
		q := url.Values{
			"per_page": {strconv.Itoa(perPage)},
			"page":     {strconv.Itoa(page)},
			"type":     {listType},
		}
		var batch []Repo
		if _, err := c.doJSON(ctx, path, q, "", &batch); err != nil {
			return nil, err
		}
		repos = append(repos, batch...)
		if len(batch) < perPage {
			break
		}
	}
	return repos, nil
}

// GetRepo returns the repository fields ingestion needs.
func (c *HTTPClient) GetRepo(ctx context.Context, owner, repo string) (*RepoInfo, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	var info RepoInfo
	if _, err := c.doJSON(ctx, path, nil, "", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// GetRepoByID returns the repository with GitHub's repository id, under whatever name it has now.
func (c *HTTPClient) GetRepoByID(ctx context.Context, id int64) (*RepoInfo, error) {
	var info RepoInfo
	if _, err := c.doJSON(ctx, "/repositories/"+strconv.FormatInt(id, 10), nil, "", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ListWorkflows returns the workflows of a repository, up to ten pages.
func (c *HTTPClient) ListWorkflows(ctx context.Context, owner, repo string) ([]Workflow, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions/workflows"
	var workflows []Workflow
	for page := 1; page <= maxOrgPages; page++ {
		q := url.Values{
			"per_page": {strconv.Itoa(perPage)},
			"page":     {strconv.Itoa(page)},
		}
		var batch struct {
			Workflows []Workflow `json:"workflows"`
		}
		if _, err := c.doJSON(ctx, path, q, "", &batch); err != nil {
			return nil, err
		}
		workflows = append(workflows, batch.Workflows...)
		if len(batch.Workflows) < perPage {
			break
		}
	}
	return workflows, nil
}

// ListWorkflowRuns returns one page of runs for one workflow, newest first.
func (c *HTTPClient) ListWorkflowRuns(ctx context.Context, owner, repo string, workflowID int64, opts ListRunsOptions) (*RunsPage, error) {
	path := fmt.Sprintf("/repos/%s/%s/actions/workflows/%d/runs",
		url.PathEscape(owner), url.PathEscape(repo), workflowID)
	return c.listRuns(ctx, path, opts)
}

// ListRepoRuns returns one page of runs across all workflows of a repository, newest first.
func (c *HTTPClient) ListRepoRuns(ctx context.Context, owner, repo string, opts ListRunsOptions) (*RunsPage, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions/runs"
	return c.listRuns(ctx, path, opts)
}

// GetRun returns one workflow run.
func (c *HTTPClient) GetRun(ctx context.Context, owner, repo string, runID int64) (*RunPayload, error) {
	return c.getRun(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%d", url.PathEscape(owner), url.PathEscape(repo), runID))
}

// GetRunAttempt returns one attempt of a workflow run, as it was when that attempt ended.
func (c *HTTPClient) GetRunAttempt(ctx context.Context, owner, repo string, runID int64, attempt int) (*RunPayload, error) {
	return c.getRun(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/attempts/%d", url.PathEscape(owner), url.PathEscape(repo), runID, attempt))
}

func (c *HTTPClient) getRun(ctx context.Context, path string) (*RunPayload, error) {
	var raw json.RawMessage
	if _, err := c.doJSON(ctx, path, nil, "", &raw); err != nil {
		return nil, err
	}
	var run RunPayload
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, fmt.Errorf("decode workflow run: %w", err)
	}
	run.Raw = raw
	return &run, nil
}

func (c *HTTPClient) listRuns(ctx context.Context, path string, opts ListRunsOptions) (*RunsPage, error) {
	q := url.Values{
		"per_page": {strconv.Itoa(perPage)},
		"page":     {strconv.Itoa(opts.Page)},
	}
	if opts.Status != "" {
		q.Set("status", opts.Status)
	}
	var payload struct {
		TotalCount   int               `json:"total_count"`
		WorkflowRuns []json.RawMessage `json:"workflow_runs"`
	}
	meta, err := c.doJSON(ctx, path, q, opts.ETag, &payload)
	if err != nil {
		return nil, err
	}
	page := &RunsPage{
		TotalCount:  payload.TotalCount,
		ETag:        meta.ETag,
		NotModified: meta.NotModified,
		Remaining:   meta.Remaining,
	}
	if meta.NotModified {
		return page, nil
	}
	for _, raw := range payload.WorkflowRuns {
		var run RunPayload
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, fmt.Errorf("decode workflow run: %w", err)
		}
		run.Raw = raw
		page.Runs = append(page.Runs, run)
	}
	return page, nil
}

// ListJobs returns the jobs of one run, up to three pages.
func (c *HTTPClient) ListJobs(ctx context.Context, owner, repo string, runID int64) (*JobsPage, error) {
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs",
		url.PathEscape(owner), url.PathEscape(repo), runID)
	jobs := &JobsPage{}
	for page := 1; page <= maxJobsPages; page++ {
		q := url.Values{
			"per_page": {strconv.Itoa(perPage)},
			"page":     {strconv.Itoa(page)},
		}
		var batch struct {
			TotalCount int               `json:"total_count"`
			Jobs       []json.RawMessage `json:"jobs"`
		}
		if _, err := c.doJSON(ctx, path, q, "", &batch); err != nil {
			return nil, err
		}
		jobs.Requests++
		if page == 1 {
			jobs.TotalCount = batch.TotalCount
		}
		for _, raw := range batch.Jobs {
			var job JobPayload
			if err := json.Unmarshal(raw, &job); err != nil {
				return nil, fmt.Errorf("decode job: %w", err)
			}
			jobs.Jobs = append(jobs.Jobs, job)
			jobs.Raw = append(jobs.Raw, raw)
		}
		if len(batch.Jobs) < perPage {
			break
		}
	}
	return jobs, nil
}

func (c *HTTPClient) doJSON(ctx context.Context, path string, q url.Values, etag string, out any) (responseMeta, error) {
	endpoint := c.baseURL + path
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return responseMeta{}, ctx.Err()
			case <-time.After(c.backoff * time.Duration(attempt)):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return responseMeta{}, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ci-status")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return responseMeta{}, ctx.Err()
			}
			lastErr = err
			continue
		}

		meta := responseMeta{ETag: resp.Header.Get("ETag")}
		if v := resp.Header.Get("X-RateLimit-Remaining"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				meta.Remaining = &n
			}
		}
		if resp.StatusCode == http.StatusNotModified {
			resp.Body.Close()
			meta.NotModified = true
			return meta, nil
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusOK {
			if out != nil {
				if err := json.Unmarshal(body, out); err != nil {
					return meta, fmt.Errorf("decode %s: %w", path, err)
				}
			}
			return meta, nil
		}

		apiErr := parseAPIError(resp.StatusCode, body)
		if isRateLimit(resp, meta.Remaining, apiErr.Message) {
			// GitHub asks clients to stop until the limit resets; an immediate retry only extends a secondary limit.
			apiErr.RateLimited = true
			apiErr.RetryAfter = retryAfter(resp.Header, meta.Remaining, time.Now())
			return meta, apiErr
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			lastErr = apiErr
			continue
		}
		return meta, apiErr
	}
	if lastErr == nil {
		lastErr = errors.New("github request failed")
	}
	return responseMeta{}, lastErr
}

// isRateLimit reports a primary limit (429, or 403 with no requests remaining) or a secondary limit (403 with Retry-After or GitHub's secondary rate limit message, sent while requests remain).
func isRateLimit(resp *http.Response, remaining *int, message string) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return (remaining != nil && *remaining == 0) ||
			resp.Header.Get("Retry-After") != "" ||
			strings.Contains(strings.ToLower(message), "secondary rate limit")
	}
	return false
}

// retryAfter reads Retry-After, then X-RateLimit-Reset when no requests remain, and otherwise waits the one minute GitHub recommends for secondary limits.
func retryAfter(header http.Header, remaining *int, now time.Time) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After"))); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if remaining != nil && *remaining == 0 {
		if reset, err := strconv.ParseInt(strings.TrimSpace(header.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			if wait := time.Unix(reset, 0).Sub(now); wait > 0 {
				return wait
			}
			return 0
		}
	}
	return time.Minute
}

func parseAPIError(status int, body []byte) *APIError {
	var payload struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &payload)
	msg := strings.TrimSpace(payload.Message)
	if msg == "" {
		msg = http.StatusText(status)
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return &APIError{Status: status, Message: msg}
}
