//go:build windows

package debugagent

// fallbackFdCount has no portable equivalent on Windows: the fd tools report
// "unknown" instead of a misleading number.
func fallbackFdCount() (int, bool) { return 0, false }
