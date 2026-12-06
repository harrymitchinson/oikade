package engine

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/testkit"
)

func entry(name, def, external, hold string) control.Entry {
	return control.Entry{Capability: name, Default: []byte(def), External: external, OverrideHold: hold}
}

func (r *rig) status(dev, name string) control.Status {
	for _, s := range r.e.ControlOf(ident.ID{Name: dev}) {
		if s.Capability == name {
			return s
		}
	}
	return control.Status{}
}

// winner returns the winning claim's source and level, or the default.
func winner(s control.Status) string {
	for _, c := range s.Claims {
		if c.Winner {
			return c.Source + " " + c.Level
		}
	}
	return s.Level
}

func TestScenario6WallSwitchOverridesUntilNext(t *testing.T) {
	light := holdRule(t, "hall-motion-light", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: isTrue("hall-motion", capability.Occupied), OffDelay: 5 * time.Minute})
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 19:59 BST"),
		values:  map[string]map[string]any{"hall-motion": {capability.Occupied: false}, "hall-light": {capability.On: false}},
		control: map[string][]control.Entry{"hall-light": {entry(capability.On, "false", control.NameOverride, "Next")}},
	}, light)
	r.expect()
	r.at("2026-10-21 20:00 BST")
	r.change("hall-motion", capability.Occupied, true)
	r.expect(call{"hall-light", capability.On, true})
	if w := winner(r.status("hall-light", capability.On)); w != "Rule/hall-motion-light Normal" {
		t.Errorf("20:00 winner %q", w)
	}

	// A wall switch turns it off at 20:05: an Override claim from the device.
	r.at("2026-10-21 20:05 BST")
	r.change("hall-light", capability.On, false)
	if w := winner(r.status("hall-light", capability.On)); w != "Device Override" {
		t.Errorf("20:05 winner %q", w)
	}
	// Motion clears at 20:10, and the hold ends at 20:15. The override ends with it.
	r.at("2026-10-21 20:10 BST")
	r.change("hall-motion", capability.Occupied, false)
	r.at("2026-10-21 20:15 BST")
	if s := r.status("hall-light", capability.On); len(s.Claims) != 0 || s.Level != control.NameDefault {
		t.Errorf("20:15 status %+v, want the default with no claims", s)
	}
	// The next motion turns it on.
	r.at("2026-10-21 20:20 BST")
	r.change("hall-motion", capability.Occupied, true)
	r.expect(call{"hall-light", capability.On, true}, call{"hall-light", capability.On, true})
}

// Each write says whose it is, for the event log: the rule whose hold or step set it, the rule
// whose claim won, and nobody's when arbitration puts the default back.
func TestAWriteSaysWhichRuleItIsFor(t *testing.T) {
	light := holdRule(t, "hall-motion-light", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: isTrue("hall-motion", capability.Occupied)})
	heater := holdRule(t, "water-heater-night", heaterNight)
	pump := flowRule(t, "pump-run", steps{Timers: []Timer{At{Time: "22:30"}}, Since: local("2026-10-21 12:00 BST"), Do: []Action{Set{Device: "pump", Capability: capability.On, Value: true}}})
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 21:59 BST"),
		values:  map[string]map[string]any{"hall-motion": {capability.Occupied: false}, "hall-light": {capability.On: false}},
		control: map[string][]control.Entry{"hall-light": {entry(capability.On, "false", control.NameOverride, "Next")}},
	}, light, heater, pump)
	r.expect()
	r.at("2026-10-21 22:00 BST")
	r.change("hall-motion", capability.Occupied, true)
	r.change("hall-light", capability.On, true)
	r.change("hall-motion", capability.Occupied, false)
	r.at("2026-10-21 22:30 BST")
	r.expect(
		call{"water-heater", capability.On, true}, call{"hall-light", capability.On, true},
		call{"hall-light", capability.On, false}, call{"pump", capability.On, true},
	)
	want := []string{"Rule/water-heater-night", "Rule/hall-motion-light", "", "Rule/pump-run"}
	if got := r.setter.writers(); !slices.Equal(got, want) {
		t.Fatalf("the writes were for %q, want %q", got, want)
	}
}

func testScenario7BoostEndsAtTheFirstOfForAndNext(t *testing.T, states *storeBackend) {
	t.Helper()
	rail := entry(capability.On, "false", control.NameOverride, "Next")
	rules := func() []*Compiled {
		evening := holdRule(t, "towel-rail-evenings", Hold{Device: "towel-rail", Capability: capability.On, Value: true, Window: &Window{Start: At{Time: "18:00"}, End: At{Time: "21:00"}}})
		boost := flowRule(t, "towel-rail-boost", steps{Timers: []Timer{At{Time: "21:30"}}, Since: local("2026-10-21 12:00 BST"), Do: []Action{Set{Device: "towel-rail", Capability: capability.On, Value: true, For: time.Hour, Until: UntilNext}}})
		return []*Compiled{evening, boost}
	}
	start := func(now string, on bool) *rig {
		return startRigWith(t, rigOptions{
			now: local(now), holds: states.holds(t), controls: states.controls(t),
			values:  map[string]map[string]any{"towel-rail": {capability.On: on}},
			control: map[string][]control.Entry{"towel-rail": {rail}},
		}, rules()...)
	}
	r := start("2026-10-21 17:59 BST", false)
	r.at("2026-10-21 18:00 BST")
	r.at("2026-10-21 21:00 BST")
	r.at("2026-10-21 21:30 BST")
	s := r.status("towel-rail", capability.On)
	if w := winner(s); w != "Rule/towel-rail-boost Normal" || !s.Claims[0].Expires.Equal(local("2026-10-21 22:30 BST")) {
		t.Errorf("21:30 status %+v", s)
	}
	r.at("2026-10-21 21:45 BST")
	r.stop()

	// The boost's claim and expiry survive a restart.
	r = start("2026-10-21 21:45 BST", true)
	r.expect()
	r.at("2026-10-21 22:30 BST")
	r.expect(call{"towel-rail", capability.On, false})
}

