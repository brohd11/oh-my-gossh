package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brohd11/bubblestack/core"
	"github.com/brohd11/oh-my-gossh/internal/sshcfg"
)

type probeConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *probeConn) Close() error { c.closed.Add(1); return nil }

type dialReply struct {
	conn net.Conn
	err  error
}

type dialAttempt struct {
	ctx     context.Context
	address string
	reply   chan dialReply
	once    sync.Once
}

func (a *dialAttempt) finish(reply dialReply) { a.once.Do(func() { a.reply <- reply }) }

type probeDialer struct {
	started      chan *dialAttempt
	ignoreCancel bool
	active, peak atomic.Int32
	calls        atomic.Int32
	mu           sync.Mutex
	attempts     []*dialAttempt
	closed       bool
}

func newProbeDialer(t *testing.T, ignoreCancel bool) *probeDialer {
	t.Helper()
	d := &probeDialer{started: make(chan *dialAttempt, 128), ignoreCancel: ignoreCancel}
	t.Cleanup(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.closed = true
		for _, a := range d.attempts {
			a.finish(dialReply{err: context.Canceled})
		}
	})
	return d
}

func (d *probeDialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	d.calls.Add(1)
	active := d.active.Add(1)
	defer d.active.Add(-1)
	for peak := d.peak.Load(); active > peak; peak = d.peak.Load() {
		if d.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	a := &dialAttempt{ctx: ctx, address: address, reply: make(chan dialReply, 1)}
	d.mu.Lock()
	d.attempts = append(d.attempts, a)
	if d.closed {
		a.finish(dialReply{err: context.Canceled})
	}
	d.mu.Unlock()
	d.started <- a
	if d.ignoreCancel {
		r := <-a.reply
		return r.conn, r.err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-a.reply:
		return r.conn, r.err
	}
}

func awaitProbe[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("probe operation did not reach the expected channel boundary")
		var zero T
		return zero
	}
}

func runProbeCmd(cmd tea.Cmd) <-chan tea.Msg {
	result := make(chan tea.Msg, 1)
	go func() { result <- cmd() }()
	return result
}

func probeHosts(n int, prefix string) []sshcfg.Host {
	hosts := make([]sshcfg.Host, n)
	for i := range hosts {
		hosts[i] = sshcfg.Host{Alias: fmt.Sprintf("%s%d", prefix, i), HostName: fmt.Sprintf("%s%d.invalid", prefix, i), Port: "22"}
	}
	return hosts
}

func sweepPayload(t *testing.T, msg tea.Msg) sweepDoneMsg {
	t.Helper()
	var done sweepDoneMsg
	count := 0
	core.DrainBroadcasts(core.Action{Msg: msg}, func(payload any) core.Action {
		var ok bool
		done, ok = payload.(sweepDoneMsg)
		if !ok {
			t.Fatalf("worker returned %T", payload)
		}
		count++
		return core.Action{}
	})
	if count != 1 {
		t.Fatalf("worker emitted %d completions, want one", count)
	}
	return done
}

func TestSweepBoundsWorkersAndAppliesOneBatch(t *testing.T) {
	d := newProbeDialer(t, false)
	c := &Ctx{Hosts: probeHosts(40, "host"), dial: d.dial}
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	result := runProbeCmd(sweepReachability(sh))
	first := make([]*dialAttempt, maxConcurrentProbes)
	for i := range first {
		first[i] = awaitProbe(t, d.started)
		deadline, ok := first[i].ctx.Deadline()
		if !ok || time.Until(deadline) > dialTimeout {
			t.Fatal("active probes must have a two-second deadline")
		}
	}
	select {
	case <-d.started:
		t.Fatal("more than eight connections started without a permit being released")
	default:
	}
	var conns []*probeConn
	finish := func(a *dialAttempt) {
		conn := &probeConn{}
		conns = append(conns, conn)
		a.finish(dialReply{conn: conn})
	}
	for _, a := range first {
		finish(a)
	}
	for range len(c.Hosts) - len(first) {
		finish(awaitProbe(t, d.started))
	}
	done := sweepPayload(t, awaitProbe(t, result))
	if d.calls.Load() != 40 || d.peak.Load() != maxConcurrentProbes || d.active.Load() != 0 || len(c.probeSlots) != 0 {
		t.Fatalf("unbounded or unreleased probes: calls=%d peak=%d active=%d", d.calls.Load(), d.peak.Load(), d.active.Load())
	}
	if len(c.reach) != 0 {
		t.Fatal("worker mutated UI state before message delivery")
	}
	updates := 0
	core.DrainBroadcasts(c.Receive(sh, done), func(payload any) core.Action {
		if _, ok := payload.(ReachMsg); !ok {
			t.Fatalf("app broadcast %T", payload)
		}
		updates++
		return core.Action{}
	})
	if updates != 1 || len(c.reach) != 40 || c.sweepCancel != nil {
		t.Fatal("current batch was not applied and announced exactly once")
	}
	for _, h := range c.Hosts {
		if c.Reach(h.Alias) != Up {
			t.Fatal("missing accepted host result")
		}
	}
	for _, conn := range conns {
		if conn.closed.Load() != 1 {
			t.Fatal("successful connection was not closed exactly once")
		}
	}
}

