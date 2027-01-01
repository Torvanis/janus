package auditlog

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

type syslogSink struct {
	mu  sync.Mutex
	got []string
}

func (s *syslogSink) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Contains(strings.Join(s.got, "\n"), id)
}

func startSyslog(t *testing.T, idle time.Duration) (string, *syslogSink) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &syslogSink{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					if idle > 0 {
						_ = c.SetReadDeadline(time.Now().Add(idle))
					}
					var n int
					if _, err := fmt.Fscanf(r, "%d ", &n); err != nil {
						return // idle: the server closes the connection
					}
					b := make([]byte, n)
					if _, err := io.ReadFull(r, b); err != nil {
						return
					}
					s.mu.Lock()
					s.got = append(s.got, string(b))
					s.mu.Unlock()
				}
			}()
		}
	}()
	return l.Addr().String(), s
}

func tcpForwarder(addr string) *Forwarder {
	return New(slog.New(slog.NewTextHandler(io.Discard, nil)), "h", "v", func(context.Context) store.SyslogPolicy {
		return store.SyslogPolicy{Enabled: true, Protocol: "tcp", Address: addr, Format: "rfc5424"}
	})
}

// A syslog server that closes idle connections must not cost a record.
func TestRecordsSurviveAServerThatClosesIdleConnections(t *testing.T) {
	for _, idle := range []time.Duration{0, 200 * time.Millisecond} {
		addr, sink := startSyslog(t, idle)
		f := tcpForwarder(addr)
		ctx, cancel := context.WithCancel(context.Background())
		go f.Run(ctx)
		lost := 0
		for i := 0; i < 6; i++ {
			f.Enqueue(store.AuditEntry{ID: fmt.Sprintf("rec-%d", i), Action: "a"})
			time.Sleep(500 * time.Millisecond)
		}
		for i := 0; i < 6; i++ {
			if !sink.has(fmt.Sprintf("rec-%d", i)) {
				lost++
			}
		}
		st := f.Status()
		cancel()
		t.Logf("server idle timeout %s: lost %d of 6; status sent=%d failed=%d dropped=%d last_error=%q", idle, lost, st.Sent, st.Failed, st.Dropped, st.LastError)
		if idle == 0 && lost != 0 {
			t.Fatal("control failed")
		}
		if idle > 0 && lost > 0 {
			t.Errorf("%d of 6 records lost, counted as sent=%d", lost, st.Sent)
		}
	}
}

// Requests are served, and audited, for a while after Janus is told to stop;
// those records are flushed at the end.
func TestFlushSendsWhatIsQueuedWhileStopping(t *testing.T) {
	addr, sink := startSyslog(t, 0)
	f := tcpForwarder(addr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 200
	for i := 0; i < n; i++ {
		f.Enqueue(store.AuditEntry{ID: fmt.Sprintf("drain-%d;", i), Action: "user_deleted"})
	}
	go f.Run(ctx)
	limit, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	f.Flush(limit)
	if st := f.Status(); st.Sent != n || st.Dropped != 0 {
		t.Fatalf("after the flush: sent=%d dropped=%d, want %d and 0", st.Sent, st.Dropped, n)
	}
	for deadline := time.Now().Add(5 * time.Second); !sink.has(fmt.Sprintf("drain-%d;", n-1)); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the last record never arrived")
		}
	}
}

// A syslog server that is down must not hold up the shutdown, and what could
// not be sent is counted.
func TestFlushIsBoundedAndCountsWhatItLeaves(t *testing.T) {
	f := tcpForwarder("127.0.0.1:1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)
	for i := 0; i < 3; i++ {
		f.Enqueue(store.AuditEntry{ID: fmt.Sprint(i), Action: "a"})
	}
	limit, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	start := time.Now()
	f.Flush(limit)
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("Flush took %s after its limit of 100 ms", el)
	}
	if st := f.Status(); st.Dropped+st.Failed != 3 {
		t.Errorf("dropped=%d failed=%d, want all 3 records accounted for", st.Dropped, st.Failed)
	}
}