func testScenario8LeakClosesTheValveUntilReleased(t *testing.T, states *storeBackend) {
	t.Helper()
	valve := entry(capability.On, "true", control.NameRevert, "")
	shutoff := func() *Compiled {
		return holdRule(t, "leak-shutoff", Hold{Device: "main-valve", Capability: capability.On, Value: false, Priority: PrioritySafety, When: isTrue("leak-sensor", capability.Open), Latch: true})
	}
	reset := flowRule(t, "leak-reset", steps{Timers: []Timer{At{Time: "16:00"}}, Since: local("2026-10-21 12:00 BST"), Do: []Action{Release("leak-shutoff")}})
	start := func(now string, open bool, rules ...*Compiled) *rig {
		return startRigWith(t, rigOptions{
			now: local(now), holds: states.holds(t), controls: states.controls(t),
			values:  map[string]map[string]any{"leak-sensor": {capability.Open: false}, "main-valve": {capability.On: open}},
			control: map[string][]control.Entry{"main-valve": {valve}},
		}, rules...)
	}
	r := start("2026-10-21 13:59 BST", true, shutoff())
	r.expect()
	r.at("2026-10-21 14:00 BST")
	r.change("leak-sensor", capability.Open, true)
	r.expect(call{"main-valve", capability.On, false})
	r.change("main-valve", capability.On, false)

	// The Home app opens it at 14:05, and the engine closes it again.
	r.at("2026-10-21 14:05 BST")
	r.change("main-valve", capability.On, true)
	r.expect(call{"main-valve", capability.On, false}, call{"main-valve", capability.On, false})
	s := r.status("main-valve", capability.On)
	if w := winner(s); w != "Rule/leak-shutoff Safety" || !s.Claims[0].Latched || !s.Claims[len(s.Claims)-1].Reverted {
		t.Errorf("14:05 status %+v", s)
	}
	// It dries at 15:00, and stays closed: it's latched.
	r.at("2026-10-21 15:00 BST")
	r.change("leak-sensor", capability.Open, false)
	r.at("2026-10-21 15:30 BST")
	r.stop()

	// A restart keeps it closed, until the reset at 16:00.
	r = start("2026-10-21 15:30 BST", false, shutoff(), reset)
	r.expect()
	r.at("2026-10-21 16:00 BST")
	r.expect(call{"main-valve", capability.On, true})
}

func TestScenario5LimitsHoldThePumpOn(t *testing.T) {
	pump := entry(capability.On, "false", control.NameOverride, "2h")
	pump.MinimumOn = control.Duration(time.Hour)
	pump.MinimumOff = control.Duration(30 * time.Minute)
	pump.MaximumStartsPerDay = 4
	slot := holdRule(t, "pump-slot", Hold{Device: "pump", Capability: capability.On, Value: true, Window: &Window{Start: At{Time: "22:00"}, End: At{Time: "02:00"}}})
	frost := holdRule(t, "pump-frost", Hold{Device: "pump", Capability: capability.On, Value: true, Priority: PrioritySafety, When: below("workshop-temp", capability.Temperature, 0)})
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-22 01:00 BST"),
		values:  map[string]map[string]any{"pump": {capability.On: true}, "workshop-temp": {capability.Temperature: 5.0}},
		control: map[string][]control.Entry{"pump": {pump}},
	}, slot, frost)
	r.expect()
	// A Home app tap turns it off at 01:40: an Override until 03:40.
	r.at("2026-10-22 01:40 BST")
	r.change("pump", capability.On, false)
	r.at("2026-10-22 02:50 BST")
	r.change("workshop-temp", capability.Temperature, -1.0)
	r.expect(call{"pump", capability.On, true})
	// Frost ends at 03:30. The Override (off) wins, but minimumOn keeps it on until 03:50.
	r.at("2026-10-22 03:30 BST")
	r.change("workshop-temp", capability.Temperature, 1.0)
	r.expect(call{"pump", capability.On, true})
	r.at("2026-10-22 03:49 BST")
	r.expect(call{"pump", capability.On, true})
	r.at("2026-10-22 03:50 BST")
	r.expect(call{"pump", capability.On, true}, call{"pump", capability.On, false})
}

func TestEndlessSetsSkipArbitratedDevices(t *testing.T) {
	rail := entry(capability.On, "false", control.NameOverride, "1h")
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 12:00 BST"),
		values:  map[string]map[string]any{"towel-rail": {capability.On: false}},
		control: map[string][]control.Entry{"towel-rail": {rail}},
	})
	metas := map[ident.ID]hub.Meta{
		{Name: "towel-rail"}:  {Instance: z2m, Control: []control.Entry{rail}},
		{Name: "hall-motion"}: {Instance: z2m},
		{Name: "bath-rail"}:   {Instance: z2m, Room: "bathroom", Control: []control.Entry{rail}},
		{Name: "bath-fan"}:    {Instance: z2m, Room: "bathroom"},
	}
	r.store.SetDevices(z2m, metas)
	for dev := range metas {
		r.store.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On, capability.Occupied}})
	}
	// Let the bath rail's default write land before the run, so it's the rail's first below.
	r.settle()
	c := flowRule(t, "bathroom-on", steps{Changes: []Change{{Device: "hall-motion", Capability: capability.Occupied}}, Do: []Action{Set{Room: "bathroom", Capability: capability.On, Value: true}, Set{Device: "towel-rail", Capability: capability.On, Value: true}, Set{Room: "bathroom", Capability: capability.On, Value: true, For: 10 * time.Minute}}})
	r.e.Load(c)
	r.change("hall-motion", capability.Occupied, true)
	r.wrote(4, "the run")
	r.settle()
	// The bath rail gets its default when it's discovered with no value. Then the endless sets
	// write the fan and skip both rails, each an error for the flow, and the timed one claims the
	// bath rail. The claim's write and the fan's go separately, in either order.
	r.expectEach(call{"bath-rail", capability.On, false}, call{"bath-fan", capability.On, true},
		call{"bath-fan", capability.On, true}, call{"bath-rail", capability.On, true})
	for _, want := range []string{"left out bath-rail (arbitrates on", "towel-rail on is arbitrated"} {
		if !r.logs.Has("Failed step of flow run", want) {
			t.Errorf("no failed step %q in the log", want)
		}
	}
}

// A room's Set leaves a member to its own decision when that has no line for the rule, as the scene
// list's room writes do, rather than make a claim its arbiter refuses, or, with no end, fail the
// step for want of one. The steps succeed.
func TestARoomsClaimSkipsAMemberWhoseDecisionDoesntRankIt(t *testing.T) {
	rail := entry(capability.On, "false", control.NameOverride, "1h")
	rail.Lines = []string{control.SourceRule + "bath-rail/on/morning", control.LineOverride}
	r := startRigWith(t, rigOptions{now: local("2026-10-21 12:00 BST")})
	metas := map[ident.ID]hub.Meta{
		{Name: "hall-motion"}: {Instance: z2m},
		{Name: "bath-rail"}:   {Instance: z2m, Room: "bathroom", Control: []control.Entry{rail}},
		{Name: "bath-fan"}:    {Instance: z2m, Room: "bathroom"},
	}
	r.store.SetDevices(z2m, metas)
	for dev := range metas {
		r.store.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On, capability.Occupied}})
	}
	r.settle()
	c := flowRule(t, "bathroom-on", steps{
		Changes: []Change{{Device: "hall-motion", Capability: capability.Occupied}},
		Do: []Action{
			Set{Room: "bathroom", Capability: capability.On, Value: true},
			Set{Room: "bathroom", Capability: capability.On, Value: true, For: 10 * time.Minute},
		},
	})
	r.e.Load(c)
	r.change("hall-motion", capability.Occupied, true)
	r.wrote(3, "the run")
	r.expect(call{"bath-rail", capability.On, false}, call{"bath-fan", capability.On, true}, call{"bath-fan", capability.On, true})
	if r.logs.Has("Failed to claim") || r.logs.Has("Failed step of flow run") {
		t.Error("the rail's decision refused the claim")
	}
	if !r.logs.Has("Skipped Room members", "bath-rail (its decision on on has no line for the rule)") {
		t.Error("the skipped rail isn't logged")
	}
}

