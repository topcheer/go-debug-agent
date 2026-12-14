package debugagent

import (
	"strings"
	"testing"
	"time"
)

// ─── get_job_history ─────────────────────────────────────────────────────────

func TestM8GetJobHistory_NothingRegisteredReturnsEveryCommonKey(t *testing.T) {
	withOnlyJobs(t)
	res := runToolObject(t, "get_job_history", nil)
	assertKeysPresent(t, "get_job_history", res, "job_count", "jobs", "available", "message")
	if res["job_count"] != 0 {
		t.Errorf("job_count = %v, want 0", res["job_count"])
	}
}

func TestM8GetJobHistory_AllJobsOptionalNameAndLimit(t *testing.T) {
	withOnlyJobs(t)
	job := RegisterScheduledJob("cleanup", "*/5 * * * *")
	old := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	newer := old.Add(5 * time.Minute)
	schedulerMu.Lock()
	job.History = []JobRun{
		{Time: old.Format(time.RFC3339), Duration: "1.5s", Success: true},
		{Time: newer.Format(time.RFC3339), Duration: "2s", Success: false, Error: "boom"},
	}
	last := newer
	job.LastRun = &last
	job.LastError = "boom"
	schedulerMu.Unlock()

	res := runToolObject(t, "get_job_history", nil)
	if res["job_count"] != 1 {
		t.Errorf("job_count = %v, want 1", res["job_count"])
	}
	jobs, _ := res["jobs"].([]map[string]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs = %v", res["jobs"])
	}
	j := jobs[0]
	for _, k := range []string{"job_name", "total_runs", "successful", "failed", "avg_duration_ms", "last_run", "last_status", "last_error", "history"} {
		if _, ok := j[k]; !ok {
			t.Errorf("jobs[0].%s missing: %v", k, j)
		}
	}
	if j["total_runs"] != 2 || j["successful"] != 1 || j["failed"] != 1 {
		t.Errorf("counts = %v", j)
	}
	if j["avg_duration_ms"] != float64(1750) {
		t.Errorf("avg_duration_ms = %v, want 1750", j["avg_duration_ms"])
	}
	if j["last_status"] != "failed" || j["last_error"] != "boom" {
		t.Errorf("last_status/last_error = %v/%v", j["last_status"], j["last_error"])
	}
	hist, _ := j["history"].([]map[string]any)
	if len(hist) != 2 || hist[0]["started_at"] != newer.Format(time.RFC3339) {
		t.Errorf("history = %v, want newest first", j["history"])
	}
	for _, k := range []string{"started_at", "duration_ms", "status", "error"} {
		if _, ok := hist[0][k]; !ok {
			t.Errorf("history[0].%s missing: %v", k, hist[0])
		}
	}
	if hist[0]["duration_ms"] != float64(2000) || hist[0]["status"] != "failed" {
		t.Errorf("history[0] = %v", hist[0])
	}

	limited := runToolObject(t, "get_job_history", map[string]any{"job_name": "cleanup", "limit": float64(1)})
	if jobs, _ := limited["jobs"].([]map[string]any); len(jobs) != 1 {
		t.Fatalf("jobs = %v", limited["jobs"])
	} else if h, _ := jobs[0]["history"].([]map[string]any); len(h) != 1 || h[0]["started_at"] != newer.Format(time.RFC3339) {
		t.Errorf("limit 1: history = %v, want the newest entry only", jobs[0]["history"])
	}
	if limited["name"] != "cleanup" || limited["schedule"] != "*/5 * * * *" {
		t.Errorf("single job keeps name/schedule: %v", limited)
	}

	unknown := runToolObject(t, "get_job_history", map[string]any{"job_name": "nope"})
	assertKeysPresent(t, "get_job_history", unknown, "job_count", "jobs", "available", "message", "error")
	if msg, _ := unknown["message"].(string); !strings.Contains(msg, "nope") {
		t.Errorf("unknown job: message = %v", unknown["message"])
	}
	assertDefinitionParams(t, "get_job_history", "job_name", "limit")
}
