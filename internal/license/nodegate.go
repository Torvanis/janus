package license

import (
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// NodeSurgeWindow is how long a replica may run outside the licensed node
// count before it stops serving. Rolling updates with maxSurge briefly run
// one replica more than the license covers; the old pod leaves well inside
// this window, so a normal rollout never trips the limit.
const NodeSurgeWindow = 15 * time.Minute

// NodeGate enforces the license's node limit on one replica (owner ruling
// 2026-12-18: the node limit is enforced). Every heartbeat reports this
// replica's position among the live replicas ordered by start time; the
// first N (N = licensed nodes) are licensed. A replica outside that set
// continuously for NodeSurgeWindow refuses traffic until a slot frees up (a
// licensed replica stops, or its heartbeat expires) or a key with more nodes
// is installed. N = 0 means unlimited. The choice is deterministic across
// replicas because every one of them reads the same table.
//
// A nil *NodeGate never refuses, so single-process wiring and tests need
// nothing.
type NodeGate struct {
	log    *slog.Logger
	window time.Duration

	mu           sync.Mutex
	observed     bool
	rank         int
	live         int
	limit        int
	outsideSince time.Time
	refusing     bool
}

// NodeStatus is a NodeGate snapshot for /readyz, logs and the license page.
type NodeStatus struct {
	// Limit is the licensed node count (0 = unlimited).
	Limit int `json:"limit"`
	// Live is the number of live replicas at the last heartbeat.
	Live int `json:"live"`
	// Rank is this replica's 1-based position among live replicas ordered by
	// start time (0 = not known yet).
	Rank int `json:"rank"`
	// Licensed is true when this replica is inside the licensed set.
	Licensed bool `json:"licensed"`
	// Refusing is true when this replica has been outside the licensed set
	// for longer than the surge window and refuses traffic.
	Refusing bool `json:"refusing"`
	// OutsideSince / RefuseAt are set while the replica is outside the set.
	OutsideSince *time.Time `json:"outside_since,omitempty"`
	RefuseAt     *time.Time `json:"refuse_at,omitempty"`
	// Message explains the state in plain words ("" when licensed).
	Message string `json:"message,omitempty"`
}

// NewNodeGate builds a gate with the production surge window.
func NewNodeGate(log *slog.Logger) *NodeGate {
	if log == nil {
		log = slog.Default()
	}
	return &NodeGate{log: log, window: NodeSurgeWindow}
}

// Observe records one heartbeat. rank is this replica's 1-based position
// among live replicas ordered by (started_at, id); 0 means it could not be
// determined, which keeps the previous decision. live is the live count and
// limit the licensed node count (0 = unlimited). now is injected so tests can
// drive the surge window.
func (g *NodeGate) Observe(now time.Time, rank, live, limit int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.live, g.limit = live, limit
	if rank > 0 {
		g.rank = rank
	}
	inside := limit <= 0 || (rank > 0 && rank <= limit)
	if rank == 0 && limit > 0 && g.observed {
		// Unknown position: keep the previous decision.
		inside = g.outsideSince.IsZero()
	}
	g.observed = true
	if inside {
		if g.refusing {
			g.log.Info("gateway replica is within the licensed node count again; serving traffic",
				"replicas", live, "licensed_nodes", limit, "position", rank)
		} else if !g.outsideSince.IsZero() {
			g.log.Info("gateway replica joined the licensed node count", "replicas", live, "licensed_nodes", limit, "position", rank)
		}
		g.outsideSince, g.refusing = time.Time{}, false
		return
	}
	if g.outsideSince.IsZero() {
		g.outsideSince = now
		g.log.Info("gateway replica is outside the licensed node count; it keeps serving during the surge allowance",
			"replicas", live, "licensed_nodes", limit, "position", rank, "refuses_at", now.Add(g.window).UTC().Format(time.RFC3339))
	}
	if !g.refusing && now.Sub(g.outsideSince) >= g.window {
		g.refusing = true
		g.log.Warn("gateway replica stopped serving: more replicas than the license covers",
			"replicas", live, "licensed_nodes", limit, "position", rank,
			"hint", "scale down to the licensed node count or install a key with more nodes (https://janusedge.com/portal)")
	}
}

// Refusing reports whether this replica must refuse traffic.
func (g *NodeGate) Refusing() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refusing
}

// Status returns a snapshot.
func (g *NodeGate) Status() NodeStatus {
	if g == nil {
		return NodeStatus{Licensed: true}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := NodeStatus{Limit: g.limit, Live: g.live, Rank: g.rank, Refusing: g.refusing, Licensed: g.outsideSince.IsZero()}
	if !g.outsideSince.IsZero() {
		o, at := g.outsideSince, g.outsideSince.Add(g.window)
		st.OutsideSince, st.RefuseAt = &o, &at
		st.Message = g.messageLocked(at)
	}
	return st
}

// Message is the plain-language reason a refusing replica gives.
func (g *NodeGate) Message() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.messageLocked(g.outsideSince.Add(g.window))
}

func (g *NodeGate) messageLocked(refuseAt time.Time) string {
	nodes := "nodes"
	if g.limit == 1 {
		nodes = "node"
	}
	if g.refusing {
		return fmt.Sprintf("This gateway replica is not serving: %d replicas are running but the license covers %d %s, and this replica started after the licensed ones. Scale down to %d, or install a key with more nodes (https://janusedge.com/portal).",
			g.live, g.limit, nodes, g.limit)
	}
	return fmt.Sprintf("%d replicas are running but the license covers %d %s. This replica started after the licensed ones and stops serving at %s unless a licensed replica leaves (a rolling update finishes) or a key with more nodes is installed.",
		g.live, g.limit, nodes, refuseAt.UTC().Format(time.RFC3339))
}