// wrote waits for the engine to have made n writes, and for them to have finished.
func (r *rig) wrote(n int, what string) {
	r.t.Helper()
	r.eventually(what, func() bool { return len(r.setter.got()) >= n })
	r.settle()
	if got := r.setter.got(); len(got) != n {
		r.t.Fatalf("%s: calls = %v, want %d", what, got, n)
	}
}

func (r *rig) eventually(what string, cond func() bool) {
	r.t.Helper()
	testkit.Eventually(r.t, what, cond)
}

// gate holds every Set until it's opened.
type gate struct {
	*fakeSetter
	open chan struct{}
}

func (g *gate) Set(ctx context.Context, dev ident.ID, writes ...driver.Write) error {
	<-g.open
	return g.fakeSetter.Set(ctx, dev, writes...)
}

var railEntry = entry(capability.On, "false", control.NameOverride, "1h")

func railRig(t *testing.T, rules ...*Compiled) *rig {
	t.Helper()
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 12:00 BST"),
		values:  map[string]map[string]any{"towel-rail": {capability.On: false}},
		control: map[string][]control.Entry{"towel-rail": {railEntry}},
	})
	// Loaded once the rail's first report is in, so every run takes it before a hold's write
	// starts. TestAReportQueuedBeforeAWriteIsntAnOverride takes it after.
	for _, c := range rules {
		r.e.Load(c)
	}
	r.settle()
	return r
}

var railHold = Hold{Device: "towel-rail", Capability: capability.On, Value: true, Window: &Window{Start: At{Time: "00:00"}, End: At{Time: "00:00"}}}

func (r *rig) setControl(entries ...control.Entry) {
	metas := map[ident.ID]hub.Meta{}
	for name := range holdDevices {
		metas[ident.ID{Name: name}] = hub.Meta{Instance: z2m}
	}
	metas[ident.ID{Name: "towel-rail"}] = hub.Meta{Instance: z2m, Control: entries}
	r.store.SetDevices(z2m, metas)
}

func TestEditingControlDuringAWriteKeepsWriting(t *testing.T) {
	r := railRig(t)
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	c := holdRule(t, "rail", railHold)
	r.e.Load(c)
	r.eventually("the write to start", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[ident.ID{Name: "towel-rail"}][capability.On]
		return ar != nil && ar.writing
	})
	edited := railEntry
	edited.MinimumOff = control.Duration(time.Minute)
	r.setControl(edited)
	r.eventually("the edit to reach the arbiter", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[ident.ID{Name: "towel-rail"}][capability.On]
		return ar != nil && ar.spec.MinimumOff == edited.MinimumOff
	})
	close(g.open)
	r.settle()
	r.expect(call{"towel-rail", capability.On, true})
	// The arbiter still writes: removing the hold turns the rail back to its default.
	r.e.Remove(c.Key)
	r.settle()
	r.expect(call{"towel-rail", capability.On, true}, call{"towel-rail", capability.On, false})
}

// A claim that ends while its write is under way is followed by the default's write, which is
// nobody's: it doesn't take the name of the rule whose write it waited for.
func TestAWriteDecidedDuringAnotherIsntThatOnes(t *testing.T) {
	r := railRig(t)
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	// A failure before the write is let through mustn't leave the engine waiting for it.
	open := sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	c := holdRule(t, "rail", railHold)
	r.e.Load(c)
	// writing says the write is under way, and whether another decision waits for it.
	writing := func() (under, another bool) {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[ident.ID{Name: "towel-rail"}][capability.On]
		return ar != nil && ar.writing, ar != nil && ar.pending
	}
	r.eventually("the write to start", func() bool { under, _ := writing(); return under })
	r.e.Remove(c.Key)
	if under, another := writing(); !under || !another {
		t.Fatalf("writing %t with another decision waiting %t, want the claim to end during the write", under, another)
	}
	open()
	r.settle()
	r.expect(call{"towel-rail", capability.On, true}, call{"towel-rail", capability.On, false})
	if got, want := r.setter.writers(), []string{"Rule/rail", ""}; !slices.Equal(got, want) {
		t.Fatalf("the writes were for %q, want %q", got, want)
	}
}

func TestAReportDuringAWriteIsLookedAtAgain(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	// A wall switch turns it off two seconds after the write: too soon to tell from a stale report.
	r.clock.Step(2 * time.Second)
	r.change("towel-rail", capability.On, false)
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Fatalf("winner %q straight after", w)
	}
	r.at("2026-10-21 12:01 BST")
	if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
		t.Errorf("winner %q once the write settled, want the device's override", w)
	}
}

// A device that reports no value for a decided capability hasn't changed it: that's no override,
// and its next report counts against what was written.
func TestNoValueIsNotAnOverride(t *testing.T) {
	light := holdRule(t, "hall-motion-light", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: isTrue("hall-motion", capability.Occupied)})
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"hall-motion": {capability.Occupied: true}, "hall-light": {capability.On: false}},
		control: map[string][]control.Entry{"hall-light": {entry(capability.On, "false", control.NameOverride, "Next")}},
	}, light)
	r.expect(call{"hall-light", capability.On, true})
	r.at("2026-10-21 20:01 BST")
	r.change("hall-light", capability.On, true)
	r.at("2026-10-21 20:05 BST")
	r.change("hall-light", capability.On, nil)
	if w := winner(r.status("hall-light", capability.On)); w != "Rule/hall-motion-light Normal" {
		t.Errorf("after no value, winner %q", w)
	}
	r.change("hall-light", capability.On, true)
	r.change("hall-light", capability.On, false)
	if w := winner(r.status("hall-light", capability.On)); w != "Device Override" {
		t.Errorf("after a wall switch, winner %q", w)
	}
	r.expect(call{"hall-light", capability.On, true})
}

