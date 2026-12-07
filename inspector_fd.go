package debugagent

import (
	"os"
	"runtime"
)

func registerFdInspector() {
	RegisterTool("get_fd_count", "Get the current number of open file descriptors", nil, func(args map[string]any) (any, error) {
		count, method := getFdCount()
		return map[string]any{
			"fd_count": count,
			"method":   method,
			"os":       runtime.GOOS,
		}, nil
	})

	RegisterTool("get_fd_limit", "Get file descriptor soft and hard limits (RLIMIT_NOFILE)", nil, func(args map[string]any) (any, error) {
		limits := map[string]any{}
		rlimitInto(limits)
		result := map[string]any{
			"soft_limit": limits["open_files_soft"],
			"hard_limit": limits["open_files_hard"],
			"available":  limits["open_files_soft"] != nil,
		}
		if result["available"] == false {
			result["reason"] = "file descriptor limits (RLIMIT_NOFILE) do not exist on this platform"
		}
		return result, nil
	})
}

// getFdCount returns the number of open file descriptors and the detection
// method used ("procfs", "fstat", or "unknown").
func getFdCount() (int, string) {
	// Linux: read /proc/self/fd
	if runtime.GOOS == "linux" {
		if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
			return len(entries), "procfs"
		}
	}
	if n, ok := fallbackFdCount(); ok {
		return n, "fstat"
	}
	return 0, "unknown"
}
