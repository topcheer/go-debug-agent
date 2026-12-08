package debugagent

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// residentSetSize reads the resident set size from procfs. Other platforms
// report no value rather than spawning a helper process on a timer.
func residentSetSize() (float64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return float64(pages * uint64(os.Getpagesize())), true
}

// osThreadCount counts the OS threads through /proc/self/task (procfs only).
func osThreadCount() (float64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return 0, false
	}
	return float64(len(entries)), true
}

// sampledFDCount is the cheap variant of getFdCount for the timer: procfs only,
// never the fstat probe that walks the descriptor table.
func sampledFDCount() (float64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	return float64(len(entries)), true
}