func TestAWriteLostWithItsDriverIsNotAnOverride(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	dev := ident.ID{Name: "towel-rail"}
	snap, _ := r.store.Get(dev)
	r.clock.Step(2 * time.Second)
	r.e.DriverReturned(snap.Instance)
	// The new process reports what the old one never changed, which the store already holds.
	r.e.Discovered(dev, driver.Info{})
	r.wrote(2, "the write again")
	r.at("2026-10-21 12:01 BST")
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

func TestAWriteItsDeviceNeverTookIsMadeAgainWhenItsBack(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	dev := ident.ID{Name: "towel-rail"}
	r.clock.Step(time.Minute)
	r.store.Availability(dev, false)
	r.at("2026-10-21 13:00 BST")
	r.expect(call{"towel-rail", capability.On, true})
	r.store.Availability(dev, true)
	r.wrote(2, "the write again")
	r.change("towel-rail", capability.On, true)
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

func TestAWriteLostWhileItsDeviceWasAwayIsntMadeOnceItsNotWanted(t *testing.T) {
	short := Hold{Device: "towel-rail", Capability: capability.On, Value: true, Window: &Window{Start: At{Time: "12:00"}, End: At{Time: "12:30"}}}
	r := railRig(t, holdRule(t, "rail", short))
	r.expect(call{"towel-rail", capability.On, true})
	r.clock.Step(time.Minute)
	r.store.Availability(ident.ID{Name: "towel-rail"}, false)
	r.at("2026-10-21 12:45 BST")
	r.store.Availability(ident.ID{Name: "towel-rail"}, true)
	r.settle()
	// It never went on, so the default it's back to needs no write.
	r.expect(call{"towel-rail", capability.On, true})
}

func TestADeviceThatsAwayIsWrittenWhenItsBack(t *testing.T) {
	later := Hold{Device: "towel-rail", Capability: capability.On, Value: true, Window: &Window{Start: At{Time: "12:30"}, End: At{Time: "14:00"}}}
	r := railRig(t, holdRule(t, "rail", later))
	r.expect()
	dev := ident.ID{Name: "towel-rail"}
	r.store.Availability(dev, false)
	r.at("2026-10-21 12:45 BST")
	r.expect()
	r.store.Availability(dev, true)
	r.wrote(1, "the write once it's back")
	r.change("towel-rail", capability.On, true)
	// It took it, so its staying in reach changes nothing.
	r.store.Availability(dev, true)
	r.at("2026-10-21 12:50 BST")
	r.expect(call{"towel-rail", capability.On, true})
	// A hold that ends while it's away is written when it's back.
	r.store.Availability(dev, false)
	r.at("2026-10-21 14:15 BST")
	r.expect(call{"towel-rail", capability.On, true})
	r.store.Availability(dev, true)
	r.wrote(2, "the end of the hold once it's back")
	r.expect(call{"towel-rail", capability.On, true}, call{"towel-rail", capability.On, false})
}

func TestAWriteThatFinishesOnceItsDeviceHasGoneIsLost(t *testing.T) {
	r := railRig(t)
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	open := sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	dev := ident.ID{Name: "towel-rail"}
	r.e.Load(holdRule(t, "rail", railHold))
	r.eventually("the write to start", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[dev][capability.On]
		return ar != nil && ar.writing
	})
	r.store.Availability(dev, false)
	open()
	r.wrote(1, "the write under way")
	r.store.Availability(dev, true)
	r.wrote(2, "the write again")
}

func TestAWriteUnderWayWhileItsDeviceDropsOutIsMadeAgain(t *testing.T) {
	r := railRig(t)
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	open := sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	dev := ident.ID{Name: "towel-rail"}
	r.e.Load(holdRule(t, "rail", railHold))
	r.eventually("the write to start", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[dev][capability.On]
		return ar != nil && ar.writing
	})
	r.store.Availability(dev, false)
	r.store.Availability(dev, true)
	open()
	r.wrote(2, "the write again")
}

func TestAFailedWriteIsTriedAgainThoughItsDeviceWentMeanwhile(t *testing.T) {
	r := railRig(t)
	r.failing("towel-rail")
	r.e.Load(holdRule(t, "rail", railHold))
	r.wrote(1, "the write that fails")
	dev := ident.ID{Name: "towel-rail"}
	r.store.Availability(dev, false)
	r.e.ControlChanged(dev)
	r.settle()
	r.failing()
	r.clock.Step(10 * time.Second)
	r.store.Availability(dev, true)
	r.settle()
	r.at("2026-10-21 12:01 BST")
	r.wrote(2, "the write again at its retry")
}

// A device that reports its old value while a write is under way, and goes offline before it's
// done, may never have taken it: the write is made again when it's back. Once the write is done,
// the same report is a wall switch's, as below.
func TestAnOldValueWhileAWriteIsUnderWayIsntAnOverride(t *testing.T) {
	r := railRig(t)
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	// A failure before the gate opens mustn't leave the write waiting for ever.
	open := sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	r.e.Load(holdRule(t, "rail", railHold))
	dev := ident.ID{Name: "towel-rail"}
	r.eventually("the write to start", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		ar := r.e.arbs[dev][capability.On]
		return ar != nil && ar.writing
	})
	// The write, held at the gate, is all that's busy once the report is taken.
	quiet := func() bool { return r.e.busy.Load() == 1 }
	r.eventually("only the write under way", quiet)
	r.store.Changed(driver.Update{Device: dev, Capability: capability.On, Value: false})
	r.eventually("the report taken", quiet)
	r.store.Availability(dev, false)
	open()
	r.settle()
	r.at("2026-10-21 12:01 BST")
	r.expect(call{"towel-rail", capability.On, true})
	r.store.Availability(dev, true)
	r.wrote(2, "the write again")
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

// A report queued before a write starts is the device before it, though it's handled once the
// write is done: the device going before it reports the write loses the write, which is made again
// when it's back, rather than leaving the report as an Override (OIK-406).
func TestAReportQueuedBeforeAWriteIsntAnOverride(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 12:00 BST"),
		values:  map[string]map[string]any{"towel-rail": {capability.On: false}},
		control: map[string][]control.Entry{"towel-rail": {railEntry}},
		stopped: true,
	})
	dev := ident.ID{Name: "towel-rail"}
	claim := control.Claim{Source: ruleSource("rail"), Level: control.Normal, Value: 1, Expires: r.clock.Now().Add(time.Hour)}
	if _, err := r.e.Claim(t.Context(), dev, capability.On, claim); err != nil {
		t.Fatal(err)
	}
	r.eventually("the write to be done", func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		return r.e.arbs[dev][capability.On].unconfirmed
	})
	// Run takes the rail's first report only now.
	r.start()
	r.settle()
	r.store.Availability(dev, false)
	r.at("2026-10-21 12:01 BST")
	r.expect(call{"towel-rail", capability.On, true})
	r.store.Availability(dev, true)
	r.wrote(2, "the write again")
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

