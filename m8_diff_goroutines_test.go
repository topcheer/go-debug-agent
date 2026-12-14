package debugagent

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// M8 step 3: diff_goroutines, a platform-specific tool (no contract): the
// goroutines that appeared, ended or are still blocked since the previous
// call, compared by goroutine number and stack signature.

func resetGoroutineDiff(t *testing.T) {
	t.Helper()
	goroutineDiffMu.Lock()
	saved := lastGoroutineSnapshot
	lastGoroutineSnapshot = nil
	goroutineDiffMu.Unlock()
	t.Cleanup(func() {
		goroutineDiffMu.Lock()
		lastGoroutineSnapshot = saved
		goroutineDiffMu.Unlock()
	})
}

type blockedPair struct {
	mu   sync.Mutex
	rel  chan struct{}
	done chan struct{}
}

// startBlockedMutex parks a goroutine on a held mutex until release.
func startBlockedMutex() *blockedPair {
	p := &blockedPair{rel: make(chan struct{}), done: make(chan struct{})}
	p.mu.Lock()
	go func() {
		defer close(p.done)
		p.mu.Lock()
		p.mu.Unlock()
		<-p.rel
	}()
	// Wait until the goroutine is really parked on the mutex.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if grepBlockedGoroutine("sync.Mutex.Lock") > 0 {
			return p
		}
		time.Sleep(5 * time.Millisecond)
	}
	return p
}

// startBlockedChan parks a goroutine on a channel receive.
func startBlockedChan() (release chan struct{}, done chan struct{}) {
	release = make(chan struct{})
	done = make(chan struct{})
	ch := make(chan struct{})
	go func() {
		defer close(done)
		<-ch
	}()
	go func() {
		defer close(release)
		<-release
		close(ch)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if grepBlockedGoroutine("chan receive") > 0 {
			return release, done
		}
		time.Sleep(5 * time.Millisecond)
	}
	return release, done
}

func grepBlockedGoroutine(state string) int {
	raw := captureAllGoroutineStacks()
	n := 0
	for _, b := range strings.Split(raw, "\ngoroutine ") {
		if i := strings.Index(b, "["); i >= 0 && strings.Contains(b[:i+20], state) {
			n++
		}
	}
	return n
}

func TestM8DiffGoroutines_FirstCallEstablishesBaseline(t *testing.T) {
	initInspectors()
	resetGoroutineDiff(t)
	start := time.Now()
	res := runToolObject(t, "diff_goroutines", nil)
	t.Logf("diff_goroutines read cost: %v", time.Since(start))

	assertKeysPresent(t, "diff_goroutines", res,
		"first_call", "baseline_time", "snapshot_time", "total_goroutines",
		"new_count", "finished_count", "still_blocked_count", "unchanged_count",
		"new", "finished", "still_blocked", "truncated", "message")
	if res["first_call"] != true {
		t.Errorf("first_call = %v, want true", res["first_call"])
	}
	if msg, _ := res["message"].(string); !strings.Contains(strings.ToLower(msg), "baseline") {
		t.Errorf("message = %v, want it to say the baseline was established", res["message"])
	}
	for _, k := range []string{"new", "finished", "still_blocked"} {
		if l, ok := res[k].([]map[string]any); !ok || len(l) != 0 {
			t.Errorf("%s = %v, want an empty list on the first call", k, res[k])
		}
	}
	if res["total_goroutines"] == 0 {
		t.Errorf("total_goroutines = %v, want the live count", res["total_goroutines"])
	}
	assertDefinitionParams(t, "diff_goroutines")
}

func TestM8DiffGoroutines_NewFinishedAndStillBlocked(t *testing.T) {
	initInspectors()
	resetGoroutineDiff(t)

	// A goroutine blocked before the baseline: still blocked in the second
	// snapshot, finished before the third.
	long := startBlockedMutex()
	first := runToolObject(t, "diff_goroutines", nil)
	if first["first_call"] != true {
		t.Fatalf("first call: %v", first)
	}

	time.Sleep(60 * time.Millisecond)
	// A goroutine that appears after the baseline and blocks.
	short := startBlockedMutex()
	second := runToolObject(t, "diff_goroutines", nil)
	if second["first_call"] != false {
		t.Fatalf("second call still first: %v", second)
	}

	blocked := second["still_blocked"].([]map[string]any)
	if len(blocked) == 0 {
		t.Fatalf("still_blocked empty; want the goroutine blocked since the baseline: %v", second)
	}
	var sawLong bool
	for _, e := range blocked {
		for _, k := range []string{"goroutine_id", "state", "top_frame", "wait_ms", "blocked_ms", "signature"} {
			if _, ok := e[k]; !ok {
				t.Errorf("still_blocked entry missing %s: %v", k, e)
			}
		}
		if ms, ok := e["blocked_ms"].(float64); !ok || ms < 40 {
			t.Errorf("blocked_ms = %v, want the time since the baseline (>= 40 ms)", e["blocked_ms"])
		}
		if st, _ := e["state"].(string); strings.Contains(st, "Mutex.Lock") {
			sawLong = true
		}
	}
	if !sawLong {
		t.Errorf("the mutex-blocked goroutine is not in still_blocked: %v", blocked)
	}

	newList := second["new"].([]map[string]any)
	var sawNewBlocked bool
	for _, e := range newList {
		for _, k := range []string{"goroutine_id", "state", "top_frame", "wait_ms", "blocked_ms"} {
			if _, ok := e[k]; !ok {
				t.Errorf("new entry missing %s: %v", k, e)
			}
		}
		if st, _ := e["state"].(string); strings.Contains(st, "Mutex.Lock") {
			sawNewBlocked = true
			if e["blocked_ms"] != nil {
				t.Errorf("a new goroutine has no earlier observation: blocked_ms = %v, want null", e["blocked_ms"])
			}
		}
	}
	if !sawNewBlocked {
		t.Errorf("the goroutine started after the baseline is not in new: %v", newList)
	}

	// Release both: the long one ends before the third snapshot (it was in
	// both earlier snapshots, so it is "finished"); the short one too.
	long.mu.Unlock()
	close(long.rel)
	short.mu.Unlock()
	close(short.rel)
	<-long.done
	<-short.done
	time.Sleep(20 * time.Millisecond)
	third := runToolObject(t, "diff_goroutines", nil)
	finished := third["finished"].([]map[string]any)
	if third["finished_count"] == 0 || len(finished) == 0 {
		t.Fatalf("finished = %v, want the released goroutines", third["finished"])
	}
	for _, e := range finished {
		for _, k := range []string{"goroutine_id", "state", "top_frame", "wait_ms"} {
			if _, ok := e[k]; !ok {
				t.Errorf("finished entry missing %s: %v", k, e)
			}
		}
	}
	if third["new_count"] != len(third["new"].([]map[string]any)) {
		t.Errorf("new_count does not match the list")
	}
}

func TestM8DiffGoroutines_TruncatesHugeSnapshots(t *testing.T) {
	initInspectors()
	resetGoroutineDiff(t)
	const n = diffGoroutineCap + 200
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && grepBlockedGoroutine("chan receive") < diffGoroutineCap {
		time.Sleep(10 * time.Millisecond)
	}
	res := runToolObject(t, "diff_goroutines", nil)
	close(release)
	wg.Wait()

	if res["truncated"] != true {
		t.Errorf("truncated = %v, want true with more than %d goroutines", res["truncated"], diffGoroutineCap)
	}
	if msg, _ := res["message"].(string); !strings.Contains(msg, "truncated") {
		t.Errorf("message = %v, want it to say the snapshot was truncated", res["message"])
	}
}
