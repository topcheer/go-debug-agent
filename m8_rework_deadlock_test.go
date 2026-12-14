package debugagent

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// ─── detect_deadlock ─────────────────────────────────────────────────────────

func TestM8Rework_DetectDeadlockHeuristicKeys(t *testing.T) {
	initInspectors()

	// One goroutine blocked on a mutex another goroutine holds.
	var mu sync.Mutex
	mu.Lock()
	blocked := make(chan struct{})
	go func() {
		close(blocked)
		mu.Lock()
		mu.Unlock()
	}()
	<-blocked
	time.Sleep(50 * time.Millisecond) // let the goroutine park on the mutex
	defer mu.Unlock()

	res := runToolObject(t, "detect_deadlock", nil)
	assertKeysPresent(t, "detect_deadlock", res,
		"deadlock_detected", "detection", "blocked_thread_count", "deadlocked_threads", "waiting_threads",
		"cycle_count", "risk_level", "recommendation",
		"total_goroutines", "blocked_on_mutex", "blocked_on_channel", "blocked_on_waitgroup", "semacquire_count", "findings", "flagged_goroutines")
	if res["detection"] != "heuristic" {
		t.Errorf("detection = %v, want heuristic (goroutine stacks are read as text)", res["detection"])
	}
	if res["deadlock_detected"] != false {
		t.Errorf("deadlock_detected = %v, want false (no cycle can be proven from stacks)", res["deadlock_detected"])
	}
	if res["blocked_thread_count"] != nil {
		t.Errorf("blocked_thread_count = %v, want null (Go counts goroutines, not threads)", res["blocked_thread_count"])
	}
	if dl, ok := res["deadlocked_threads"].([]map[string]any); !ok {
		t.Errorf("deadlocked_threads = %v, want a list (empty without a proven cycle)", res["deadlocked_threads"])
	} else if len(dl) != 0 {
		t.Errorf("deadlocked_threads = %v, want empty", dl)
	}
	if res["cycle_count"] != 0 {
		t.Errorf("cycle_count = %v, want 0", res["cycle_count"])
	}
	if res["risk_level"] != "elevated" {
		t.Errorf("risk_level = %v, want elevated (one goroutine blocked on a mutex)", res["risk_level"])
	}
	if rec, _ := res["recommendation"].(string); rec == "" {
		t.Errorf("recommendation = %v, want one sentence for the model", res["recommendation"])
	}
	waiting, ok := res["waiting_threads"].([]map[string]any)
	if !ok || len(waiting) == 0 {
		t.Fatalf("waiting_threads = %v, want the goroutine blocked on the mutex", res["waiting_threads"])
	}
	w := waiting[0]
	for _, k := range []string{"thread_id", "thread_name", "waiting_on_lock", "lock_owner", "wait_ms"} {
		if _, ok := w[k]; !ok {
			t.Errorf("waiting_threads[0].%s missing: %v", k, w)
		}
	}
	if lock, _ := w["waiting_on_lock"].(string); lock == "" {
		t.Errorf("waiting_on_lock = %v, want the mutex address or frame", w["waiting_on_lock"])
	}
	if w["lock_owner"] != nil {
		t.Errorf("lock_owner = %v, want null (Go cannot see who holds a mutex from stacks)", w["lock_owner"])
	}
}

func TestM8Rework_DetectDeadlockQuietProcess(t *testing.T) {
	initInspectors()
	runtime.GC()
	res := runToolObject(t, "detect_deadlock", nil)
	assertKeysPresent(t, "detect_deadlock", res, "deadlock_detected", "detection", "blocked_thread_count", "deadlocked_threads", "waiting_threads", "cycle_count", "risk_level", "recommendation")
	if res["detection"] != "heuristic" || res["deadlock_detected"] != false || res["cycle_count"] != 0 {
		t.Errorf("quiet: detection/deadlock_detected/cycle_count = %v/%v/%v", res["detection"], res["deadlock_detected"], res["cycle_count"])
	}
	if _, ok := res["waiting_threads"].([]map[string]any); !ok {
		t.Errorf("waiting_threads = %v, want a list", res["waiting_threads"])
	}
	if _, ok := res["recommendation"].(string); !ok {
		t.Errorf("recommendation = %v, want a string", res["recommendation"])
	}
	for _, v := range []string{"none", "low", "elevated", "high"} {
		if res["risk_level"] == v {
			return
		}
	}
	t.Errorf("risk_level = %v, want one of none/low/elevated/high", res["risk_level"])
}
