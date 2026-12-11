package main

// Soak and stress tests of the manager over the real embedded cores in SOCKS
// mode, against the loopback environment in stress_env_test.go.
//
// The default run is short (a few cycles, a few hundred connections). The
// long mode is opt-in:
//
//	IRON_LINK_SOAK=1 [IRON_LINK_SOAK_CYCLES=500] [IRON_LINK_STRESS_CONNS=2000] [IRON_LINK_STRESS_SECS=120] \
//	  go test -tags "with_gvisor,with_utls,with_clash_api,with_quic" \
//	  -run 'TestSession(Soak|Stress)' -v -timeout 60m ./cmd/iron-link-daemon/

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
)

// settledBaseline measures once goroutines and descriptors have stopped
// falling for quiet (connections the mock node server half-closes linger
// for a couple of seconds under xray's own idle policy), or after wait.
func settledBaseline(quiet, wait time.Duration) resources {
	deadline := time.Now().Add(wait)
	low := measure()
	lastDrop := time.Now()
	for time.Since(lastDrop) < quiet && time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		cur := measure()
		if cur.goroutines < low.goroutines || cur.fds < low.fds {
			low.goroutines = min(low.goroutines, cur.goroutines)
			low.fds = min(low.fds, cur.fds)
			lastDrop = time.Now()
		}
		low.heap = cur.heap
	}
	return low
}

// openHolds opens n held requests; every one must open.
func openHolds(t *testing.T, c *http.Client, u string, n int) (cancels []context.CancelFunc, dones []<-chan struct{}) {
	t.Helper()
	for i := 0; i < n; i++ {
		cancel, done, err := openHold(c, u, 10*time.Second)
		if err != nil {
			t.Fatalf("held request %d/%d: %v", i+1, n, err)
		}
		cancels = append(cancels, cancel)
		dones = append(dones, done)
	}
	return cancels, dones
}