func TestSweepLimitIsSharedWithRetiredDials(t *testing.T) {
	d := newProbeDialer(t, true) // deliberately delay returning after context cancellation
	c := &Ctx{Hosts: probeHosts(16, "old"), dial: d.dial}
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	oldResult := runProbeCmd(sweepReachability(sh))
	old := make([]*dialAttempt, maxConcurrentProbes)
	for i := range old {
		old[i] = awaitProbe(t, d.started)
	}
	slots := c.probeSlots
	c.Hosts = probeHosts(16, "new")
	newResult := runProbeCmd(sweepReachability(sh))
	if c.probeSlots != slots || cap(slots) != maxConcurrentProbes {
		t.Fatal("restarting a sweep replaced its shared limiter")
	}
	for _, a := range old {
		awaitProbe(t, a.ctx.Done())
	}
	// Keep seven old connections held while the entire new sweep uses the one
	// available slot. Retiring runs must still count against the global limit.
	old[0].finish(dialReply{conn: &probeConn{}})
	for range len(c.Hosts) {
		a := awaitProbe(t, d.started)
		if len(a.address) < 3 || a.address[:3] != "new" {
			t.Fatalf("cancelled sweep started queued work: %s", a.address)
		}
		a.finish(dialReply{conn: &probeConn{}})
	}
	sweepPayload(t, awaitProbe(t, newResult))
	if d.peak.Load() > maxConcurrentProbes || d.calls.Load() != 24 {
		t.Fatalf("sweeps exceeded the shared bound: peak=%d calls=%d", d.peak.Load(), d.calls.Load())
	}
	for _, a := range old[1:] {
		a.finish(dialReply{conn: &probeConn{}})
	}
	if msg := awaitProbe(t, oldResult); msg != nil {
		t.Fatal("cancelled sweep published a terminal result")
	}
	if d.active.Load() != 0 || len(slots) != 0 {
		t.Fatal("retired workers or permits remained after completion")
	}
}

func TestProbeCancellationAndTimeout(t *testing.T) {
	h := probeHosts(1, "host")[0]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := probe(ctx, h, func(context.Context, string, string) (net.Conn, error) {
		t.Error("pre-cancelled probe dialled")
		return nil, nil
	}); r != Unknown {
		t.Fatal("cancelled work must not be recorded as Down")
	}
	conn := &probeConn{}
	ctx, cancel = context.WithCancel(context.Background())
	if r := probe(ctx, h, func(context.Context, string, string) (net.Conn, error) {
		cancel()
		return conn, nil
	}); r != Unknown || conn.closed.Load() != 1 {
		t.Fatal("a connection arriving during cancellation must close without publishing Up")
	}
	if r := probe(context.Background(), h, func(ctx context.Context, network, address string) (net.Conn, error) {
		if _, ok := ctx.Deadline(); !ok || network != "tcp" || address != "host0.invalid:22" {
			t.Error("probe did not pass the endpoint and deadline to the dialer")
		}
		return nil, context.DeadlineExceeded
	}); r != Down {
		t.Fatal("a host timeout must be Down, not cancellation")
	}
	if r := probe(context.Background(), h, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}); r != Down {
		t.Fatal("connection failure must be Down")
	}
}

func TestCancelledWaitForProbePermit(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan Reachability, 1)
	go func() {
		result <- limitedProbe(ctx, probeHosts(1, "host")[0], func(context.Context, string, string) (net.Conn, error) {
			t.Error("cancelled waiter obtained a dial")
			return nil, nil
		}, slots)
	}()
	cancel()
	if r := awaitProbe(t, result); r != Unknown || len(slots) != 1 {
		t.Fatal("cancelled waiter dialled or consumed another worker's permit")
	}
}