// radiatorTurnedUp has the study radiator turned up from 18 to 21 just before a rule's write of 20
// starts, and Run take that report while the write is held until open.
func radiatorTurnedUp(t *testing.T) (r *rig, open func()) {
	t.Helper()
	r = startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"study-radiator": {capability.Setpoint: 18.0}},
		control: map[string][]control.Entry{"study-radiator": {entry(capability.Setpoint, "18", control.NameOverride, "1h")}},
		stopped: true,
	})
	dev := ident.ID{Name: "study-radiator"}
	claim := func(v float64) {
		t.Helper()
		c := control.Claim{Source: ruleSource("study"), Level: control.Normal, Value: v, Expires: r.clock.Now().Add(time.Hour)}
		if _, err := r.e.Claim(t.Context(), dev, capability.Setpoint, c); err != nil {
			t.Fatal(err)
		}
	}
	// The arbiter knows 18 before the radiator is turned up.
	claim(18)
	r.store.Changed(driver.Update{Device: dev, Capability: capability.Setpoint, Value: 21.0})
	g := &gate{fakeSetter: r.setter, open: make(chan struct{})}
	r.e.Setter = g
	open = sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	claim(20)
	r.start()
	r.eventually("the reports taken", func() bool { return r.e.busy.Load() == 1 })
	return r, open
}

// A report queued before a write starts, and handled while the write is under way, is news only
// if the write fails. So a radiator that goes before it reports the write is written again when
// it's back.
func TestAReportQueuedBeforeAWriteUnderWayIsntAnOverride(t *testing.T) {
	r, open := radiatorTurnedUp(t)
	open()
	r.settle()
	r.store.Availability(ident.ID{Name: "study-radiator"}, false)
	r.at("2026-10-21 20:01 BST")
	r.expect(call{"study-radiator", capability.Setpoint, 20.0})
	r.store.Availability(ident.ID{Name: "study-radiator"}, true)
	r.wrote(2, "the write again")
	if w := winner(r.status("study-radiator", capability.Setpoint)); w != "Rule/study Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

func TestAReportQueuedBeforeAWriteThatFailsIsAnOverride(t *testing.T) {
	r, open := radiatorTurnedUp(t)
	r.failing("study-radiator")
	open()
	r.settle()
	if w := winner(r.status("study-radiator", capability.Setpoint)); w != "Device Override" {
		t.Errorf("winner %q, want the turn to 21", w)
	}
}

func TestAWallSwitchJustBeforeItsDeviceGoesIsStillAnOverride(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	r.clock.Step(2 * time.Second)
	r.change("towel-rail", capability.On, false)
	dev := ident.ID{Name: "towel-rail"}
	r.store.Availability(dev, false)
	r.at("2026-10-21 12:01 BST")
	r.store.Availability(dev, true)
	r.settle()
	r.expect(call{"towel-rail", capability.On, true})
	if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
		t.Errorf("winner %q, want the wall switch's override", w)
	}
}

func TestAReportAfterALostWriteIsNotAnOverride(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.change("towel-rail", capability.On, true)
	r.at("2026-10-21 12:01 BST")
	dev := ident.ID{Name: "towel-rail"}
	claim := control.Claim{Source: "Rule/leak", Level: control.Safety, Value: 0, Expires: r.clock.Now().Add(time.Hour)}
	if _, err := r.e.Claim(t.Context(), dev, capability.On, claim); err != nil {
		t.Fatal(err)
	}
	r.wrote(2, "the Safety write")
	if _, err := r.e.ReleaseClaim(t.Context(), dev, capability.On, claim.Source); err != nil {
		t.Fatal(err)
	}
	r.wrote(3, "the rule's write")
	snap, _ := r.store.Get(dev)
	r.e.DriverReturned(snap.Instance)
	// The rule wrote on: a new process says it's off, which is news to the store.
	r.change("towel-rail", capability.On, false)
	r.at("2026-10-21 12:02 BST")
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q, want the rule's claim to stand", w)
	}
}

func TestAWriteThatFailedIsTriedAgainWhenItsDeviceReports(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	dev := ident.ID{Name: "towel-rail"}
	r.failing("towel-rail")
	claim := control.Claim{Source: "Rule/leak", Level: control.Safety, Value: 0, Expires: r.clock.Now().Add(time.Hour)}
	if _, err := r.e.Claim(t.Context(), dev, capability.On, claim); err != nil {
		t.Fatal(err)
	}
	r.wrote(2, "the write that fails")
	r.failing()
	r.e.Discovered(dev, driver.Info{})
	r.wrote(3, "the write again, with no time passing")
}

// A cloud plugin reports a device it hasn't found yet, as it logs in: a write waits for it to
// find the device, and goes once, rather than failing (OIK-399).
func TestAWriteWaitsForItsDriverToFindTheDevice(t *testing.T) {
	r := railRig(t)
	dev := ident.ID{Name: "towel-rail"}
	r.store.Discovered(dev, driver.Info{Error: "not seen yet"})
	claim := control.Claim{Source: "Rule/boost", Level: control.Normal, Value: 1, Expires: r.clock.Now().Add(time.Hour)}
	if _, err := r.e.Claim(t.Context(), dev, capability.On, claim); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect()
	r.store.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On}})
	r.wrote(1, "the write once the rail is found")
	r.expect(call{"towel-rail", capability.On, true})
}

// A driver's new process is yet to report its devices, though the store keeps the rest of what its
// last one said: a write waits for the new one to find the device, rather than failing (OIK-399).
func TestAWriteWaitsForADriversNewProcessToFindTheDevice(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	r.change("towel-rail", capability.On, true)
	dev := ident.ID{Name: "towel-rail"}
	snap, _ := r.store.Get(dev)
	r.store.Availability(dev, false)
	r.store.Unfound(snap.Instance)
	r.e.DriverReturned(snap.Instance)
	// The new process says the rail is online before it has reported it, and the host tells your
	// process about the rail again, from what the store has.
	r.store.Availability(dev, true)
	snap, _ = r.store.Get(dev)
	r.store.Discovered(dev, snap.Info)
	claim := control.Claim{Source: "Rule/leak", Level: control.Safety, Value: 0, Expires: r.clock.Now().Add(time.Hour)}
	if _, err := r.e.Claim(t.Context(), dev, capability.On, claim); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect(call{"towel-rail", capability.On, true})
	r.store.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On}})
	r.wrote(2, "the write once the new process reports the rail")
	r.expect(call{"towel-rail", capability.On, true}, call{"towel-rail", capability.On, false})
}

