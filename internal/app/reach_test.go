package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/brohd11/bubblestack/core"
)

func writeProbeConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigReloadReconcilesReachability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh.conf")
	writeProbeConfig(t, path, "Host keep\n HostName keep.invalid\nHost changed\n HostName old.invalid\nHost removed\n HostName removed.invalid\n")
	c := New(nil, path, "test")
	c.reach = map[string]Reachability{"keep": Up, "changed": Down, "removed": Up}
	writeProbeConfig(t, path, "Host keep\n HostName keep.invalid\n User newuser\nHost changed\n HostName new.invalid\n Port 2222\n")
	c.Load(path)
	if c.Reach("keep") != Up || c.Reach("changed") != Unknown || c.Reach("removed") != Unknown || len(c.reach) != 1 {
		t.Fatalf("reload retained stale endpoint results: %+v", c.reach)
	}
}

func successfulProbe(context.Context, string, string) (net.Conn, error) { return &probeConn{}, nil }

func applySweep(t *testing.T, c *Ctx, done sweepDoneMsg) int {
	t.Helper()
	count := 0
	core.DrainBroadcasts(c.Receive(core.NewShared(c), done), func(payload any) core.Action {
		if _, ok := payload.(ReachMsg); !ok {
			t.Fatalf("unexpected notification: %T", payload)
		}
		count++
		return core.Action{}
	})
	return count
}

func TestSweepCompletionOwnership(t *testing.T) {
	c := &Ctx{Hosts: probeHosts(1, "host"), dial: successfulProbe, reach: map[string]Reachability{"host0": Down}}
	t.Cleanup(c.cancelSweep)
	first := sweepPayload(t, sweepReachability(core.NewShared(c))())
	foreign := &Ctx{Hosts: c.Hosts, dial: successfulProbe}
	t.Cleanup(foreign.cancelSweep)
	other := sweepPayload(t, sweepReachability(core.NewShared(foreign))())
	if other.gen != first.gen {
		t.Fatal("fixture must exercise two owners with the same generation")
	}
	for _, rejected := range []sweepDoneMsg{{results: first.results}, other} {
		if applySweep(t, c, rejected) != 0 || c.Reach("host0") != Down || c.sweepCancel == nil {
			t.Fatal("unowned or foreign completion changed results or released ownership")
		}
	}
	if applySweep(t, c, first) != 1 || c.Reach("host0") != Up || c.sweepCancel != nil {
		t.Fatal("matching completion was not applied exactly once")
	}
	if applySweep(t, c, first) != 0 {
		t.Fatal("duplicate completion refreshed views")
	}
	c.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	secondCmd := sweepReachability(core.NewShared(c))
	if applySweep(t, c, first) != 0 || c.Reach("host0") != Up || c.sweepCancel == nil {
		t.Fatal("old completion replaced a newer pending run or its last known marker")
	}
	second := sweepPayload(t, secondCmd())
	if applySweep(t, c, second) != 1 || c.Reach("host0") != Down {
		t.Fatal("new completion did not replace the old result")
	}
	c.cancelSweep()
	if applySweep(t, c, second) != 0 {
		t.Fatal("cancelled generation refreshed views")
	}
}

func TestSupersededQueuedCommandAndHostSnapshot(t *testing.T) {
	var calls atomic.Int32
	address := make(chan string, 2)
	c := &Ctx{Hosts: probeHosts(1, "first")}
	c.Hosts = append(c.Hosts, c.Hosts[0])
	c.Hosts[1].HostName = "duplicate.invalid"
	c.dial = func(_ context.Context, _, target string) (net.Conn, error) {
		calls.Add(1)
		address <- target
		return &probeConn{}, nil
	}
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	old := sweepReachability(sh)
	current := sweepReachability(sh)
	if msg := old(); msg != nil || calls.Load() != 0 {
		t.Fatal("superseded queued command performed work")
	}
	c.Hosts[0].HostName = "edited.invalid"
	done := sweepPayload(t, current())
	if calls.Load() != 1 || awaitProbe(t, address) != "first0.invalid:22" || done.results["first0"] != Up {
		t.Fatal("sweep did not snapshot first-match aliases on the UI thread")
	}
}

