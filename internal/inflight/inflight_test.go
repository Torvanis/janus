package inflight

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestGroupWaitsForWorkAndGivesUpInTime(t *testing.T) {
	var g Group
	if err := g.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.Add(2)
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := g.Wait(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waited for nothing: %v", err)
	}
	g.Done()
	done := false
	go func() {
		time.Sleep(20 * time.Millisecond)
		done = true // the race detector sees that Wait comes after this
		g.Done()
	}()
	if err := g.Wait(context.Background()); err != nil || !done {
		t.Fatalf("%v, done %v", err, done)
	}
	defer func() {
		if recover() == nil {
			t.Error("more ended than began, unnoticed")
		}
	}()
	g.Done()
}

// Work begins again and again while others wait. A sync.WaitGroup panics here:
// "WaitGroup is reused before previous Wait has returned".
func TestGroupMayBeWaitedForWhileWorkBegins(t *testing.T) {
	var g Group
	stop := make(chan struct{})
	var workers, waiters sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					g.Add(1)
					g.Done()
				}
			}
		})
	}
	for range 4 {
		waiters.Go(func() {
			for range 5000 {
				if err := g.Wait(context.Background()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	waiters.Wait()
	close(stop)
	workers.Wait()
}
