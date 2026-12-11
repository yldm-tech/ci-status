package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

// equalFlows builds count workflows of project 1 with the same runtime each.
func equalFlows(count int) []model.MetricRow {
	var rows []model.MetricRow
	for i := 1; i <= count; i++ {
		rows = append(rows, obsRun(1, int64(i), fmt.Sprintf("W%d", i), "success", obsTestNow.Add(-time.Duration(i)*time.Hour), 10*time.Minute))
	}
	return rows
}

func TestConcentrationFindingsIgnoreEvenSplits(t *testing.T) {
	for _, count := range []int{1, 2, 4, 5} {
		result := obsBuild(7, equalFlows(count), nil)
		if finding := findingWithTitle(result.Findings, "前三项工作流"); finding != nil {
			t.Errorf("%d equal workflows: unexpected top-three finding %+v", count, finding)
		}
		if finding := findingWithTitle(result.Findings, "占全组织"); finding != nil {
			t.Errorf("%d equal workflows: unexpected top-consumer finding %+v", count, finding)
		}
	}

	// One workflow far above its even share still fires both findings.
	rows := equalFlows(10)
	for i := 0; i < 20; i++ {
		rows = append(rows, obsRun(1, 1, "W1", "success", obsTestNow.Add(-time.Duration(i+20)*time.Hour), 10*time.Minute))
	}
	result := obsBuild(7, rows, nil)
	if findingWithTitle(result.Findings, "前三项工作流") == nil || findingWithTitle(result.Findings, "占全组织") == nil {
		t.Errorf("dominant workflow: findings = %+v", result.Findings)
	}
}