// burst runs n concurrent fetches (every third one the large body) and fails
// the test on any error.
func burst(t *testing.T, e *stressEnv, c *http.Client, n int, what string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		path, want := "/small", 2
		if i%3 == 0 {
			path, want = "/big", len(e.bigBody)
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := fetch(ctx, c, e.url(path), want); err != nil {
				errs <- fmt.Errorf("%s %s: %w", what, path, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if failed < 5 {
			t.Error(err)
		}
		failed++
	}
	if failed > 0 {
		t.Fatalf("%s: %d of %d requests failed", what, failed, n)
	}
}

// soakCycle is one activate → burst (with held requests) → live switch →
// burst → explicit re-activate → stop round. Every held request must end by
// the stop, and the SOCKS port must be free again afterwards.
func soakCycle(t *testing.T, e *stressEnv, cycle, n int) {
	t.Helper()
	member := goodMembers[cycle%len(goodMembers)]
	next := goodMembers[(cycle+1)%len(goodMembers)]
	c, tr := e.client(10*time.Second, false)
	defer tr.CloseIdleConnections()
	holds := max(2, n/4)

	e.activate(member)
	cancels, dones := openHolds(t, c, e.url("/hold"), holds)
	burst(t, e, c, n, fmt.Sprintf("cycle %d on %s", cycle, member))

	e.switchTo(next)
	more, moreDone := openHolds(t, c, e.url("/hold"), holds)
	cancels, dones = append(cancels, more...), append(dones, moreDone...)
	burst(t, e, c, max(3, n/2), fmt.Sprintf("cycle %d after switch to %s", cycle, next))

	e.activate(next)
	more, moreDone = openHolds(t, c, e.url("/hold"), holds)
	cancels, dones = append(cancels, more...), append(dones, moreDone...)
	burst(t, e, c, 3, fmt.Sprintf("cycle %d after re-activation", cycle))

	e.stop()
	awaitAll(t, "held requests after stop", dones, 10*time.Second)
	for _, cancel := range cancels {
		cancel()
	}
	awaitPortFree(t, e.socksAddr(), 5*time.Second)
}

// TestSessionSoak repeats soakCycle and asserts that goroutines, open
// descriptors (Linux) and the heap return to the level measured after one
// warm-up cycle.
func TestSessionSoak(t *testing.T) {
	if testing.Short() {
		t.Skip("soak: skipped in -short mode")
	}
	cycles, n, bigSize := 6, 12, 1<<20
	if soakMode() {
		cycles, n, bigSize = soakInt("IRON_LINK_SOAK_CYCLES", 200), 48, 4<<20
	}
	e := newStressEnv(t, bigSize)

	soakCycle(t, e, 0, n) // warm-up: one-time initialisation inside the cores
	base := settledBaseline(3*time.Second, 15*time.Second)
	start := time.Now()
	for i := 1; i <= cycles; i++ {
		soakCycle(t, e, i, n)
		if soakMode() && i%25 == 0 {
			t.Logf("cycle %d/%d (%v): %v", i, cycles, time.Since(start).Round(time.Second), measure())
		}
	}
	final := awaitBaseline(t, base, defaultLeakBudget, 15*time.Second)
	t.Logf("%d cycles x %d requests in %v\n  baseline %v\n  final    %v",
		cycles, n, time.Since(start).Round(time.Millisecond), base, final)
}

// TestSessionStress runs one session under hundreds of concurrent
// connections of mixed behaviour while the live node hops between working
// and misbehaving members. It asserts every client finishes in bounded time,
// status stays responsive throughout, the session still carries traffic
// afterwards, stop is prompt with held connections open, and resources
// return to baseline.
func TestSessionStress(t *testing.T) {
	if testing.Short() {
		t.Skip("stress: skipped in -short mode")
	}
	conns, stormFor := 240, 3*time.Second
	if soakMode() {
		conns = soakInt("IRON_LINK_STRESS_CONNS", 1200)
		stormFor = time.Duration(soakInt("IRON_LINK_STRESS_SECS", 60)) * time.Second
	}
	e := newStressEnv(t, 1<<20)

	// Warm-up session: initialise both cores once before the baseline.
	e.activate(nodeXray)
	{
		c, tr := e.client(10*time.Second, false)
		burst(t, e, c, 6, "warm-up xray")
		e.switchTo(nodeNativeSS)
		burst(t, e, c, 6, "warm-up native")
		tr.CloseIdleConnections()
	}
	e.stop()
	base := settledBaseline(3*time.Second, 15*time.Second)

	e.activate(nodeXray)
	const reqTimeout = 2 * time.Second
	c, tr := e.client(reqTimeout, false)

	// Background load on the manager: status polling and node hopping.
	stopBg := make(chan struct{})
	var bg sync.WaitGroup
	var maxStatus atomic.Int64
	var statusCalls, statusBad, switches, switchBad atomic.Int64
	bg.Go(func() {
		for {
			select {
			case <-stopBg:
				return
			default:
			}
			t0 := time.Now()
			resp := e.m.Handle(api.Request{Command: api.CmdStatus})
			d := int64(time.Since(t0))
			for {
				cur := maxStatus.Load()
				if d <= cur || maxStatus.CompareAndSwap(cur, d) {
					break
				}
			}
			statusCalls.Add(1)
			if resp.Status != api.StatusRunning {
				statusBad.Add(1)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	hops := []string{nodeHole, nodeXray, nodeReset, nodeNativeSS, nodeHoleXray, nodeNative, nodeSlow, nodeXray}
	bg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stopBg:
				return
			case <-time.After(40 * time.Millisecond):
			}
			node := hops[i%len(hops)]
			if resp := e.m.Handle(api.Request{Command: api.CmdSwitchNode, Node: &node}); resp.Status != api.StatusSwitched {
				switchBad.Add(1)
			}
			switches.Add(1)
		}
	})

	// The storm: conns concurrent workers repeat their kind of request for
	// stormFor. Kinds: 0 small, 1 large, 2 large aborted by the client,
	// 3 server reset mid-body, 4 held until the storm ends, 5 held until
	// stop (opened once).
	const kinds = 6
	var ok, failed [kinds]atomic.Int64
	stormEnd := make(chan struct{})
	var active, held sync.WaitGroup
	var stopHeldMu sync.Mutex
	var stopHeld []<-chan struct{}
	var stopHeldCancels []context.CancelFunc
	record := func(kind int, err error) {
		if err != nil {
			failed[kind].Add(1)
		} else {
			ok[kind].Add(1)
		}
	}
	stormStart := time.Now()
	storming := func() bool { return time.Since(stormStart) < stormFor }
	for i := 0; i < conns; i++ {
		kind := i % kinds
		switch kind {
		case 0, 1, 3:
			path, want := "/small", 2
			if kind == 1 {
				path, want = "/big", len(e.bigBody)
			} else if kind == 3 {
				path, want = "/reset", len(e.bigBody)
			}
			active.Go(func() {
				for storming() {
					ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
					record(kind, fetch(ctx, c, e.url(path), want))
					cancel()
				}
			})
		case 2:
			active.Go(func() {
				for storming() {
					ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
					req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.url("/big"), nil)
					resp, err := c.Do(req)
					if err == nil {
						_, err = io.ReadFull(resp.Body, make([]byte, 64<<10))
						cancel() // abort mid-transfer
						resp.Body.Close()
					}
					cancel()
					record(kind, err)
				}
			})
		case 4:
			// Re-opened whenever a switch cuts it, until the storm ends.
			held.Go(func() {
				for storming() {
					cancel, done, err := openHold(c, e.url("/hold"), reqTimeout)
					record(kind, err)
					if err != nil {
						continue
					}
					select {
					case <-stormEnd:
					case <-done:
					}
					cancel()
					<-done
				}
			})
		case 5:
			active.Go(func() {
				cancel, done, err := openHold(c, e.url("/hold"), reqTimeout)
				record(kind, err)
				if err != nil {
					return
				}
				stopHeldMu.Lock()
				stopHeld = append(stopHeld, done)
				stopHeldCancels = append(stopHeldCancels, cancel)
				stopHeldMu.Unlock()
			})
		}
	}

	if !waitGroupWithin(&active, stormFor+15*time.Second) {
		t.Fatalf("clients still running 15 s after the storm should have ended\n%s", goroutineDump(20))
	}
	close(stormEnd)
	if !waitGroupWithin(&held, 10*time.Second) {
		t.Fatalf("held clients still running 10 s after the storm ended\n%s", goroutineDump(20))
	}
	stormDur := time.Since(stormStart)
	close(stopBg)
	bg.Wait()

	if d := time.Duration(maxStatus.Load()); d > time.Second {
		t.Errorf("slowest status reply during the storm: %v (want < 1 s)", d)
	}
	if statusBad.Load() > 0 || switchBad.Load() > 0 {
		t.Errorf("during the storm %d/%d status replies were not running, %d/%d switches failed",
			statusBad.Load(), statusCalls.Load(), switchBad.Load(), switches.Load())
	}

	// The session is not wedged: back on a working member it carries
	// traffic normally.
	e.switchTo(nodeXray)
	burst(t, e, c, 6, "after the storm (xray)")
	e.switchTo(nodeNative)
	burst(t, e, c, 6, "after the storm (native)")

	// Stop with held connections still open (survivors of kind 5, plus a
	// fresh set) and the misbehaving endpoints still holding theirs.
	cancels, dones := openHolds(t, c, e.url("/hold"), 8)
	stopHeld, stopHeldCancels = append(stopHeld, dones...), append(stopHeldCancels, cancels...)
	t0 := time.Now()
	e.stop()
	stopDur := time.Since(t0)
	if stopDur > 5*time.Second {
		t.Errorf("stop took %v with held connections open (want < 5 s)", stopDur)
	}
	awaitAll(t, "held requests after stop", stopHeld, 10*time.Second)
	for _, cancel := range stopHeldCancels {
		cancel()
	}
	tr.CloseIdleConnections()
	awaitPortFree(t, e.socksAddr(), 5*time.Second)
	final := awaitBaseline(t, base, defaultLeakBudget, 15*time.Second)

	var summary string
	for k, name := range []string{"small", "large", "aborted", "reset", "held", "held-to-stop"} {
		summary += fmt.Sprintf(" %s=%d/%d", name, ok[k].Load(), ok[k].Load()+failed[k].Load())
	}
	t.Logf("%d workers, storm %v, %d switches, %d status calls (slowest %v), stop %v\n  ok/total:%s\n  baseline %v\n  final    %v",
		conns, stormDur.Round(time.Millisecond), switches.Load(), statusCalls.Load(),
		time.Duration(maxStatus.Load()).Round(time.Microsecond), stopDur.Round(time.Millisecond),
		summary, base, final)
}

// waitGroupWithin reports whether wg finished within d.
func waitGroupWithin(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}