func TestEditingAHoldsPriorityClaimsAgain(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	safety := railHold
	safety.Priority, safety.Generation = PrioritySafety, 2
	r.e.Load(holdRule(t, "rail", safety))
	r.settle()
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Safety" {
		t.Errorf("winner %q, want the hold at Safety", w)
	}
}

func TestADeviceThatLeavesKeepsItsClaims(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	controls := r.e.Controls
	r.store.SetDevices(z2m, map[ident.ID]hub.Meta{})
	r.settle() // the saver too: it mustn't delete the state
	if _, ok := controls.Get(ident.ID{Name: "towel-rail"}); !ok {
		t.Fatal("a device that left the store lost its saved state")
	}
	r.setControl(railEntry)
	r.store.Discovered(ident.ID{Name: "towel-rail"}, driver.Info{Found: true, Capabilities: []string{capability.On}})
	r.settle()
	if w := winner(r.status("towel-rail", capability.On)); w != "Rule/rail Normal" {
		t.Errorf("winner %q after it came back", w)
	}
}

func TestAForgottenDeviceLeavesNoClaims(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	dev := ident.ID{Name: "towel-rail"}
	r.store.SetDevices(z2m, map[ident.ID]hub.Meta{})
	r.settle()
	if err := r.e.ForgetDevice(t.Context(), dev); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if _, ok := r.e.Controls.Get(dev); ok {
		t.Fatal("its saved claims stayed for the next device of that name")
	}
}

// matter announces a Matter write, as the host's Matter bridge does before writing the device.
func (r *rig) matter(dev, c string, v any) {
	r.e.MatterWrote(ident.ID{Name: dev}, c, v)
}

func TestAMatterWriteThatFailedLeavesTheDevicesReportItsOwn(t *testing.T) {
	r := railRig(t)
	r.matter("towel-rail", capability.On, true)
	r.e.ForgetMatterWrite(ident.ID{Name: "towel-rail"}, capability.On)
	r.clock.Step(2 * time.Second)
	r.change("towel-rail", capability.On, true)
	if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
		t.Errorf("winner %q, want the device's own", w)
	}
}

// A failed oikade set forgets its own write, not a Matter one made since, which is still on its
// way.
func TestAFailedCommandLeavesAMatterWriteMadeSince(t *testing.T) {
	r := railRig(t)
	dev := ident.ID{Name: "towel-rail"}
	r.e.CommandWrote(dev, capability.On, true)
	r.matter("towel-rail", capability.On, true)
	r.e.ForgetCommandWrite(dev, capability.On)
	r.clock.Step(2 * time.Second)
	r.change("towel-rail", capability.On, true)
	if w := winner(r.status("towel-rail", capability.On)); w != "Matter Override" {
		t.Errorf("winner %q, want Matter's", w)
	}
}

func TestAMatterWriteIsAnOverrideFromMatter(t *testing.T) {
	r := railRig(t)
	r.matter("towel-rail", capability.On, true)
	r.clock.Step(2 * time.Second)
	r.change("towel-rail", capability.On, true)
	s := r.status("towel-rail", capability.On)
	if w := winner(s); w != "Matter Override" || !s.Claims[0].Expires.Equal(local("2026-10-21 13:00 BST").Add(2*time.Second)) {
		t.Errorf("status %+v, want a Matter override for an hour", s)
	}
	r.expect()
	// The write is used up: a wall switch afterwards is the device's.
	r.at("2026-10-21 12:10 BST")
	r.change("towel-rail", capability.On, false)
	r.change("towel-rail", capability.On, true)
	if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
		t.Errorf("winner %q after a wall switch, want the device's", w)
	}
}

func TestAMatterWriteDuringARuntimeWriteIsFromMatter(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	// The Home app turns it off two seconds after the engine's write. The report is held back
	// until the write settles, and still matches.
	r.clock.Step(2 * time.Second)
	r.matter("towel-rail", capability.On, false)
	r.change("towel-rail", capability.On, false)
	r.clock.Step(capability.DefaultSettle)
	r.settle()
	if w := winner(r.status("towel-rail", capability.On)); w != "Matter Override" {
		t.Errorf("winner %q once the write settled, want Matter's override", w)
	}
}

func TestChangesThatDontMatchAMatterWriteAreTheDevices(t *testing.T) {
	for name, tc := range map[string]struct {
		device   string
		from, to bool
		after    time.Duration
	}{
		// The rail was already on, and a wall switch turns it off.
		"another value":  {"towel-rail", true, false, time.Second},
		"too late":       {"towel-rail", false, true, capability.DefaultSettle + bridgeSlack},
		"another device": {"fan", false, true, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			r := startRigWith(t, rigOptions{
				now:    local("2026-10-21 12:00 BST"),
				values: map[string]map[string]any{"towel-rail": {capability.On: tc.from}},
				// Its default is what it starts as, so the engine doesn't write it.
				control: map[string][]control.Entry{"towel-rail": {
					entry(capability.On, fmt.Sprint(tc.from), control.NameOverride, "1h"),
				}},
			})
			r.expect()
			r.matter(tc.device, capability.On, true)
			r.clock.Step(tc.after)
			r.change("towel-rail", capability.On, tc.to)
			if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
				t.Errorf("winner %q, want the device's override", w)
			}
		})
	}
}

func TestAnOverrideExpiresWithNoRules(t *testing.T) {
	r := railRig(t)
	r.change("towel-rail", capability.On, true)
	r.at("2026-10-21 12:59 BST")
	r.expect()
	r.at("2026-10-21 13:00 BST")
	r.expect(call{"towel-rail", capability.On, false})
}

func TestAMatterDimmerWriteMatchesTheRoundedLevel(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:    local("2026-10-21 20:00 BST"),
		values: map[string]map[string]any{"hall-light": {capability.Brightness: 0.0}},
		control: map[string][]control.Entry{"hall-light": {
			entry(capability.Brightness, "0", control.NameOverride, "1h"),
		}},
	})
	// The Home app's slider passes 10 on its way to 40. The dimmer reports 10.2 as it ramps, which is
	// it catching up, then 40.2, as Zigbee2MQTT rounds 40 to 102 of 254.
	r.matter("hall-light", capability.Brightness, 40.0)
	r.change("hall-light", capability.Brightness, 10.2)
	if w := winner(r.status("hall-light", capability.Brightness)); w != control.NameDefault {
		t.Errorf("winner %q on the way, want nobody's yet", w)
	}
	r.change("hall-light", capability.Brightness, 40.2)
	if w := winner(r.status("hall-light", capability.Brightness)); w != "Matter Override" {
		t.Errorf("winner %q at 40.2, want Matter's", w)
	}
	r.expect()
}

