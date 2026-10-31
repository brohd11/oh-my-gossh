package app

import (
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/brohd11/bubblestack/components"
	"github.com/brohd11/bubblestack/core"
)

type observedReachView struct {
	core.Screen
	alias         string
	notifications int
	observed      Reachability
}

func (v *observedReachView) Update(sh *core.Shared, msg tea.Msg) (core.Screen, core.Action) {
	_, act := v.Screen.Update(sh, msg)
	return v, act
}

func (v *observedReachView) Receive(sh *core.Shared, payload any) core.Action {
	if _, ok := payload.(ReachMsg); ok {
		v.notifications++
		v.observed = Of(sh).Reach(v.alias)
	}
	return v.Screen.(core.Receiver).Receive(sh, payload)
}

func TestOwnedSweepUpdatesCoveredViewsAfterApplyingResults(t *testing.T) {
	c := &Ctx{Hosts: probeHosts(2, "host"), dial: successfulProbe, reach: map[string]Reachability{"host0": Down, "host1": Down}}
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	var root *components.RootListScreen
	var rootView *observedReachView
	r := core.NewRouter(sh, []core.TabEntry{{Title: "Hosts", New: func(sh *core.Shared) core.Screen {
		root = NewHostsScreen(sh).(*components.RootListScreen)
		rootView = &observedReachView{Screen: root, alias: "host1"}
		return rootView
	}}})
	step := func(msg tea.Msg) { m, _ := r.Update(msg); r = m.(core.Router) }
	step(tea.WindowSizeMsg{Width: 90, Height: 25})
	menu := hostMenu(sh, c.Hosts[1]).(*components.PickerScreen)
	menuView := &observedReachView{Screen: menu, alias: "host1"}
	step(core.Push(menuView))
	msg := sweepReachability(sh)() // completed worker result remains queued, unapplied
	if c.Reach("host1") != Down {
		t.Fatal("worker updated visible state before its completion was handled")
	}
	oldRoot := root
	gen := c.sweepGen
	step(core.PropagateAll(core.MsgThemeChanged{}))
	if root == oldRoot || c.sweepGen != gen || c.sweepCancel == nil || r.Top() != menuView {
		t.Fatal("root rebuild or navigation retired app-owned work")
	}
	step(tea.KeyPressMsg{Code: 'D', Text: "D"})
	root.List().SetFilterText("host")
	root.List().Select(1)
	step(msg)
	if rootView.notifications != 1 || menuView.notifications != 1 || rootView.observed != Up || menuView.observed != Up {
		t.Fatal("views must receive one notification after the app applies the batch")
	}
	if root.List().FilterValue() != "host" || !root.Compact() || root.List().SelectedItem().(components.Item).Key != "host1" {
		t.Fatal("marker refresh lost filter, density or selected alias")
	}
	if !strings.Contains(root.List().SelectedItem().(components.Item).Name, Up.Marker()) {
		t.Fatal("root rendered stale reachability")
	}
	last := menu.List().Items()[len(menu.List().Items())-1].(components.Item)
	if !strings.Contains(last.Desc, "port 22 is open") || r.Top() != menuView {
		t.Fatal("covered host menu did not update without navigating")
	}
	rootItems, menuItems := root.List().Items(), menu.List().Items()
	step(msg)
	foreign := &Ctx{Hosts: c.Hosts, dial: successfulProbe}
	t.Cleanup(foreign.cancelSweep)
	step(sweepReachability(core.NewShared(foreign))())
	sweepReachability(sh) // newer run is queued but not executed
	step(msg)
	if rootView.notifications != 1 || menuView.notifications != 1 || &root.List().Items()[0] != &rootItems[0] ||
		&menu.List().Items()[0] != &menuItems[0] || c.sweepCancel == nil {
		t.Fatal("duplicate, foreign or old completion changed views or newer ownership")
	}
}

func TestReloadRefreshesOpenHostMenuAndRemovedAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh.conf")
	writeProbeConfig(t, path, "Host keep\n HostName keep.invalid\nHost changed\n HostName original.invalid\n Port 22\n")
	c := New(nil, path, "test")
	c.dial = successfulProbe
	c.reach["changed"] = Up
	t.Cleanup(c.cancelSweep)
	sh := core.NewShared(c)
	r := core.NewRouter(sh, []core.TabEntry{{Title: "Hosts", New: NewHostsScreen}})
	step := func(msg tea.Msg) { m, _ := r.Update(msg); r = m.(core.Router) }
	root := r.Top().(*components.RootListScreen)
	root.List().SetFilterText("changed")
	h, _ := c.Host("changed")
	menu := hostMenu(sh, h).(*components.PickerScreen)
	step(core.Push(menu))
	old := sweepReachability(sh)()
	writeProbeConfig(t, path, "Host changed\n HostName replacement.invalid\n Port 2222\nHost keep\n HostName keep.invalid\n")
	c.Load(path)
	step(core.PropagateAll(HostsMsg{}))
	last := menu.List().Items()[len(menu.List().Items())-1].(components.Item)
	if !strings.Contains(last.Desc, "not probed") || c.Reach("changed") != Unknown {
		t.Fatal("changed endpoint kept its old marker in the open menu")
	}
	step(old)
	if c.Reach("changed") != Unknown {
		t.Fatal("old queued completion overwrote reloaded state")
	}
	step(sweepReachability(sh)())
	last = menu.List().Items()[len(menu.List().Items())-1].(components.Item)
	if !strings.Contains(last.Desc, "port 2222 is open") || root.List().FilterValue() != "changed" ||
		root.List().SelectedItem().(components.Item).Key != "changed" {
		t.Fatal("accepted result used stale menu metadata or lost the root selection")
	}
	writeProbeConfig(t, path, "Host keep\n HostName keep.invalid\n")
	c.Load(path)
	step(core.PropagateAll(HostsMsg{}))
	if len(menu.List().Items()) != 1 || menu.List().Items()[0].(components.Item).Pick != nil || c.Reach("changed") != Unknown {
		t.Fatal("removed alias retained actions or reachability")
	}
	if root.List().SelectedItem() != nil {
		t.Fatal("a filter with no remaining matches retained a selected host")
	}
}
