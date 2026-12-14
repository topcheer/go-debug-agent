package debugagent

import (
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// M8 step 3, platform-specific diff_goroutines: the goroutines that appeared,
// ended or are still blocked since the previous call, compared by goroutine
// number and stack signature. The first call establishes the baseline and says
// so. Snapshots are kept under a lock and truncated above diffGoroutineCap.

// diffGoroutineCap bounds the snapshot: a process with more goroutines is
// compared on its first cap goroutines and the answer says so.
const diffGoroutineCap = 5000

type goroutineEntry struct {
	goroutineID int
	state       string // "running", "chan receive", "sync.Mutex.Lock", ...
	waitMS      *float64
	topFrame    string // function of the top frame, with file:line
	signature   string // function names of the frames, arguments removed
	blocked     bool
	firstSeen   time.Time // when a snapshot first saw it blocked (zero when not blocked)
}

type goroutineSnapshot struct {
	at      time.Time
	entries map[int]*goroutineEntry
	order   []int
	total   int
}

var (
	goroutineDiffMu       sync.Mutex
	lastGoroutineSnapshot *goroutineSnapshot
)

// goroutineHeaderRe parses "12 [sync.Mutex.Lock, 2 minutes]:" or "12 [runnable]:".
var goroutineHeaderRe = regexp.MustCompile(`^(\d+)\s+(?:\[([^\]]*)\])?:`)

// goroutineWaitRe parses the wait duration inside the state bracket ("[chan
// receive, 2 minutes]", "[sleep, 1.5 seconds]", "[IO wait, 3 hours]").
var goroutineWaitRe = regexp.MustCompile(`^\s*(.*?),\s*([0-9]+(?:\.[0-9]+)?\s*(?:nanoseconds?|ns|microseconds?|µs|us|milliseconds?|ms|seconds?|s|minutes?|m|hours?|h))\s*$`)

// goroutineFileLineRe matches the "/path/file.go:123 +0x1a" line under a frame.
var goroutineFileLineRe = regexp.MustCompile(`^(.+\.go):(\d+)(?:\s+\+0x[0-9a-f]+)?$`)

// blockedGoroutineStates are the runtime states in which a goroutine waits for
// something it does not control.
func isBlockedGoroutineState(state string) bool {
	switch {
	case state == "running" || state == "runnable" || state == "syscall" || state == "not in go" || state == "idle" || state == "":
		return false
	case strings.Contains(state, "Mutex") || strings.Contains(state, "RWMutex"):
		return true
	case strings.HasPrefix(state, "chan ") || state == "select" || state == "IO wait" || state == "sleep":
		return true
	case strings.Contains(state, "WaitGroup") || strings.Contains(state, "semacquire") || strings.Contains(state, "wait"):
		return true
	}
	return false
}

// parseGoroutineWait turns "2 minutes", "1.5 seconds", "3 hours" into ms.
func parseGoroutineWait(s string) *float64 {
	units := map[string]string{
		"nanosecond": "ns", "nanoseconds": "ns",
		"microsecond": "us", "microseconds": "us",
		"millisecond": "ms", "milliseconds": "ms",
		"second": "s", "seconds": "s",
		"minute": "m", "minutes": "m",
		"hour": "h", "hours": "h",
	}
	normalized := goroutineWaitWordRe.ReplaceAllStringFunc(s, func(w string) string {
		if u, ok := units[strings.ToLower(w)]; ok {
			return u
		}
		return w
	})
	normalized = strings.ReplaceAll(normalized, "µs", "us")
	normalized = strings.Join(strings.Fields(normalized), "")
	d, err := time.ParseDuration(normalized)
	if err != nil {
		return nil
	}
	ms := float64(d.Microseconds()) / 1000
	return &ms
}

// goroutineWaitWordRe matches a duration written in words.
var goroutineWaitWordRe = regexp.MustCompile(`(?i)\b(nanoseconds?|microseconds?|milliseconds?|seconds?|minutes?|hours?)\b`)

// captureGoroutineSnapshot takes one snapshot of all goroutines, capped.
func captureGoroutineSnapshot() *goroutineSnapshot {
	raw := captureAllGoroutineStacks()
	snap := &goroutineSnapshot{at: time.Now(), entries: map[int]*goroutineEntry{}}
	blocks := strings.Split(raw, "\ngoroutine ")
	if blocks[0] != "" && strings.HasPrefix(blocks[0], "goroutine ") {
		blocks[0] = blocks[0][len("goroutine "):]
	} else {
		blocks = blocks[1:]
	}
	snap.total = len(blocks)
	for _, block := range blocks {
		if len(snap.order) >= diffGoroutineCap {
			break
		}
		e := parseGoroutineBlock(block)
		if e == nil {
			continue
		}
		snap.entries[e.goroutineID] = e
		snap.order = append(snap.order, e.goroutineID)
	}
	return snap
}

// parseGoroutineBlock parses one "ID [state, wait]:\nframes..." block.
func parseGoroutineBlock(block string) *goroutineEntry {
	block = strings.TrimSpace(block)
	if block == "" {
		return nil
	}
	lines := strings.Split(block, "\n")
	m := goroutineHeaderRe.FindStringSubmatch(strings.TrimSpace(lines[0]))
	if m == nil {
		return nil
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	state := m[2]
	var waitMS *float64
	if wm := goroutineWaitRe.FindStringSubmatch(state); wm != nil {
		if w := parseGoroutineWait(wm[2]); w != nil {
			waitMS = w
			state = wm[1]
		}
	}
	state = strings.TrimSpace(state)

	e := &goroutineEntry{goroutineID: id, state: state, waitMS: waitMS}
	var frames []string
	for i, l := range lines[1:] {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "created by") {
			break
		}
		// The file:line line under a frame is not a frame.
		if goroutineFileLineRe.MatchString(l) {
			continue
		}
		fn := trimFrameArgs(l)
		if fn == "" {
			continue
		}
		frames = append(frames, fn)
		if e.topFrame == "" {
			e.topFrame = fn
			// The next line of the dump holds the frame's file and line.
			if i+2 < len(lines) {
				if fl := goroutineFileLineRe.FindStringSubmatch(strings.TrimSpace(lines[i+2])); fl != nil {
					e.topFrame = fn + " (" + fl[1] + ":" + fl[2] + ")"
				}
			}
		}
	}
	e.signature = strings.Join(frames, ";")
	e.blocked = isBlockedGoroutineState(e.state)
	return e
}

// trimFrameArgs removes the balanced argument list at the end of a frame line,
// so "net.(*netFD).accept(0x1, 0x2)" gives "net.(*netFD).accept" and a pointer
// receiver's parentheses stay part of the name. A line without an argument
// list is returned as it is.
func trimFrameArgs(l string) string {
	if !strings.HasSuffix(l, ")") {
		return l
	}
	depth := 0
	for i := len(l) - 1; i >= 0; i-- {
		switch l[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				if i == 0 {
					return l
				}
				return strings.TrimSpace(l[:i])
			}
		}
	}
	return l
}

