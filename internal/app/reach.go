package app

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/brohd11/goutil/strutil"
	"github.com/brohd11/oh-my-gossh/internal/sshcfg"

	tea "charm.land/bubbletea/v2"
	"github.com/brohd11/bubblestack/core"
)

// Reachability is a host's last probe result.
type Reachability int

const (
	Unknown Reachability = iota // no result for this endpoint yet
	Up                          // the ssh port accepted a connection
	Down                        // the dial failed or timed out
)

// Marker is the glyph appended to a host's list row. Unknown renders as nothing rather
// than a placeholder, so rows don't visibly churn while the first sweep lands.
func (r Reachability) Marker() string {
	switch r {
	case Up:
		return " ●"
	case Down:
		return " ○"
	}
	return ""
}

// dialTimeout bounds a single probe.
const dialTimeout = 2 * time.Second

// Shared across generations, including retired sweeps whose dial has not returned.
const maxConcurrentProbes = 8

type dialFunc func(context.Context, string, string) (net.Conn, error)

// probe reports whether a host's ssh port accepts a TCP connection (sshd up, not just ICMP).
func probe(ctx context.Context, h sshcfg.Host, dial dialFunc) Reachability {
	if ctx.Err() != nil {
		return Unknown
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	probeCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := dial(probeCtx, "tcp", net.JoinHostPort(h.HostName, h.Port))
	if conn != nil {
		conn.Close()
	}
	if ctx.Err() != nil {
		return Unknown
	}
	if err != nil || conn == nil || probeCtx.Err() != nil {
		return Down
	}
	return Up
}

func limitedProbe(ctx context.Context, h sshcfg.Host, dial dialFunc, slots chan struct{}) Reachability {
	select {
	case <-ctx.Done():
		return Unknown
	case slots <- struct{}{}:
	}
	defer func() { <-slots }()
	// A cancelled context and a free slot can both be ready in the select above.
	if ctx.Err() != nil {
		return Unknown
	}
	return probe(ctx, h, dial)
}

// hostSnapshot copies one target per alias, matching Ctx.Host's first-match rule.
func hostSnapshot(hosts []sshcfg.Host) []sshcfg.Host {
	seen := make(map[string]bool, len(hosts))
	snapshot := make([]sshcfg.Host, 0, len(hosts))
	for _, h := range hosts {
		if !seen[h.Alias] {
			seen[h.Alias] = true
			snapshot = append(snapshot, h)
		}
	}
	return snapshot
}

type sweepDoneMsg struct {
	owner   *Ctx
	gen     uint64
	results map[string]Reachability
}

// cancelSweep retires queued results as well as asking running dials to stop.
// It runs on the UI thread, including successful config loads and app shutdown.
func (c *Ctx) cancelSweep() {
	if c.sweepCancel != nil {
		c.sweepCancel()
		c.sweepCancel = nil
	}
	c.sweepGen++
}

// sweepReachability claims ownership before returning its worker command. Workers
// use snapshots and local results only; the UI applies a matching batch once.
func sweepReachability(sh *core.Shared) tea.Cmd {
	c := Of(sh)
	c.cancelSweep()
	hosts := hostSnapshot(c.Hosts)
	if len(hosts) == 0 {
		return nil
	}
	if c.probeSlots == nil {
		c.probeSlots = make(chan struct{}, maxConcurrentProbes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.sweepCancel = cancel
	gen, slots, dial := c.sweepGen, c.probeSlots, c.dial
	return func() tea.Msg {
		defer cancel()
		if ctx.Err() != nil {
			return nil
		}
		values := make([]Reachability, len(hosts))
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range min(maxConcurrentProbes, len(hosts)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					values[i] = limitedProbe(ctx, hosts[i], dial, slots)
				}
			}()
		}
	feed:
		for i := range hosts {
			select {
			case <-ctx.Done():
				break feed
			case jobs <- i:
			}
		}
		close(jobs)
		wg.Wait()
		if ctx.Err() != nil {
			return nil
		}
		results := make(map[string]Reachability, len(hosts))
		for i, h := range hosts {
			results[h.Alias] = values[i]
		}
		return core.PropagateAll(sweepDoneMsg{owner: c, gen: gen, results: results}).Msg
	}
}

// ReachMsg notifies views after the app has applied a current sweep's results.
type ReachMsg struct{}

// HostsMsg is the broadcast raised when the config is reloaded, so the list rebuilds
// from the new host set.
type HostsMsg struct{}

// refreshAction is the global Refresh key: reload the ssh config, rebuild the rows from
// it immediately, and kick off a fresh sweep whose result broadcasts again when it lands.
func refreshAction(sh *core.Shared, configPath string) core.Action {
	c := Of(sh)
	c.Load(configPath)
	if c.LoadErr != nil {
		return core.SetStatusAndLog("config: " + c.LoadErr.Error())
	}
	return core.Seq(
		core.SetStatus("reloaded "+strutil.Count(len(c.Hosts), "host")+" from "+c.ConfigPath),
		core.PropagateAll(HostsMsg{}),
		core.Async(sweepReachability(sh)),
	)
}
