//go:build unix

package debugagent

import "syscall"

// fallbackFdCount counts open descriptors by probing FDs with Fstat, bounded by
// the soft RLIMIT_NOFILE. Used where /proc is not available (macOS, BSDs).
func fallbackFdCount() (int, bool) {
	maxFd := uint64(4096)
	var rlim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rlim); err == nil && rlim.Cur > 0 && rlim.Cur < 1<<20 {
		maxFd = rlim.Cur
	}
	count := 0
	var st syscall.Stat_t
	for fd := 0; uint64(fd) < maxFd; fd++ {
		if syscall.Fstat(fd, &st) == nil {
			count++
		}
	}
	return count, true
}