func TestStaleRunsOfUnsyncedProjectsAreNotRunning(t *testing.T) {
	started := obsTestNow.Add(-10 * time.Hour)
	projects := []model.Project{
		{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/archived", Enabled: true, Archived: true},
		{ID: 2, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/disabled", Enabled: false},
		{ID: 3, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/live", Enabled: true},
	}
	var rows []model.MetricRow
	for _, id := range []int64{1, 2} {
		rows = append(rows, model.MetricRow{ProjectID: id, RunID: id, WorkflowID: 1, Workflow: "CI", Status: "in_progress",
			CreatedAt: started, StartedAt: &started})
	}
	result := buildObservatory(obsTestNow, 7, "", projects, rows, nil, nil, rows, nil)
	if result.Readouts.PeakConcurrency != 0 || result.Readouts.AverageConcurrency != 0 {
		t.Errorf("readouts = %+v, want no running time from archived or disabled projects", result.Readouts)
	}
	for i, point := range result.Pulse.Points {
		if point != 0 {
			t.Fatalf("pulse point %d = %.1f, want 0", i, point)
		}
	}

	// A run in progress in a project that is still synced keeps counting.
	live := model.MetricRow{ProjectID: 3, RunID: 3, WorkflowID: 1, Workflow: "CI", Status: "in_progress", CreatedAt: started, StartedAt: &started}
	rows = append(rows, live)
	result = buildObservatory(obsTestNow, 7, "", projects, rows, nil, nil, rows, nil)
	if result.Readouts.PeakConcurrency != 1 {
		t.Errorf("peak = %d, want the live project's run", result.Readouts.PeakConcurrency)
	}
}

func TestRenamedWorkflowUsesItsLatestName(t *testing.T) {
	rows := []model.MetricRow{
		obsRun(1, 42, "Build", "success", obsTestNow.Add(-5*24*time.Hour), 10*time.Minute),
		obsRun(1, 42, "Build", "success", obsTestNow.Add(-4*24*time.Hour), 10*time.Minute),
		obsRun(1, 42, "CI", "success", obsTestNow.Add(-time.Hour), 10*time.Minute),
	}
	for _, order := range [][]model.MetricRow{rows, {rows[2], rows[0], rows[1]}} {
		result := obsBuild(7, order, nil)
		flows := result.Anatomy["flows"]
		if len(flows) != 1 || flows[0].Name != "CI" || flows[0].ID != "flow:nsgo-dev/nsgo/42" {
			t.Errorf("flows = %+v, want the workflow under its latest name and its workflow id", flows)
		}
		if lanes := result.Pulse.Lanes; len(lanes) != 1 || lanes[0].Name != "CI" {
			t.Errorf("lanes = %+v, want the latest name", lanes)
		}
	}
	// Before the first run under the new name the entry keeps the same ID, so clients keyed on it follow the rename.
	if flows := obsBuild(7, rows[:2], nil).Anatomy["flows"]; len(flows) != 1 || flows[0].ID != "flow:nsgo-dev/nsgo/42" {
		t.Errorf("flows before the rename = %+v, want the same ID", flows)
	}
}

func TestFindingsNameTheRepository(t *testing.T) {
	var rows []model.MetricRow
	for i := 0; i < 3; i++ {
		early := obsTestNow.Add(-5*24*time.Hour + time.Duration(i)*time.Hour)
		recent := obsTestNow.Add(-time.Duration(i+1) * time.Hour)
		rows = append(rows,
			obsRun(1, 1, "CI", "success", early, 10*time.Minute),
			obsRun(1, 1, "CI", "success", recent, 20*time.Minute),
			obsRun(2, 2, "CI", "success", early.Add(20*time.Minute), 10*time.Minute),
			obsRun(2, 2, "CI", "success", recent.Add(-30*time.Minute), 30*time.Minute))
	}
	result := obsBuild(7, rows, nil)
	titles := map[string]bool{}
	for _, finding := range result.Findings {
		if !strings.Contains(finding.Title, "单次时长上升") {
			continue
		}
		if !strings.Contains(finding.Title, "nsgo") && !strings.Contains(finding.Title, "tool") {
			t.Errorf("regression title %q names no repository", finding.Title)
		}
		titles[finding.Title] = true
	}
	if len(titles) != 2 {
		t.Errorf("regression titles = %v, want two distinct titles", titles)
	}

	rows = equalFlows(9)
	for i := 0; i < 20; i++ {
		rows = append(rows, obsRun(2, 99, "CI", "success", obsTestNow.Add(-time.Duration(i+20)*time.Hour), 10*time.Minute))
	}
	result = obsBuild(7, rows, nil)
	top := findingWithTitle(result.Findings, "占全组织")
	if top == nil || !strings.Contains(top.Title, "tool") {
		t.Errorf("top-consumer finding = %+v, want it to name the repository", top)
	}
}

func TestObservatoryCountsOnlyItsOrg(t *testing.T) {
	projects := []model.Project{
		{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", DefaultBranch: "main", Enabled: true},
		{ID: 3, OrgLogin: "other", FullName: "other/gamma", DefaultBranch: "main", Enabled: true},
	}
	at := obsTestNow.Add(-2 * time.Hour)
	ours := obsRun(1, 1, "CI", "success", at, 10*time.Minute)
	ours.RunID, ours.Branch = 1, "main"
	theirs := obsRun(3, 5, "Build", "failure", at, 30*time.Minute)
	theirs.RunID, theirs.Branch = 2, "main"
	rows := []model.MetricRow{ours, theirs}
	jobs := []model.JobPlatformRow{
		{ProjectID: 1, Name: "test (ubuntu)", DurationSec: 600},
		{ProjectID: 3, Name: "test (windows)", DurationSec: 1800},
	}
	recent := []model.RunRow{
		{RunID: 1, ProjectID: 1, WorkflowID: 1, Project: "nsgo-dev/nsgo", Workflow: "CI", Branch: "main", Status: "completed", Conclusion: "success", CreatedAt: at, DurationSec: 600},
		{RunID: 2, ProjectID: 3, WorkflowID: 5, Project: "other/gamma", Workflow: "Build", Branch: "main", Status: "completed", Conclusion: "failure", CreatedAt: at, DurationSec: 1800},
	}
	runningAt := obsTestNow.Add(-time.Minute)
	active := []model.RunRow{{RunID: 4, ProjectID: 3, WorkflowID: 5, Project: "other/gamma", Workflow: "Build", Branch: "main", Status: "in_progress", CreatedAt: runningAt, StartedAt: &runningAt}}

	for _, org := range []string{"nsgo-dev", "NSGO-dev", ""} {
		result := buildObservatory(obsTestNow, 7, org, projects, rows, jobs, recent, rows, active)
		if result.ReposTotal != 1 || result.ReposActive != 1 {
			t.Errorf("org %q: repos total %d, active %d, want only nsgo-dev's", org, result.ReposTotal, result.ReposActive)
		}
		if got := result.Readouts.RunsPerDay * 7; got < 0.99 || got > 1.01 {
			t.Errorf("org %q: runs in window = %.2f, want 1", org, got)
		}
		for _, entry := range result.Ledger {
			if strings.Contains(entry.ID, "gamma") || entry.Name == "Windows" {
				t.Errorf("org %q: ledger holds another org's entry %+v", org, entry)
			}
		}
		for _, repo := range result.Game.Repos {
			if repo.Name == "gamma" || strings.Contains(repo.Name, "other/") {
				t.Errorf("org %q: game city holds another org's repo %+v", org, repo)
			}
		}
		if result.Game.Boss != nil {
			t.Errorf("org %q: boss = %+v, want none from another org", org, result.Game.Boss)
		}
		if result.Game.Running != 0 {
			t.Errorf("org %q: running = %d, want another org's run left out", org, result.Game.Running)
		}
	}
}
