package debugagent

import (
	"runtime"
	"sort"
	"strings"
	"time"
)

// M8 step 3 contract get_alloc_profile: where the process allocates memory.
//
// Go's heap profile (runtime.MemProfile) counts allocations since the process
// started: there is no window, so window_seconds is null and since is the
// process start. The profiler samples one allocation in about every
// runtime.MemProfileRate bytes and scales the figures up (sampled: true); the
// tool never touches MemProfileRate and never forces a GC.

type allocSite struct {
	function   string
	file       string
	line       int64
	bytes      int64
	objects    int64
	inuseBytes int64
}

func registerAllocProfileInspector() {
	RegisterTool("get_alloc_profile", "Where the process allocates: sites (function, file, line) with the most bytes since the process started (sampled heap profile; no window in Go).", map[string]ToolParam{
		"duration_seconds": {Type: "integer", Description: "Accepted for the shared contract; Go's heap profile has no window, so it is not used", Required: false},
		"limit":            {Type: "integer", Description: "Sites to return at most (default 20, 1-200)", Required: false},
	}, func(args map[string]any) (any, error) {
		limit := 20
		if v, ok := args["limit"].(float64); ok && int(v) > 0 {
			limit = int(v)
		}
		if limit > 200 {
			limit = 200
		}

		result := map[string]any{
			"available":      runtime.MemProfileRate > 0,
			"window_seconds": nil,
			"since":          agentProcessStart.Format(time.RFC3339),
			"total_bytes":    nil,
			"sampled":        true,
			"sites":          []map[string]any{},
			"truncated":      false,
			"message":        nil,
			"error":          nil,
		}
		if runtime.MemProfileRate <= 0 {
			result["message"] = "The heap profiler is off (runtime.MemProfileRate is 0). Set runtime.MemProfileRate (default 512 KiB) before the first allocation, or build without GODEBUG=... to re-enable sampling; the tool does not switch it on."
			result["go"] = map[string]any{"sample_rate": 0, "note": "heap profile counts since the process started; no window"}
			return result, nil
		}

		// inuseZero false: the records carry every allocation since the
		// process started (AllocBytes/AllocObjects), not only the live ones.
		var records []runtime.MemProfileRecord
		for {
			n, ok := runtime.MemProfile(records, false)
			if ok {
				records = records[:n]
				break
			}
			records = make([]runtime.MemProfileRecord, n+n/8+1)
		}

		sites := map[[3]any]*allocSite{}
		var totalBytes, totalObjects int64
		for i := range records {
			r := &records[i]
			if r.AllocBytes == 0 && r.InUseBytes() == 0 {
				continue
			}
			totalBytes += r.AllocBytes
			totalObjects += r.AllocObjects
			fn, file, line := topAllocFrame(r.Stack())
			key := [3]any{fn, file, line}
			s := sites[key]
			if s == nil {
				s = &allocSite{function: fn, file: file, line: line}
				sites[key] = s
			}
			s.bytes += r.AllocBytes
			s.objects += r.AllocObjects
			s.inuseBytes += r.InUseBytes()
		}

		all := make([]*allocSite, 0, len(sites))
		for _, s := range sites {
			all = append(all, s)
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].bytes != all[j].bytes {
				return all[i].bytes > all[j].bytes
			}
			return all[i].function < all[j].function
		})
		result["truncated"] = len(all) > limit
		out := make([]map[string]any, 0, len(all))
		for _, s := range all {
			if len(out) >= limit {
				break
			}
			var fn, file any
			if s.function != "" {
				fn = s.function
			}
			if s.file != "" {
				file = s.file
			}
			var line any
			if s.line > 0 {
				line = s.line
			}
			out = append(out, map[string]any{
				"function":    fn,
				"file":        file,
				"line":        line,
				"bytes":       s.bytes,
				"count":       s.objects,
				"inuse_bytes": s.inuseBytes,
			})
		}
		result["sites"] = out
		result["total_bytes"] = totalBytes
		result["go"] = map[string]any{
			"sample_rate":   runtime.MemProfileRate,
			"total_objects": totalObjects,
			"note":          "runtime.MemProfile counts since the process started (no window); since is when the agent package loaded. Figures are sampled and scaled up by the runtime; inuse_bytes is what is still alive at the site. A site is the first frame outside the runtime's allocation entry points (the profiler's stacks start at runtime.mallocgc). The profile may be up to two GC cycles old.",
		}
		return result, nil
	})
}

// topAllocFrame resolves the allocation site of a profile record's stack. The
// heap profiler's stacks start inside the allocator (runtime.mallocgc,
// runtime.growslice, runtime.convT..., map assignment), so the site is the
// first frame that is not runtime allocation machinery; a stack that is all
// runtime is attributed to its top frame as it is.
func topAllocFrame(stack []uintptr) (fn, file string, line int64) {
	var topFn, topFile string
	var topLine int64
	for _, pc := range stack {
		f := runtime.FuncForPC(pc)
		if f == nil {
			continue
		}
		name := f.Name()
		if name == "" {
			continue
		}
		fl, ln := f.FileLine(pc)
		if topFn == "" {
			topFn, topFile, topLine = name, fl, int64(ln)
		}
		if !isRuntimeAllocatorFrame(name) {
			return name, fl, int64(ln)
		}
	}
	return topFn, topFile, topLine
}

// isRuntimeAllocatorFrame reports whether a function is the runtime's own
// allocation entry point (the frame the profiler records before the caller).
func isRuntimeAllocatorFrame(name string) bool {
	if !strings.HasPrefix(name, "runtime.") {
		return false
	}
	rest := strings.TrimPrefix(name, "runtime.")
	for _, prefix := range []string{"malloc", "growslice", "makeslice", "newobject", "newarray", "makechan", "chanmake", "makemap", "mapassign", "convT", "slicebytetostring", "stringtoslicebyte", "rawstring", "gostring", "intstring"} {
		if strings.HasPrefix(rest, prefix) {
			return true
		}
	}
	return false
}
