// Package metrics derives statistics from stored CI metrics.
package metrics

import (
	"math"
	"sort"
	"time"

	"github.com/yldm-tech/ci-status/internal/model"
)

// WindowStats is the aggregate of a set of runs.
type WindowStats struct {
	Total          int      `json:"total"`
	Success        int      `json:"success"`
	Failure        int      `json:"failure"`
	Other          int      `json:"other"`
	SuccessRate    *float64 `json:"success_rate"`
	AverageSeconds *int64   `json:"average_s"`
	P50Seconds     *int64   `json:"p50_s"`
	P95Seconds     *int64   `json:"p95_s"`
	MaxSeconds     *int64   `json:"max_s"`
	MaxWorkflow    string   `json:"max_workflow"`
}

// DayBucket is one UTC day of run counts.
type DayBucket struct {
	Date        string   `json:"date"`
	Total       int      `json:"total"`
	Success     int      `json:"success"`
	Failure     int      `json:"failure"`
	Other       int      `json:"other"`
	SuccessRate *float64 `json:"success_rate"`
}

// IsSuccess reports a successful conclusion.
func IsSuccess(conclusion string) bool {
	return conclusion == "success"
}

// IsFailure reports an actionable failed conclusion. Cancelled, skipped,
// neutral, and stale runs are counted as other.
func IsFailure(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "startup_failure", "action_required":
		return true
	}
	return false
}

// Summarize aggregates completed runs.
func Summarize(rows []model.MetricRow) WindowStats {
	var stats WindowStats
	var durations []int64
	var sum int64
	maxSeconds := int64(0)
	maxWorkflow := ""
	for _, row := range rows {
		if row.Status != "completed" {
			continue
		}
		stats.Total++
		switch {
		case IsSuccess(row.Conclusion):
			stats.Success++
		case IsFailure(row.Conclusion):
			stats.Failure++
		default:
			stats.Other++
		}
		if row.DurationSec > 0 && (IsSuccess(row.Conclusion) || IsFailure(row.Conclusion)) {
			durations = append(durations, row.DurationSec)
			sum += row.DurationSec
			if row.DurationSec > maxSeconds {
				maxSeconds = row.DurationSec
				maxWorkflow = row.Workflow
			}
		}
	}
	if denom := stats.Success + stats.Failure; denom > 0 {
		rate := float64(stats.Success) / float64(denom)
		stats.SuccessRate = &rate
	}
	if len(durations) > 0 {
		average := sum / int64(len(durations))
		p50 := Percentile(durations, 0.50)
		p95 := Percentile(durations, 0.95)
		stats.AverageSeconds = &average
		stats.P50Seconds = &p50
		stats.P95Seconds = &p95
		stats.MaxSeconds = &maxSeconds
		stats.MaxWorkflow = maxWorkflow
	}
	return stats
}

// Percentile returns the nearest-rank percentile of values.
func Percentile(values []int64, p float64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if p < 0 {
		p = 0
	}
	if p > 1 {
		p = 1
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// WindowStart returns the UTC midnight that starts the window ending today.
func WindowStart(now time.Time, days int) time.Time {
	utc := now.UTC()
	today := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	return today.AddDate(0, 0, -(days - 1))
}

// DailyBuckets returns UTC day buckets in ascending order for the window
// ending today.
func DailyBuckets(rows []model.MetricRow, now time.Time, days int) []DayBucket {
	if days <= 0 {
		return nil
	}
	start := WindowStart(now, days)

	buckets := make([]DayBucket, days)
	index := make(map[string]int, days)
	for i := range buckets {
		date := start.AddDate(0, 0, i).Format("2006-01-02")
		buckets[i].Date = date
		index[date] = i
	}
	for _, row := range rows {
		if row.Status != "completed" {
			continue
		}
		i, ok := index[row.CreatedAt.UTC().Format("2006-01-02")]
		if !ok {
			continue
		}
		bucket := &buckets[i]
		bucket.Total++
		switch {
		case IsSuccess(row.Conclusion):
			bucket.Success++
		case IsFailure(row.Conclusion):
			bucket.Failure++
		default:
			bucket.Other++
		}
	}
	for i := range buckets {
		bucket := &buckets[i]
		if denom := bucket.Success + bucket.Failure; denom > 0 {
			rate := float64(bucket.Success) / float64(denom)
			bucket.SuccessRate = &rate
		}
	}
	return buckets
}

// Overall maps a 24 hour window to the page banner state.
func Overall(stats WindowStats) string {
	if stats.Success+stats.Failure == 0 {
		return "unknown"
	}
	rate := float64(stats.Success) / float64(stats.Success+stats.Failure)
	switch {
	case rate >= 0.99:
		return "operational"
	case rate >= 0.95:
		return "degraded"
	default:
		return "outage"
	}
}
