//go:build unix

package debugagent

import "syscall"

// rlimitInto reports the open-files (RLIMIT_NOFILE) soft and hard limits.
func rlimitInto(out map[string]any) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return
	}
	out["open_files_soft"] = int64(rl.Cur)
	out["open_files_hard"] = int64(rl.Max)
}