func TestAMatterWriteThatChangesNothingIsForgotten(t *testing.T) {
	r := railRig(t, holdRule(t, "rail", railHold))
	r.expect(call{"towel-rail", capability.On, true})
	r.change("towel-rail", capability.On, true)
	// The Home app turns on a rail that's already on: no change will come.
	r.at("2026-10-21 12:01 BST")
	r.matter("towel-rail", capability.On, true)
	// A wall switch turns it off, and on again, soon after.
	r.clock.Step(time.Second)
	r.change("towel-rail", capability.On, false)
	r.change("towel-rail", capability.On, true)
	if w := winner(r.status("towel-rail", capability.On)); w != "Device Override" {
		t.Errorf("winner %q, want the device's", w)
	}
}

// A flow firing all day says once which Room members it leaves out, and again when that changes.
func TestSkippedRoomMembersAreLoggedOnChange(t *testing.T) {
	logs := testkit.Logs(t)
	e := &Engine{Log: logs.Logger}
	key := ident.ID{Name: "bathroom-on"}
	e.reportSkipped(key, []string{"rail", "towel", "rail"})
	e.reportSkipped(key, []string{"towel", "rail"})
	if n := len(logs.Lines()); n != 1 {
		t.Fatalf("logged %d times, want once", n)
	}
	e.reportSkipped(key, nil)
	e.reportSkipped(key, []string{"rail"})
	if n := len(logs.Lines()); n != 2 {
		t.Errorf("logged %d times, want twice", n)
	}
}

// A flow's room set limited to lights leaves the fridge plug in the same room alone, and says so.
// A set on one device can't take types, and a hold can't be limited to a sensor's type.
func TestARoomRuleLimitedToTypesLeavesOtherTypesAlone(t *testing.T) {
	r := startRigWith(t, rigOptions{now: local("2026-10-21 22:00 BST")})
	lights := []devicetype.Type{devicetype.OnOffLight, devicetype.DimmableLight}
	metas := map[ident.ID]hub.Meta{
		{Name: "hall-motion"}:   {Instance: z2m},
		{Name: "floor-lamp"}:    {Instance: z2m, Room: "living-room", DeviceTypes: []devicetype.Type{devicetype.DimmableLight}},
		{Name: "ceiling-light"}: {Instance: z2m, Room: "living-room", DeviceTypes: []devicetype.Type{devicetype.OnOffLight}},
		{Name: "fridge-plug"}:   {Instance: z2m, Room: "living-room", DeviceTypes: []devicetype.Type{devicetype.OnOffPlugInUnit}},
	}
	r.store.SetDevices(z2m, metas)
	for dev := range metas {
		r.store.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On, capability.Occupied}})
	}
	c := flowRule(t, "living-room-off", steps{
		Changes: []Change{{Device: "hall-motion", Capability: capability.Occupied}},
		Do:      []Action{Set{Room: "living-room", DeviceTypes: lights, Capability: capability.On, Value: false}},
	})
	r.e.Load(c)
	r.change("hall-motion", capability.Occupied, true)
	r.wrote(2, "the run")
	r.settle()
	r.expect(call{"ceiling-light", capability.On, false}, call{"floor-lamp", capability.On, false})
	if !r.logs.Has("Skipped Room members", "fridge-plug (OnOffPlugInUnit") {
		t.Error("no log of the skipped fridge plug")
	}

	// Leaving out what the set's types leave out is what it was written to do, so the run succeeds.
	r.eventually("the run to succeed", func() bool {
		return r.e.metrics.runs.Counter("flow/living-room-off", ResultSucceeded).Get() == 1
	})

	if _, err := (Set{Device: "fridge-plug", DeviceTypes: lights, Capability: capability.On, Value: false}).action(); err == nil {
		t.Error("device types on a device, not a room, compiled")
	}
	if _, err := NewHold(ident.ID{Name: "bad"}, Hold{
		Room: "living-room", DeviceTypes: []devicetype.Type{devicetype.OccupancySensor}, Capability: capability.On, Value: true,
		Window: &Window{Start: At{Time: "20:00"}, End: At{Time: "23:00"}},
	}); err == nil {
		t.Error("a hold limited to a sensor type compiled")
	}
}

// A plug retyped out of a typed hold while the hold holds it loses the hold's claim when the hold
// ends, rather than keeping it for good.
func TestATypedHoldLetsGoOfAMemberRetypedOutOfIt(t *testing.T) {
	plug := entry(capability.On, "false", control.NameOverride, "1h")
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 12:00 BST"),
		values:  map[string]map[string]any{"porch-plug": {capability.On: false}, "porch-door": {capability.Open: false}},
		control: map[string][]control.Entry{"porch-plug": {plug}},
	})
	plugs := []devicetype.Type{devicetype.OnOffPlugInUnit}
	metas := func(types ...devicetype.Type) map[ident.ID]hub.Meta {
		return map[ident.ID]hub.Meta{
			{Name: "porch-door"}: {Instance: z2m},
			{Name: "porch-plug"}: {Instance: z2m, Room: "porch", Control: []control.Entry{plug}, DeviceTypes: types},
		}
	}
	r.store.SetDevices(z2m, metas(plugs...))
	r.store.Discovered(ident.ID{Name: "porch-door"}, driver.Info{Found: true, Capabilities: []string{capability.Open}})
	r.store.Discovered(ident.ID{Name: "porch-plug"}, driver.Info{Found: true, Capabilities: []string{capability.On}})
	r.settle()
	r.e.Load(holdRule(t, "porch-plugs", Hold{
		Room: "porch", DeviceTypes: plugs, Capability: capability.On, Value: true, Priority: PrioritySafety,
		When: isTrue("porch-door", capability.Open),
	}))
	r.change("porch-door", capability.Open, true)
	r.eventually("the claim", func() bool { return winner(r.status("porch-plug", capability.On)) == "Rule/porch-plugs Safety" })

	r.store.SetDevices(z2m, metas(devicetype.OnOffLight))
	r.change("porch-door", capability.Open, false)
	r.eventually("the claim to go", func() bool {
		return !slices.ContainsFunc(r.status("porch-plug", capability.On).Claims, func(c control.ClaimStatus) bool {
			return c.Source == "Rule/porch-plugs"
		})
	})
}

// blindRig is a blind at 0, fully open, whose Control returns it to 70.
func blindRig(t *testing.T, rules ...*Compiled) *rig {
	t.Helper()
	return startRigWith(t, rigOptions{
		now:    local("2026-10-21 12:00 BST"),
		values: map[string]map[string]any{"bay-blind": {capability.Position: 0.0}},
		control: map[string][]control.Entry{"bay-blind": {
			entry(capability.Position, "70", control.NameOverride, "1h"),
		}},
	}, rules...)
}