func TestSweepCleanupCancelsDialsAndRetiresQueuedWork(t *testing.T) {
	d := newProbeDialer(t, false)
	c := &Ctx{Hosts: probeHosts(30, "host"), dial: d.dial}
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	result := runProbeCmd(sweepReachability(sh))
	for range maxConcurrentProbes {
		awaitProbe(t, d.started)
	}
	c.cancelSweep() // the cleanup Run defers on every exit path
	if msg := awaitProbe(t, result); msg != nil || d.calls.Load() != maxConcurrentProbes || d.active.Load() != 0 || len(c.probeSlots) != 0 {
		t.Fatal("cleanup left probes running, started queued targets, or published results")
	}
	queued := sweepReachability(sh)
	c.cancelSweep()
	if msg := queued(); msg != nil || d.calls.Load() != maxConcurrentProbes {
		t.Fatal("a command queued before shutdown still performed work")
	}
}

func TestEmptyConfigRetiresSweepAndClearsMarkers(t *testing.T) {
	c := &Ctx{Hosts: probeHosts(1, "host"), dial: successfulProbe, reach: map[string]Reachability{"host0": Up}}
	t.Cleanup(c.cancelSweep)
	queued := sweepReachability(core.NewShared(c))
	c.Load(filepath.Join(t.TempDir(), "missing.conf"))
	if c.LoadErr != nil || len(c.Hosts) != 0 || len(c.reach) != 0 || c.sweepCancel != nil {
		t.Fatal("empty config did not retire the previous hosts and sweep")
	}
	if queued() != nil || sweepReachability(core.NewShared(c)) != nil {
		t.Fatal("empty host list scheduled probes or retained a queued sweep")
	}
}

func TestConfigFailureRetainsSweepAndMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh.conf")
	writeProbeConfig(t, path, "Host host0\n HostName host0.invalid\n")
	c := New(nil, path, "test")
	c.dial = successfulProbe
	c.reach["host0"] = Down
	t.Cleanup(c.cancelSweep)
	cmd := sweepReachability(core.NewShared(c))
	gen := c.sweepGen
	c.Load(t.TempDir()) // reading a directory is an error, unlike a missing config
	if c.LoadErr == nil || c.sweepGen != gen || c.sweepCancel == nil || len(c.Hosts) != 1 || c.Reach("host0") != Down {
		t.Fatal("failed reload changed the last usable hosts, markers or sweep")
	}
	if applySweep(t, c, sweepPayload(t, cmd())) != 1 || c.Reach("host0") != Up {
		t.Fatal("failed reload invalidated a valid probe of the previous host list")
	}
}

func TestReloadInvalidatesQueuedCompletionForChangedEndpoint(t *testing.T) {
	for _, change := range []string{"hostname", "port"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ssh.conf")
			writeProbeConfig(t, path, "Host host0\n HostName original.invalid\n Port 22\n")
			c := New(nil, path, "test")
			c.dial = successfulProbe
			t.Cleanup(c.cancelSweep)
			done := sweepPayload(t, sweepReachability(core.NewShared(c))())
			applySweep(t, c, done)
			old := sweepPayload(t, sweepReachability(core.NewShared(c))())
			updated := "Host host0\n HostName original.invalid\n Port 2222\n"
			if change == "hostname" {
				updated = "Host host0\n HostName changed.invalid\n Port 22\n"
			}
			writeProbeConfig(t, path, updated)
			c.Load(path)
			if c.Reach("host0") != Unknown || applySweep(t, c, old) != 0 || c.Reach("host0") != Unknown {
				t.Fatal("old endpoint result survived or overwrote the changed endpoint")
			}
		})
	}
}
