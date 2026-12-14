package debugagent

import (
	"sync"
	"testing"
)

// M8 step 1, item 1 (unlocked concurrent reads and writes), part A:
// take_heap_snapshot incremented heapSnapshotSeq and built the snapshot ID
// before taking heapSnapshotMu. Since M5 runs contiguous read-only tools
// concurrently, two take_heap_snapshot calls in one turn raced on the counter
// and could hand out the same ID twice (compare_heap_snapshots then compared a
// snapshot with itself).
func TestM8Item1_ConcurrentHeapSnapshotsGetUniqueIDs(t *testing.T) {
	initInspectors()
	heapSnapshotMu.Lock()
	savedSnapshots, savedSeq := heapSnapshots, heapSnapshotSeq
	heapSnapshots, heapSnapshotSeq = nil, 0
	heapSnapshotMu.Unlock()
	t.Cleanup(func() {
		heapSnapshotMu.Lock()
		heapSnapshots, heapSnapshotSeq = savedSnapshots, savedSeq
		heapSnapshotMu.Unlock()
	})

	const workers = 16
	ids := make([]string, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			res, ok := ExecuteTool("take_heap_snapshot", nil).(map[string]any)
			if !ok {
				t.Errorf("take_heap_snapshot returned %T", res)
				return
			}
			if err, present := res["error"]; present {
				t.Errorf("take_heap_snapshot failed: %v", err)
				return
			}
			id, _ := res["snapshot_id"].(string)
			ids[slot] = id
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, id := range ids {
		if id == "" {
			t.Errorf("worker %d got an empty snapshot id", i)
			continue
		}
		if seen[id] {
			t.Errorf("duplicate snapshot id %q (workers share one counter without the lock)", id)
		}
		seen[id] = true
	}
	heapSnapshotMu.Lock()
	defer heapSnapshotMu.Unlock()
	if len(heapSnapshots) != workers {
		t.Errorf("stored %d snapshots, want %d", len(heapSnapshots), workers)
	}
	stored := map[string]bool{}
	for _, s := range heapSnapshots {
		if stored[s.ID] {
			t.Errorf("duplicate stored snapshot id %q", s.ID)
		}
		stored[s.ID] = true
	}
}

// Part B: get_wait_groups and detect_deadlock read the state word of the host's
// live sync.WaitGroup / sync.Mutex through a plain (non-atomic) pointer
// dereference while the host may be mutating it. The race detector cannot see
// it (the host side is atomic), but it is a data race under the Go memory model
// and on 32-bit platforms the 64-bit WaitGroup state can be read torn. The
// reads must go through the atomic load of the same word.
func TestM8Item1_WaitGroupAndMutexStateReadsAreAtomic(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(3)
	counter, waiters := extractWaitGroupState(&wg)
	if counter != 3 || waiters != 0 {
		t.Errorf("extractWaitGroupState = (%d, %d), want (3, 0)", counter, waiters)
	}
	wg.Add(-3)

	var mu sync.Mutex
	mu.Lock()
	if !isMutexLocked(&mu) {
		t.Errorf("isMutexLocked(locked) = false, want true")
	}
	mu.Unlock()
	if isMutexLocked(&mu) {
		t.Errorf("isMutexLocked(unlocked) = true, want false")
	}

	// Run the readers against a host that mutates the primitives, under the
	// race detector: no report is allowed.
	stop := make(chan struct{})
	var host sync.WaitGroup
	host.Add(2)
	go func() {
		defer host.Done()
		for i := 0; i < 20000; i++ {
			wg.Add(1)
			wg.Done()
		}
	}()
	go func() {
		defer host.Done()
		for i := 0; i < 20000; i++ {
			mu.Lock()
			mu.Unlock()
		}
	}()
	for i := 0; i < 20000; i++ {
		_, _ = extractWaitGroupState(&wg)
		_ = isMutexLocked(&mu)
	}
	host.Wait()
	close(stop)
	_ = stop
}
