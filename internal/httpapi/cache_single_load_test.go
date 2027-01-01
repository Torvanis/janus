package httpapi

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// When an entry expires under load, one request reloads it and the others
// use the result.
func TestExpiredConfigEntryIsLoadedOnce(t *testing.T) {
	c := &configCache{}
	var loads atomic.Int32
	entered, release := make(chan struct{}, 50), make(chan struct{})
	load := func() (int, error) {
		loads.Add(1)
		entered <- struct{}{}
		<-release
		return 7, nil
	}
	var wg sync.WaitGroup
	read := func() {
		defer wg.Done()
		if v, err := cachedRead(c, "k", load); v != 7 || err != nil {
			t.Errorf("read %d %v", v, err)
		}
	}
	wg.Add(1)
	go read()
	<-entered
	wg.Add(49)
	for range 49 {
		go read()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := loads.Load(); n != 1 {
		t.Errorf("50 requests loaded the entry %d times", n)
	}
}

// A reader never waits long for another request's load, and after a change
// does not take a value read before it.
func TestConfigReadersDoNotDependOnAnotherLoad(t *testing.T) {
	c := &configCache{}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cachedRead(c, "k", func() (int, error) { close(entered); <-release; return 1, nil })
	}()
	<-entered
	began := time.Now()
	if v, _ := cachedRead(c, "k", func() (int, error) { return 2, nil }); v != 2 || time.Since(began) > 5*time.Second {
		t.Errorf("read %d after %v while another load hangs", v, time.Since(began))
	}
	c.invalidate()
	began = time.Now()
	if v, _ := cachedRead(c, "k", func() (int, error) { return 3, nil }); v != 3 || time.Since(began) >= configLoadWait {
		t.Errorf("after the change: %d, waited %v for the load that began before it", v, time.Since(began))
	}
	close(release)
	<-done
}