// travel reports the blind on its way, every 29 s, so four reports all land inside position's
// 2-minute settle and none on its deadline, where the settle's timer would race the report.
func (r *rig) travel(positions ...float64) {
	r.t.Helper()
	for _, p := range positions {
		r.clock.Step(29 * time.Second)
		r.change("bay-blind", capability.Position, p)
	}
}

// At the settle's deadline the write has settled: a blind still short of the write then is an
// Override where it stopped, and its report on the deadline is an Override too, not the write.
func TestABlindsReportOnTheSettleDeadlineIsAnOverride(t *testing.T) {
	r := blindRig(t)
	r.expect(call{"bay-blind", capability.Position, 70.0})
	r.travel(20, 40, 60)
	r.clock.Step(2*time.Minute - 3*29*time.Second)
	r.settle()
	s := r.status("bay-blind", capability.Position)
	if w := winner(s); w != "Device Override" || string(s.Value) != "60" {
		t.Errorf("winner %q at %v on the deadline, want the device's override at 60", w, s.Value)
	}
	r.change("bay-blind", capability.Position, 70.0)
	s = r.status("bay-blind", capability.Position)
	if w := winner(s); w != "Device Override" || string(s.Value) != "70" {
		t.Errorf("winner %q at %v after its report on the deadline, want the device's override at 70", w, s.Value)
	}
	r.expect(call{"bay-blind", capability.Position, 70.0})
}

// A blind takes a while to get there, and what it reports on the way is the write, not a person.
func TestABlindTravellingIsntAnOverride(t *testing.T) {
	r := blindRig(t)
	r.expect(call{"bay-blind", capability.Position, 70.0})
	r.travel(20, 40, 60, 70)
	r.clock.Step(2 * time.Minute)
	r.settle()
	if w := winner(r.status("bay-blind", capability.Position)); w != control.NameDefault {
		t.Errorf("winner %q after the blind travelled, want its default", w)
	}
	r.expect(call{"bay-blind", capability.Position, 70.0})
}

// A blind that stops partway, as when somebody stops it, is an Override where it stopped once the
// write has settled.
func TestABlindThatStopsPartwayIsAnOverride(t *testing.T) {
	r := blindRig(t)
	r.expect(call{"bay-blind", capability.Position, 70.0})
	r.travel(45)
	if w := winner(r.status("bay-blind", capability.Position)); w != control.NameDefault {
		t.Errorf("winner %q while the write settles, want its default", w)
	}
	r.clock.Step(2 * time.Minute)
	r.settle()
	s := r.status("bay-blind", capability.Position)
	if w := winner(s); w != "Device Override" || string(s.Value) != "45" {
		t.Errorf("winner %q at %v once the write settled, want the device's override at 45", w, s.Value)
	}
	r.expect(call{"bay-blind", capability.Position, 70.0})
}

// Under a Safety claim, a blind on its way doesn't make the engine write it again.
func TestASafetyClaimDoesntRewriteATravellingBlind(t *testing.T) {
	shut := Hold{Device: "bay-blind", Capability: capability.Position, Value: 100, Priority: PrioritySafety,
		Window: &Window{Start: At{Time: "00:00"}, End: At{Time: "00:00"}}}
	r := blindRig(t, holdRule(t, "storm", shut))
	// The Control's default is written as the engine starts, and the hold's claim straight after.
	wrote := []call{{"bay-blind", capability.Position, 70.0}, {"bay-blind", capability.Position, 100.0}}
	r.expect(wrote...)
	r.travel(30, 60, 90, 100)
	r.clock.Step(2 * time.Minute)
	r.settle()
	r.expect(wrote...)
	if w := winner(r.status("bay-blind", capability.Position)); w != "Rule/storm Safety" {
		t.Errorf("winner %q, want the Safety hold", w)
	}
}

// A blind set from the Home app travels too, and what it reports on the way isn't a person.
func TestABlindTravellingAfterAMatterWriteIsntAnOverride(t *testing.T) {
	r := blindRig(t)
	r.expect(call{"bay-blind", capability.Position, 70.0})
	r.travel(70)
	r.clock.Step(5 * time.Minute)
	r.matter("bay-blind", capability.Position, 20.0)
	r.travel(50, 30)
	if w := winner(r.status("bay-blind", capability.Position)); w != control.NameDefault {
		t.Errorf("winner %q while the blind travels, want nobody's yet", w)
	}
	r.travel(20)
	if w := winner(r.status("bay-blind", capability.Position)); w != "Matter Override" {
		t.Errorf("winner %q once it's there, want Matter's", w)
	}
}

// A driver that rounds reports a rule's write back a little off, as Zigbee2MQTT turns 33 into 84
// of 254 and back into 33.1. That report is the write, whether it comes while the write settles or
// after.
func TestARoundedReportOfAWriteIsntAnOverride(t *testing.T) {
	for name, wait := range map[string]time.Duration{
		"while it settles": 0,
		"after it settles": capability.SettleOf(capability.Brightness) + time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			r := startRigWith(t, rigOptions{
				now:    local("2026-10-21 20:00 BST"),
				values: map[string]map[string]any{"hall-light": {capability.Brightness: 0.0}},
				control: map[string][]control.Entry{"hall-light": {
					entry(capability.Brightness, "33", control.NameOverride, "1h"),
				}},
			})
			r.expect(call{"hall-light", capability.Brightness, 33.0})
			r.clock.Step(wait)
			r.change("hall-light", capability.Brightness, 33.1)
			r.clock.Step(capability.SettleOf(capability.Brightness) + time.Second)
			r.settle()
			if w := winner(r.status("hall-light", capability.Brightness)); w != control.NameDefault {
				t.Errorf("winner %q after a report of 33.1, want the default", w)
			}
			r.expect(call{"hall-light", capability.Brightness, 33.0})
		})
	}
}

// A setpoint's step is 0.5 °C, so a radiator turned up by one is somebody, not the write's
// rounding.
func TestASetpointTurnedUpAStepIsAnOverride(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:    local("2026-10-21 20:00 BST"),
		values: map[string]map[string]any{"study-radiator": {capability.Setpoint: 16.0}},
		control: map[string][]control.Entry{"study-radiator": {
			entry(capability.Setpoint, "20", control.NameOverride, "1h"),
		}},
	})
	r.expect(call{"study-radiator", capability.Setpoint, 20.0})
	r.clock.Step(capability.SettleOf(capability.Setpoint) + time.Second)
	r.change("study-radiator", capability.Setpoint, 20.5)
	if w := winner(r.status("study-radiator", capability.Setpoint)); w != "Device Override" {
		t.Errorf("winner %q after a turn to 20.5, want the device's", w)
	}
}
