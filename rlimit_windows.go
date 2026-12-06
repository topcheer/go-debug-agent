//go:build windows

package debugagent

// rlimitInto is a no-op on Windows: there is no RLIMIT_NOFILE equivalent.
func rlimitInto(map[string]any) {}