func registerGoroutineDiffInspector() {
	RegisterTool("diff_goroutines", "Goroutines new, finished or still blocked since the previous call (by goroutine number and stack signature); the first call establishes the baseline.", nil, func(args map[string]any) (any, error) {
		current := captureGoroutineSnapshot()

		goroutineDiffMu.Lock()
		previous := lastGoroutineSnapshot
		lastGoroutineSnapshot = current
		goroutineDiffMu.Unlock()

		result := map[string]any{
			"first_call":          previous == nil,
			"baseline_time":       nil,
			"snapshot_time":       current.at.Format(time.RFC3339Nano),
			"total_goroutines":    current.total,
			"new_count":           0,
			"finished_count":      0,
			"still_blocked_count": 0,
			"unchanged_count":     0,
			"new":                 []map[string]any{},
			"finished":            []map[string]any{},
			"still_blocked":       []map[string]any{},
			"compared_with":       "goroutine number and stack signature",
			"truncated":           current.total > diffGoroutineCap,
			"message":             nil,
		}
		var message string
		switch {
		case previous == nil && current.total > diffGoroutineCap:
			message = "Baseline established from the first " + strconv.Itoa(diffGoroutineCap) + " of " + strconv.Itoa(current.total) + " goroutines (the snapshot is truncated above that); call again to see what appeared, ended or is still blocked."
		case previous == nil:
			message = "Baseline established at " + current.at.Format(time.RFC3339) + " (" + strconv.Itoa(current.total) + " goroutines); call again to see what appeared, ended or is still blocked."
		case current.total > diffGoroutineCap:
			message = "Snapshot truncated: " + strconv.Itoa(current.total) + " goroutines, compared the first " + strconv.Itoa(diffGoroutineCap) + "."
		}
		result["message"] = nil
		if message != "" {
			result["message"] = message
		}
		if previous == nil {
			return result, nil
		}
		result["baseline_time"] = previous.at.Format(time.RFC3339Nano)

		// Goroutines seen blocked in the previous snapshot keep their first-seen
		// time, so blocked_ms can span more than two calls.
		now := current.at
		newList := make([]map[string]any, 0)
		still := make([]map[string]any, 0)
		finished := make([]map[string]any, 0)
		unchanged := 0
		for _, id := range current.order {
			e := current.entries[id]
			prev := previous.entries[id]
			if prev == nil {
				newList = append(newList, goroutineEntryView(e, nil))
				continue
			}
			if e.blocked {
				firstSeen := prev.firstSeen
				if firstSeen.IsZero() && prev.blocked {
					firstSeen = previous.at
				}
				var blockedMS *float64
				if !firstSeen.IsZero() {
					ms := float64(now.Sub(firstSeen).Microseconds()) / 1000
					blockedMS = &ms
				}
				e.firstSeen = firstSeen
				still = append(still, goroutineEntryView(e, blockedMS))
				continue
			}
			if prev.signature == e.signature && prev.state == e.state {
				unchanged++
			}
		}
		for _, id := range previous.order {
			if _, ok := current.entries[id]; !ok {
				finished = append(finished, goroutineEntryView(previous.entries[id], nil))
			}
		}
		result["new"] = newList
		result["still_blocked"] = still
		result["finished"] = finished
		result["new_count"] = len(newList)
		result["still_blocked_count"] = len(still)
		result["finished_count"] = len(finished)
		result["unchanged_count"] = unchanged
		result["total_goroutines"] = runtime.NumGoroutine()
		return result, nil
	})
}

func goroutineEntryView(e *goroutineEntry, blockedMS *float64) map[string]any {
	if e == nil {
		return nil
	}
	var frame any
	if e.topFrame != "" {
		frame = e.topFrame
	}
	var waitMS, blocked any
	if e.waitMS != nil {
		waitMS = *e.waitMS
	}
	if blockedMS != nil {
		blocked = *blockedMS
	}
	return map[string]any{
		"goroutine_id": e.goroutineID,
		"state":        e.state,
		"top_frame":    frame,
		"wait_ms":      waitMS,
		"blocked_ms":   blocked,
		"signature":    e.signature,
	}
}
