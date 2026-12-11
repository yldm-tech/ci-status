package api

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

var obsTestNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func obsTestProjects() []model.Project {
	return []model.Project{
		{ID: 1, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo", Enabled: true},
		{ID: 2, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/tool", Enabled: true},
	}
}

// obsRun builds a completed run of the given duration that starts (and is created) at start.
func obsRun(project, workflow int64, name, conclusion string, start time.Time, duration time.Duration) model.MetricRow {
	end := start.Add(duration)
	return model.MetricRow{ProjectID: project, WorkflowID: workflow, Workflow: name, Conclusion: conclusion,
		Status: "completed", DurationSec: int64(duration.Seconds()), CreatedAt: start, StartedAt: &start, CompletedAt: &end}
}

func obsBuild(days int, rows []model.MetricRow, jobs []model.JobPlatformRow) observatory {
	return buildObservatory(obsTestNow, days, "", obsTestProjects(), rows, jobs, nil, rows, nil)
}

func findingWithTitle(findings []observatoryFinding, part string) *observatoryFinding {
	for i := range findings {
		if strings.Contains(findings[i].Title, part) {
			return &findings[i]
		}
	}
	return nil
}

func TestLaneSamplingSpansTheWholeDay(t *testing.T) {
	var rows []model.MetricRow
	const count = 119
	spacing := 24 * time.Hour / count
	for i := 0; i < count; i++ {
		start := obsTestNow.Add(-24*time.Hour + time.Duration(i)*spacing + time.Second)
		rows = append(rows, obsRun(1, 1, "CI", "success", start, time.Minute))
	}
	result := obsBuild(7, rows, nil)
	if len(result.Pulse.Lanes) != 1 {
		t.Fatalf("lanes = %d", len(result.Pulse.Lanes))
	}
	runs := result.Pulse.Lanes[0].Runs
	if len(runs) != 60 {
		t.Fatalf("lane runs = %d, want 60", len(runs))
	}
	if last := runs[len(runs)-1].Start; last < 0.95 {
		t.Errorf("last sampled run starts at %.3f of the day, want the newest run", last)
	}
	if first := runs[0].Start; first > 0.01 {
		t.Errorf("first sampled run starts at %.3f of the day, want the oldest run", first)
	}
}

// Rows arrive in creation order, so a re-run of a run created days ago sorts ahead of every run created today even though it started an hour ago; the lane must still be sampled in start order.
func TestLaneSamplingOrdersReRunsByStart(t *testing.T) {
	rerunStart := obsTestNow.Add(-time.Hour)
	rerun := obsRun(1, 1, "CI", "success", rerunStart, time.Minute)
	rerun.CreatedAt = obsTestNow.Add(-72 * time.Hour)
	rows := []model.MetricRow{rerun}
	const count = 121
	spacing := 24 * time.Hour / count
	for i := 0; i < count; i++ {
		start := obsTestNow.Add(-24*time.Hour + time.Duration(i)*spacing + time.Second)
		rows = append(rows, obsRun(1, 1, "CI", "success", start, time.Minute))
	}
	result := obsBuild(7, rows, nil)
	if len(result.Pulse.Lanes) != 1 {
		t.Fatalf("lanes = %d", len(result.Pulse.Lanes))
	}
	runs := result.Pulse.Lanes[0].Runs
	if first := runs[0].Start; first > 0.01 {
		t.Errorf("first sampled run starts at %.3f of the day, want the earliest-started run", first)
	}
	for i := 1; i < len(runs); i++ {
		if runs[i].Start < runs[i-1].Start {
			t.Fatalf("lane runs not in start order at %d: %.3f after %.3f", i, runs[i].Start, runs[i-1].Start)
		}
	}
}

func TestPeakConcurrencyIsTheRealPeak(t *testing.T) {
	var rows []model.MetricRow
	start := obsTestNow.Add(-time.Hour)
	for i := 0; i < 6; i++ {
		rows = append(rows, obsRun(1, 1, "CI", "success", start, 100*time.Second))
	}
	result := obsBuild(7, rows, nil)
	if result.Readouts.PeakConcurrency != 6 {
		t.Errorf("peak = %d, want 6", result.Readouts.PeakConcurrency)
	}
	if findingWithTitle(result.Findings, "峰值并发") == nil {
		t.Errorf("expected the peak-to-average finding, got %+v", result.Findings)
	}
}

func TestAverageConcurrencyIsNotRoundedAway(t *testing.T) {
	var rows []model.MetricRow
	for i := 0; i < 144; i++ {
		start := obsTestNow.Add(-24*time.Hour + time.Duration(i)*10*time.Minute + time.Second)
		rows = append(rows, obsRun(1, 1, "CI", "success", start, 20*time.Second))
	}
	result := obsBuild(7, rows, nil)
	want := 144 * 20.0 / 86400
	if got := result.Readouts.AverageConcurrency; math.Abs(got-want) > 0.001 {
		t.Errorf("average = %.4f, want %.4f", got, want)
	}
}

func TestFindingsAreDeterministic(t *testing.T) {
	var rows []model.MetricRow
	base := obsTestNow.Add(-6 * time.Hour)
	// Two workflows that never succeed; Alpha uses more time and must be the reported one.
	for i := 0; i < 3; i++ {
		rows = append(rows, obsRun(1, 1, "Alpha", "failure", base.Add(time.Duration(i)*time.Hour), 20*time.Minute))
		rows = append(rows, obsRun(1, 2, "Beta", "failure", base.Add(time.Duration(i)*time.Hour+30*time.Minute), 10*time.Minute))
	}
	// Two workflows with a high cancellation share; Gamma uses more time.
	for i := 0; i < 10; i++ {
		conclusion := "success"
		if i%2 == 0 {
			conclusion = "cancelled"
		}
		rows = append(rows, obsRun(2, 3, "Gamma", conclusion, base.Add(time.Duration(i)*time.Minute), 3*time.Minute))
		rows = append(rows, obsRun(2, 4, "Delta", conclusion, base.Add(time.Duration(i)*time.Minute+30*time.Second), 2*time.Minute))
	}
	for i := 0; i < 30; i++ {
		result := obsBuild(7, rows, nil)
		never := findingWithTitle(result.Findings, "从未成功")
		if never == nil || never.Target != "flow:nsgo-dev/nsgo/1" || !strings.HasPrefix(never.Title, "nsgo · Alpha ") {
			t.Fatalf("never-succeeded finding = %+v", never)
		}
		cancelled := findingWithTitle(result.Findings, "取消比例")
		if cancelled == nil || cancelled.Target != "flow:nsgo-dev/tool/3" || !strings.HasPrefix(cancelled.Title, "tool · Gamma ") {
			t.Fatalf("cancellation finding = %+v", cancelled)
		}
		peak := findingWithTitle(result.Findings, "峰值并发")
		if peak == nil || peak.Target != "repo:nsgo-dev/nsgo" {
			t.Fatalf("peak finding = %+v", peak)
		}
	}
}

func TestDuplicateWorkflowNamesStayDistinct(t *testing.T) {
	var rows []model.MetricRow
	for i := 0; i < 3; i++ {
		early := obsTestNow.Add(-5*24*time.Hour + time.Duration(i)*time.Hour)
		recent := obsTestNow.Add(-time.Duration(i+1) * time.Hour)
		rows = append(rows,
			obsRun(1, 1, "CI", "success", early, 10*time.Minute),
			obsRun(1, 1, "CI", "success", recent, 10*time.Minute),
			obsRun(1, 2, "CI", "success", early.Add(20*time.Minute), 10*time.Minute),
			obsRun(1, 2, "CI", "success", recent.Add(-30*time.Minute), 20*time.Minute))
	}
	result := obsBuild(7, rows, nil)
	seen := map[string]bool{}
	for _, entry := range result.Ledger {
		if seen[entry.ID] {
			t.Errorf("duplicate ledger ID %q", entry.ID)
		}
		seen[entry.ID] = true
	}
	var regressions []observatoryFinding
	for _, finding := range result.Findings {
		if strings.Contains(finding.Title, "单次时长上升") {
			regressions = append(regressions, finding)
		}
	}
	if len(regressions) != 1 {
		t.Fatalf("regressions = %+v, want one", regressions)
	}
	if regressions[0].Target != "flow:nsgo-dev/nsgo/2" {
		t.Errorf("regression target = %q, want workflow 2", regressions[0].Target)
	}
}

func TestPulseIncludesInProgressRuns(t *testing.T) {
	rows := []model.MetricRow{obsRun(1, 1, "CI", "success", obsTestNow.Add(-3*time.Hour), time.Hour)}
	started := obsTestNow.Add(-30 * time.Minute)
	for i := 0; i < 10; i++ {
		rows = append(rows, model.MetricRow{ProjectID: 1, WorkflowID: 1, Workflow: "CI", Status: "in_progress",
			CreatedAt: started, StartedAt: &started})
	}
	result := obsBuild(7, rows, nil)
	points := result.Pulse.Points
	for i := len(points) - 3; i < len(points); i++ {
		if points[i] != 10 {
			t.Errorf("point %d = %.1f, want 10", i, points[i])
		}
	}
	if result.Readouts.PeakConcurrency != 10 {
		t.Errorf("peak = %d, want 10", result.Readouts.PeakConcurrency)
	}
}

func TestPlatformSharesAreOfSampledJobTime(t *testing.T) {
	rows := []model.MetricRow{obsRun(1, 1, "CI", "success", obsTestNow.Add(-time.Hour), 10*time.Minute)}
	jobs := []model.JobPlatformRow{
		{ProjectID: 1, Name: "test", DurationSec: 600}, {ProjectID: 1, Name: "lint", DurationSec: 600}, {ProjectID: 1, Name: "build", DurationSec: 600},
	}
	result := obsBuild(7, rows, jobs)
	for _, entry := range result.Ledger {
		if entry.Kind != "plat" {
			continue
		}
		if math.Abs(entry.ShareHours-100) > 0.001 {
			t.Errorf("%s share = %.1f, want 100", entry.Name, entry.ShareHours)
		}
		if !strings.Contains(entry.Sub, "抽样") {
			t.Errorf("%s sub = %q, want it labeled as sampled", entry.Name, entry.Sub)
		}
	}
}

func TestTopThreeFindingNeedsMoreThanThreeWorkflows(t *testing.T) {
	var rows []model.MetricRow
	for workflow, name := range map[int64]string{1: "A", 2: "B", 3: "C"} {
		rows = append(rows, obsRun(1, workflow, name, "success", obsTestNow.Add(-time.Duration(workflow)*time.Hour), 10*time.Minute))
	}
	result := obsBuild(7, rows, nil)
	if finding := findingWithTitle(result.Findings, "前三项工作流"); finding != nil {
		t.Errorf("unexpected concentration finding %+v", finding)
	}
}

func TestPeakFindingSkipsNearIdleOrgs(t *testing.T) {
	rows := []model.MetricRow{obsRun(1, 1, "CI", "success", obsTestNow.Add(-time.Hour), 5*time.Minute)}
	result := obsBuild(7, rows, nil)
	if finding := findingWithTitle(result.Findings, "峰值并发"); finding != nil {
		t.Errorf("unexpected peak finding %+v", finding)
	}
}

func TestObservatoryUsesConfiguredOrg(t *testing.T) {
	projects := []model.Project{
		{ID: 1, OrgLogin: "acme", FullName: "acme/tool"},
		{ID: 2, OrgLogin: "nsgo-dev", FullName: "nsgo-dev/nsgo"},
	}
	result := buildObservatory(obsTestNow, 7, "nsgo-dev", projects, nil, nil, nil, nil, nil)
	if result.Org != "nsgo-dev" || result.Game.Org != "nsgo-dev" || result.Game.Initials != "NS" {
		t.Errorf("org = %q, game org = %q, initials = %q", result.Org, result.Game.Org, result.Game.Initials)
	}
	fallback := buildObservatory(obsTestNow, 7, "", projects, nil, nil, nil, nil, nil)
	if fallback.Org != "acme" {
		t.Errorf("fallback org = %q, want the first project's org", fallback.Org)
	}
}
