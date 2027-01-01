package main

import (
	"log/slog"
	"math"
	"runtime/debug"
	"strconv"
	"strings"
)

// cgroupMemoryMax is where a container reads its own memory limit (cgroup v2).
const cgroupMemoryMax = "/sys/fs/cgroup/memory.max"

// limitMemory has the garbage collector work harder as krm-foyer nears its container's
// memory limit. Go does not know of that limit by itself: it lets the heap grow to about
// twice what is in use, and the kernel then kills krm-foyer, and every open stream with it,
// over garbage. GOMEMLIMIT, which the runtime has read by now, is left as it was set.
func limitMemory(getenv func(string) string, readFile func(string) ([]byte, error), logger *slog.Logger) {
	if getenv("GOMEMLIMIT") != "" {
		return
	}
	// Outside a container, and on cgroup v1, there is no such file, and nothing to do.
	b, err := readFile(cgroupMemoryMax)
	if err != nil {
		return
	}
	if limit, ok := goMemoryLimit(string(b)); ok {
		debug.SetMemoryLimit(limit)
		logger.Info("memory limit read", "container", strings.TrimSpace(string(b)), "go", limit)
	}
}

// goMemoryLimit is nine tenths of the limit in a cgroup's memory.max. The rest is for what
// the Go runtime does not count, such as the kernel's socket buffers, and for the moment it
// takes to collect. It is false for "max", which is no limit.
func goMemoryLimit(memoryMax string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(memoryMax), 10, 64)
	if err != nil || n <= 0 || n == math.MaxInt64 {
		return 0, false
	}
	return n - n/10, true
}
