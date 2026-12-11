package metrics

import (
	"testing"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

func row(conclusion, status string, duration int64, created time.Time) model.MetricRow {
	return model.MetricRow{ProjectID: 1, Conclusion: conclusion, Status: status, DurationSec: duration, CreatedAt: created}
}

func TestSummarize(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	rows := []model.MetricRow{
		row("success", "completed", 10, now),
		row("failure", "completed", 20, now),
		row("cancelled", "completed", 5, now),
		row("success", "completed", 30, now),
		row("", "in_progress", 0, now),
	}
	stats := Summarize(rows)
	if stats.Total != 4 || stats.Success != 2 || stats.Failure != 1 || stats.Other != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.SuccessRate == nil || *stats.SuccessRate != 2.0/3.0 {
		t.Errorf("SuccessRate = %v, want 2/3", stats.SuccessRate)
	}
	if stats.P50Seconds == nil || *stats.P50Seconds != 20 {
		t.Errorf("P50 = %v, want 20", stats.P50Seconds)
	}
	if stats.P95Seconds == nil || *stats.P95Seconds != 30 {
		t.Errorf("P95 = %v, want 30", stats.P95Seconds)
	}
	if stats.AverageSeconds == nil || *stats.AverageSeconds != 20 {
		t.Errorf("average = %v, want 20", stats.AverageSeconds)
	}
	if stats.MaxSeconds == nil || *stats.MaxSeconds != 30 {
		t.Errorf("max = %v, want 30", stats.MaxSeconds)
	}
}

func TestSummarizeEmpty(t *testing.T) {
	stats := Summarize(nil)
	if stats.SuccessRate != nil || stats.P50Seconds != nil {
		t.Errorf("empty stats = %+v", stats)
	}
}

func TestPercentile(t *testing.T) {
	values := []int64{5, 1, 4, 2, 3}
	cases := map[float64]int64{0.5: 3, 0.95: 5, 0: 1, 1: 5}
	for p, want := range cases {
		if got := Percentile(values, p); got != want {
			t.Errorf("Percentile(%v) = %d, want %d", p, got, want)
		}
	}
}

func TestDailyBuckets(t *testing.T) {
	now := time.Date(2026, 12, 7, 23, 30, 0, 0, time.UTC)
	rows := []model.MetricRow{
		row("success", "completed", 1, time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)),
		row("failure", "completed", 1, time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC)),
		row("success", "completed", 1, time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)),
		row("success", "in_progress", 1, time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC)),
		row("success", "completed", 1, time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)),
	}
	buckets := DailyBuckets(rows, now, 3)
	if len(buckets) != 3 {
		t.Fatalf("len = %d, want 3", len(buckets))
	}
	if buckets[0].Date != "2026-12-05" || buckets[2].Date != "2026-12-07" {
		t.Errorf("dates = %q..%q", buckets[0].Date, buckets[2].Date)
	}
	if buckets[2].Total != 2 || buckets[2].Success != 1 || buckets[2].Failure != 1 {
		t.Errorf("last bucket = %+v", buckets[2])
	}
	if buckets[0].Total != 1 {
		t.Errorf("first bucket = %+v", buckets[0])
	}
	if buckets[1].Total != 0 || buckets[1].SuccessRate != nil {
		t.Errorf("empty bucket = %+v", buckets[1])
	}
}

func TestOverall(t *testing.T) {
	cases := []struct {
		success, failure int
		want             string
	}{
		{100, 0, "operational"},
		{99, 1, "operational"},
		{97, 3, "degraded"},
		{90, 10, "outage"},
		{0, 0, "unknown"},
	}
	for _, tc := range cases {
		stats := WindowStats{Success: tc.success, Failure: tc.failure}
		if got := Overall(stats); got != tc.want {
			t.Errorf("Overall(%d,%d) = %q, want %q", tc.success, tc.failure, got, tc.want)
		}
	}
}
