package memlimit

import (
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

func writeCgroup(t *testing.T, rel, content string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestCgroupLimit(t *testing.T) {
	cases := []struct {
		name, rel, content string
		want               int64
		ok                 bool
	}{
		{"v2 limit", "sys/fs/cgroup/memory.max", "1073741824\n", 1 << 30, true},
		{"v2 unlimited", "sys/fs/cgroup/memory.max", "max\n", 0, false},
		{"v1 limit", "sys/fs/cgroup/memory/memory.limit_in_bytes", "536870912\n", 512 << 20, true},
		{"v1 unlimited", "sys/fs/cgroup/memory/memory.limit_in_bytes", "9223372036854771712\n", 0, false},
		{"garbage", "sys/fs/cgroup/memory.max", "lots", 0, false},
	}
	for _, c := range cases {
		got, _, ok := CgroupLimit(writeCgroup(t, c.rel, c.content))
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %d %v", c.name, got, ok)
		}
	}
	if _, _, ok := CgroupLimit(t.TempDir()); ok {
		t.Error("no cgroup files must mean no limit")
	}
	if Target(1<<30) != 912680550 {
		t.Error("target is not 85%")
	}
}

func TestApply(t *testing.T) {
	defer debug.SetMemoryLimit(math.MaxInt64)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := writeCgroup(t, "sys/fs/cgroup/memory.max", "1073741824")

	t.Setenv("GOMEMLIMIT", "")
	got := Apply(logger, root)
	if got != Target(1<<30) || debug.SetMemoryLimit(-1) != got {
		t.Fatalf("limit not applied: %d (runtime %d)", got, debug.SetMemoryLimit(-1))
	}

	debug.SetMemoryLimit(math.MaxInt64)
	t.Setenv("GOMEMLIMIT", "700MiB")
	if Apply(logger, root) != 0 || debug.SetMemoryLimit(-1) != math.MaxInt64 {
		t.Fatal("GOMEMLIMIT from the environment must win")
	}

	t.Setenv("GOMEMLIMIT", "")
	if Apply(logger, t.TempDir()) != 0 {
		t.Fatal("no cgroup limit must set nothing")
	}
}
