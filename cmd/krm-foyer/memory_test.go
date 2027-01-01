package main

import (
	"errors"
	"io"
	"log/slog"
	"math"
	"runtime/debug"
	"testing"
)

func TestLimitMemory(t *testing.T) {
	tests := map[string]struct {
		env, memoryMax string
		err            error
		want           int64
	}{
		"nine tenths of the container's limit": {memoryMax: "536870912\n", want: 483183821},
		"a container without a limit":          {memoryMax: "max\n", want: math.MaxInt64},
		"no cgroup v2":                         {err: errors.New("no such file"), want: math.MaxInt64},
		"nonsense":                             {memoryMax: "512Mi\n", want: math.MaxInt64},
		"an empty file":                        {want: math.MaxInt64},
		"a limit of zero":                      {memoryMax: "0\n", want: math.MaxInt64},
		"GOMEMLIMIT set by the operator":       {env: "100MiB", memoryMax: "536870912\n", want: math.MaxInt64},
		"GOMEMLIMIT turned off":                {env: "off", memoryMax: "536870912\n", want: math.MaxInt64},
	}
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// The runtime's own default: the value a case that changes nothing leaves.
			debug.SetMemoryLimit(math.MaxInt64)
			limitMemory(
				func(key string) string {
					if key != "GOMEMLIMIT" {
						t.Errorf("read %s", key)
					}
					return tc.env
				},
				func(path string) ([]byte, error) {
					if path != "/sys/fs/cgroup/memory.max" {
						t.Errorf("read %s", path)
					}
					return []byte(tc.memoryMax), tc.err
				},
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			if got := debug.SetMemoryLimit(-1); got != tc.want {
				t.Fatalf("memory limit %d, want %d", got, tc.want)
			}
		})
	}
}
