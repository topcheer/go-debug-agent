//go:build windows

package debugagent

// cpuSecondsTotal: the standard library exposes no process CPU time on
// Windows without cgo, so cpu_percent is reported as unavailable.
func cpuSecondsTotal() (float64, bool) {
	return 0, false
}
