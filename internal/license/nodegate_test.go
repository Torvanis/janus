package license

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestNodeGateSurgeWindowAndLogs(t *testing.T) {
	var buf bytes.Buffer
	g := NewNodeGate(slog.New(slog.NewTextHandler(&buf, nil)))
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	g.Observe(t0, 2, 2, 1) // outside: surge allowance starts
	if g.Refusing() || g.Status().Licensed {
		t.Fatalf("start: %+v", g.Status())
	}
	g.Observe(t0.Add(NodeSurgeWindow-time.Second), 2, 2, 1)
	if g.Refusing() {
		t.Fatal("refused inside the window")
	}
	g.Observe(t0.Add(NodeSurgeWindow), 2, 2, 1)
	g.Observe(t0.Add(NodeSurgeWindow+time.Minute), 2, 2, 1)
	if !g.Refusing() || !strings.Contains(g.Message(), "license covers 1 node") {
		t.Fatalf("after window: %+v %q", g.Status(), g.Message())
	}
	// Unknown rank keeps the decision.
	g.Observe(t0.Add(NodeSurgeWindow+2*time.Minute), 0, 2, 1)
	if !g.Refusing() {
		t.Fatal("unknown rank released the gate")
	}
	g.Observe(t0.Add(NodeSurgeWindow+3*time.Minute), 1, 1, 1) // the other replica left
	if g.Refusing() || !g.Status().Licensed {
		t.Fatalf("after slot freed: %+v", g.Status())
	}
	logs := buf.String()
	if strings.Count(logs, "level=WARN") != 1 || !strings.Contains(logs, "stopped serving") ||
		!strings.Contains(logs, "within the licensed node count again") {
		t.Fatalf("logs:\n%s", logs)
	}
	// Leaving the set restarts the full window.
	g.Observe(t0.Add(time.Hour), 2, 2, 1)
	g.Observe(t0.Add(time.Hour+NodeSurgeWindow-time.Second), 2, 2, 1)
	if g.Refusing() {
		t.Fatal("window did not restart")
	}
	// nodes=0 is unlimited; a nil gate never refuses.
	g.Observe(t0.Add(2*time.Hour), 5, 5, 0)
	if g.Refusing() || !g.Status().Licensed {
		t.Fatalf("unlimited: %+v", g.Status())
	}
	var none *NodeGate
	none.Observe(t0, 9, 9, 1)
	if none.Refusing() || !none.Status().Licensed {
		t.Fatal("nil gate")
	}
}
