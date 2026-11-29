// Package memlimit sets the Go runtime's soft memory limit from the
// container's cgroup memory limit, so the garbage collector works harder
// before the kernel's OOM killer ends the process (a heavy report shares the
// process with live proxy traffic).
package memlimit

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// Fraction of the cgroup limit used as the Go soft limit. The rest covers
// memory the Go runtime does not manage (cgo, thread stacks, page cache
// charged to the cgroup).
const Fraction = 0.85

// unlimited is the threshold above which a cgroup v1 limit means "no limit"
// (v1 reports a page-rounded max int64 instead of "max").
const unlimited = int64(1) << 60

// cgroupFiles lists where the limit can be read, relative to the root:
// cgroup v2 (unified) first, then cgroup v1.
var cgroupFiles = []string{
	"sys/fs/cgroup/memory.max",
	"sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// CgroupLimit returns the memory limit in bytes of the cgroup the process
// runs in, read below root ("/" in production). ok is false when no limit is
// set or none is readable.
func CgroupLimit(root string) (limit int64, source string, ok bool) {
	for _, rel := range cgroupFiles {
		path := filepath.Join(root, rel)
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(b))
		if v == "" || v == "max" {
			return 0, path, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n >= unlimited {
			return 0, path, false
		}
		return n, path, true
	}
	return 0, "", false
}

// Target is the soft limit for a cgroup limit.
func Target(cgroupLimit int64) int64 {
	return int64(float64(cgroupLimit) * Fraction)
}

// Apply sets the soft memory limit to Fraction of the cgroup limit unless
// GOMEMLIMIT is set (the runtime already applied it). It logs the decision
// once and returns the limit it set (0 when it set none).
func Apply(logger *slog.Logger, root string) int64 {
	if logger == nil {
		logger = slog.Default()
	}
	if v := strings.TrimSpace(os.Getenv("GOMEMLIMIT")); v != "" {
		logger.Info("go memory limit from GOMEMLIMIT", "gomemlimit", v)
		return 0
	}
	limit, source, ok := CgroupLimit(root)
	if !ok {
		logger.Info("go memory limit not set: no container memory limit found")
		return 0
	}
	target := Target(limit)
	debug.SetMemoryLimit(target)
	logger.Info("go memory limit set from container limit", "cgroup_limit_bytes", limit, "go_memory_limit_bytes", target, "source", source)
	return target
}
