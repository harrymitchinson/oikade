// Package simhome runs a home in one process, with no host and no hardware, on a clock it moves
// itself. It's the real engine, with the real arbiters and planner, which is what oikade dev and the
// oikadetest package are made of.
package simhome

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/clock"
	"oikade.dev/internal/control"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/flow"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/sun"
)

// settleTimeout is how long the engine has to catch up with one move of the clock, unless
// Options.SettleTimeout says otherwise.
const settleTimeout = 10 * time.Second

// settleRecheck is how often settle checks the engine without being told it may be idle, in case
// something makes it idle without telling MaybeIdle. Tests set it to an hour.
var settleRecheck = time.Millisecond

// instance is the driver instance simulated devices belong to.
var instance = driver.InstanceKey{Driver: driver.Simulated, Name: "home"}

// Home is a home to run. Compile runs again at each restart, as a new process would.
type Home struct {
	Compile func() ([]*engine.Compiled, map[string]*flow.Flow, error)
	Control []wire.DeviceControl
	// Site is where sunrise and sunset are worked out for. Nil means they never happen.
	Site *sun.Site
	// Averages are the rolling averages the home's conditions read, kept across a restart.
	Averages func() []engine.Average
	// Signals are the home's signals, whose states are kept across a restart.
	Signals []engine.Signal
	// Inventory is the devices the home declares, which Declared simulates.
	Inventory []wire.DeviceDeclaration
}

// Device is a simulated device.
type Device struct {
	Hardware, Room string
	Capabilities   []string
	// DeviceTypes are what it is, which a room write can be limited to.
	DeviceTypes []devicetype.Type
	Values      map[string]any
	// Offline is a device whose driver can't reach it as the home starts.
	Offline bool
}

// Write is something your automations wrote to a device.
type Write struct {
	Time       time.Time `json:"time"`
	Device     string    `json:"device"`
	Capability string    `json:"capability"`
	Value      any       `json:"value"`
}

// Claim is a claim on an arbitrated capability.
type Claim struct {
	Source string
	// Level is Normal, Override or Safety.
	Level   string
	Value   any
	Winner  bool
	Latched bool
}

// Event is something the home did, for a person to read.
type Event struct {
	Time time.Time
	Text string

	kind kind
	what string
}

// kind is what an event is. A moment's events go in this order, then by what they're about, so a
// run reads the same whichever goroutine got there first.
type kind int

const (
	signalChanged kind = iota
	ruleChanged
	runStarted
	wrote
	runEnded
)

type Options struct {
	Home    Home
	Devices []Device
	Start   time.Time
	// Location is the home's time zone. Nil means Start's.
	Location *time.Location
	Log      *slog.Logger
	// Dry makes no outside call from a flow. Each takes its answer from Calls, by CallKey and in
	// order, or goes without and is counted.
	Dry   bool
	Calls map[string][]api.Event
	// SettleTimeout is how long the engine has to catch up with one move of the clock. Zero means
	// 10 seconds.
	SettleTimeout time.Duration
}

// Sim is a running simulated home. Its methods are for one goroutine at a time.
type Sim struct {
	home     Home
	dry      bool
	calls    map[string][]api.Event
	devices  []Device
	clock    *clock.Fake
	location *time.Location
	log      *slog.Logger
	store    *hub.Store

	holds     *memory[engine.HoldState]
	controls  *memory[engine.ControlState]
	averages  *memory[engine.AverageState]
	signals   *memory[engine.SignalState]
	journal   *journal
	settleFor time.Duration

	engine  *engine.Engine
	flows   map[string]*flow.Flow
	stop    func()
	stopped chan struct{}

	mu     sync.Mutex
	writes []Write
	events []Event
	// ordered counts the events settle has put in order.
	ordered int
	active  map[string]bool
	ended   map[string][]string
	// runs counts the runs going on, by rule.
	runs  map[string]int
	fires map[string]time.Time
	// swept is when a replay last counted its devices as seen.
	swept time.Time
	// skipped counts the outside calls a dry run left out, by name.
	skipped map[string]int
}

// New starts a home, and waits for it to settle.
func New(o Options) (*Sim, error) {
	s := &Sim{
		home: o.Home, devices: o.Devices, clock: clock.NewFake(o.Start), location: o.Location, log: logging.OrDiscard(o.Log),
		holds: newMemory[engine.HoldState](), controls: newMemory[engine.ControlState](), journal: newJournal(),
		averages: newMemory[engine.AverageState](),
		signals:  newMemory[engine.SignalState](),
		ended:    map[string][]string{}, fires: map[string]time.Time{}, active: map[string]bool{},
		runs: map[string]int{}, dry: o.Dry, calls: maps.Clone(o.Calls), skipped: map[string]int{},
		settleFor: cmp.Or(o.SettleTimeout, settleTimeout),
	}
	if s.location == nil {
		s.location = o.Start.Location()
	}
	s.store = hub.NewStore(logging.Discard())
	metas := map[ident.ID]hub.Meta{}
	for _, d := range o.Devices {
		metas[key(d.Hardware)] = hub.Meta{
			Room: d.Room, Instance: instance, Control: s.entries(d), DeviceTypes: d.DeviceTypes,
		}
	}
	s.store.SetDevices(instance, metas)
	for _, d := range o.Devices {
		s.store.Discovered(key(d.Hardware), driver.Info{Found: true, Capabilities: d.Capabilities})
		for _, name := range slices.Sorted(maps.Keys(d.Values)) {
			v, err := capability.Validate(name, d.Values[name])
			if err != nil {
				return nil, fmt.Errorf("device %s: %w", d.Hardware, err)
			}
			s.store.Changed(driver.Update{Device: key(d.Hardware), Capability: name, Value: v, Time: o.Start})
		}
		s.store.Seen(key(d.Hardware), o.Start)
		if d.Offline {
			s.store.Availability(key(d.Hardware), false)
		}
	}
	if err := s.start(); err != nil {
		return nil, err
	}
	return s, s.settle()
}

func key(name string) ident.ID {
	return ident.ID{Name: name}
}

func (s *Sim) entries(d Device) []control.Entry {
	return wire.SettingsFor(s.home.Control, d.Hardware, d.Room, d.DeviceTypes, d.Capabilities)
}

// start begins a process's life, from what the last one left.
func (s *Sim) start() error {
	rules, flows, err := s.home.Compile()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	eng := &engine.Engine{
		Store: s.store, Setter: driver.SetterFunc(s.set), States: s.holds, Controls: s.controls, Clock: s.clock,
		Location: s.location, Site: s.home.Site, Log: s.log.With("logger", "automations"),
		AverageStates: s.averages, Signals: s.home.Signals, SignalStates: s.signals,
		OnSignal: func(name string, st engine.SignalState) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.note(signalChanged, engine.SignalRef(name).String(), fmt.Sprintf(" is %t", st.Value))
		},
		OnBudget: func(key ident.ID, r engine.BudgetReport) {
			if r.Unplanned {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.note(ruleChanged, "Budget "+key.Name, " couldn't plan: "+r.Message)
			}
		},
		OnEnd: func(key ident.ID, result string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.runs[key.Name]--
			if result != engine.ResultCancelled {
				s.ended[key.Name] = append(s.ended[key.Name], result)
				s.note(runEnded, key.Name, " "+result)
			}
		},
		OnSchedule: func(key ident.ID, sc engine.Schedule) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if sc.Hold && sc.Active != s.active[key.Name] {
				s.active[key.Name] = sc.Active
				s.note(ruleChanged, control.RuleRef(key.Name).String(), map[bool]string{true: " applies", false: " no longer applies"}[sc.Active])
			}
			if !sc.LastFire.IsZero() {
				s.fires[key.Name] = sc.LastFire
			}
		},
	}
	eng.OnStart = func(key ident.ID, _ time.Time) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.runs[key.Name]++
		s.note(runStarted, key.Name, " started")
	}
	if s.home.Averages != nil {
		eng.Averages = s.home.Averages()
	}
	eng.Init()
	s.store.Listeners = []driver.Sink{eng}
	for _, r := range rules {
		if r.HasTimers() {
			s.mu.Lock()
			since, ok := s.fires[r.Key.Name]
			s.mu.Unlock()
			if !ok {
				since = s.clock.Now()
				s.mu.Lock()
				s.fires[r.Key.Name] = since
				s.mu.Unlock()
			}
			r.KeepSince(since)
		}
		eng.Load(r)
	}
	for _, f := range flows {
		f.Journal, f.Actions, f.Clock, f.Log, f.Process = s.journal, eng, s.clock, s.log.With("logger", "flows"), ctx
		f.OnPark = eng.Park
		if s.dry {
			f.Dry = func(call string, result any) error { return s.answer(f.Key.Name, call, result) }
		}
	}
	s.engine, s.flows, s.stop, s.stopped = eng, flows, cancel, make(chan struct{})
	s.notice(eng)

	byName := map[string]*flow.Flow{}
	maps.Copy(byName, flows)
	bodies := flow.Recover(ctx, byName, s.journal.saved(), s.journal, eng)
	for name, body := range bodies {
		eng.Resume(ctx, key(name), body)
	}
	stopped := s.stopped
	go func() {
		defer close(stopped)
		eng.Run(ctx)
	}()
	return nil
}

// notice has the engine take up the device list, which a restart gives it afresh.
func (s *Sim) notice(eng *engine.Engine) {
	for _, d := range s.devices {
		eng.ControlChanged(key(d.Hardware))
	}
}

// set is a device taking a set, which works at once, and is refused whole if any of it is invalid.
func (s *Sim) set(_ context.Context, dev ident.ID, writes ...driver.Write) error {
	values := make(map[string]any, len(writes))
	for _, w := range writes {
		v, err := capability.Validate(w.Capability, w.Value)
		if err != nil {
			return err
		}
		values[w.Capability] = v
	}
	s.mu.Lock()
	for _, w := range writes {
		v := values[w.Capability]
		s.writes = append(s.writes, Write{Time: s.clock.Now(), Device: dev.Name, Capability: w.Capability, Value: v})
		s.note(wrote, "Wrote "+ident.CapabilityRef(dev.Name, w.Capability).String(), fmt.Sprintf(" = %v", v))
	}
	s.mu.Unlock()
	if snap, ok := s.store.Get(dev); ok {
		shows(snap.Info.Capabilities, values)
	}
	return s.report(dev, values)
}

// shows has a light that's given a colour report no colour temperature, as a real one does while it
// shows a colour rather than a white.
func shows(capabilities []string, values map[string]any) {
	_, colour := values[capability.Hue]
	if _, white := values[capability.ColorTemperature]; colour && !white && slices.Contains(capabilities, capability.ColorTemperature) {
		values[capability.ColorTemperature] = nil
	}
}

// report is the device reporting values, as one report.
func (s *Sim) report(dev ident.ID, values map[string]any) error {
	snap, ok := s.store.Get(dev)
	if !ok {
		return fmt.Errorf("no device %s", dev.Name)
	}
	now := s.clock.Now()
	s.store.Seen(dev, now)
	var changes []driver.Update
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if previous, known := snap.Values[name]; driver.Differs(previous, known, values[name]) {
			changes = append(changes, driver.Update{Device: dev, Capability: name, Value: values[name], Previous: snap.Values[name], Time: now})
		}
	}
	if len(changes) > 0 {
		s.store.Changed(changes...)
	}
	return nil
}

// answer stands in for a flow's outside call, with what it answered the last time.
func (s *Sim) answer(rule, name string, result any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := CallKey(rule, name)
	waiting := s.calls[at]
	if len(waiting) == 0 {
		s.skipped[at]++
		return nil
	}
	call := waiting[0]
	s.calls[at] = waiting[1:]
	if call.Result != "" {
		return errors.New(call.Result)
	}
	if result == nil || call.Value == nil {
		return nil
	}
	raw, err := json.Marshal(call.Value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

// note records an event. Call with mu held.
func (s *Sim) note(k kind, what, how string) {
	s.events = append(s.events, Event{Time: s.clock.Now(), Text: what + how, kind: k, what: what})
}

// order puts the events since the last settle in order. Those of one kind about one thing keep the
// order they happened in.
func (s *Sim) order() {
	s.mu.Lock()
	defer s.mu.Unlock()
	slices.SortStableFunc(s.events[s.ordered:], func(a, b Event) int {
		return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.kind, b.kind), cmp.Compare(a.what, b.what))
	})
	s.ordered = len(s.events)
}

// Events are what the home has done, oldest first. One noted after a settle gave up shows after the
// next, which puts it in order.
func (s *Sim) Events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events[:s.ordered])
}

// Set changes a device from outside your automations, as its sensor or a tap in an app would.
func (s *Sim) Set(device, name string, value any) error {
	return s.Report(device, map[string]any{name: value})
}

// Report changes several of a device's values from outside the home, as one message from it would,
// so the home takes them in together, then waits for the home to catch up. A nil value is one the
// device no longer has.
func (s *Sim) Report(device string, values map[string]any) error {
	dev := key(device)
	snap, ok := s.store.Get(dev)
	if !ok {
		return fmt.Errorf("no device %s", device)
	}
	now := s.clock.Now()
	if c, ok := values[capability.Color]; ok {
		// A light reports its colour as its parts.
		lc, err := capability.Validate(capability.Color, c)
		if err != nil {
			return err
		}
		values = maps.Clone(values)
		delete(values, capability.Color)
		for _, p := range capability.Parts(snap.Info.Capabilities, lc.(capability.LightColor)) {
			values[p.Capability] = p.Value
		}
		shows(snap.Info.Capabilities, values)
	}
	var changes []driver.Update
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(snap.Info.Capabilities, name) {
			return fmt.Errorf("device %s has no %s", device, name)
		}
		var v any
		if values[name] != nil {
			var err error
			if v, err = capability.Validate(name, values[name]); err != nil {
				return err
			}
		}
		if previous, known := snap.Values[name]; driver.Differs(previous, known, v) {
			changes = append(changes, driver.Update{Device: dev, Capability: name, Value: v, Previous: snap.Values[name], Time: now})
		}
	}
	s.store.Seen(dev, now)
	s.store.Changed(changes...)
	return s.settle()
}

// Availability has a device go offline, or come back, as its driver would say, then waits for the
// home to catch up.
func (s *Sim) Availability(device string, online bool) error {
	dev := key(device)
	if _, ok := s.store.Get(dev); !ok {
		return fmt.Errorf("no device %s", device)
	}
	s.store.Availability(dev, online)
	return s.settle()
}

// Move puts a device in another room, as a declaration does, then waits for the home to catch
// up. An empty room is none.
func (s *Sim) Move(device, room string) error {
	i := slices.IndexFunc(s.devices, func(d Device) bool { return d.Hardware == device })
	if i < 0 {
		return fmt.Errorf("no device %s", device)
	}
	s.devices = slices.Clone(s.devices)
	s.devices[i].Room = room
	metas := map[ident.ID]hub.Meta{}
	for _, d := range s.devices {
		metas[key(d.Hardware)] = hub.Meta{
			Room: d.Room, Instance: instance, Control: s.entries(d), DeviceTypes: d.DeviceTypes,
		}
	}
	s.store.SetDevices(instance, metas)
	if snap, ok := s.store.Get(key(device)); ok && snap.Discovered {
		s.store.Discovered(key(device), snap.Info)
	}
	return s.settle()
}

// Advance moves the clock on, from one thing the home has to do to the next.
func (s *Sim) Advance(d time.Duration) error {
	to := s.clock.Now().Add(d)
	for s.clock.Now().Before(to) {
		next := to
		if at := s.engine.Earliest(); !at.IsZero() && at.Before(next) {
			next = at
		}
		if at := s.engine.ParkedUntil(); !at.IsZero() && at.Before(next) {
			next = at
		}
		if !next.After(s.clock.Now()) {
			next = s.clock.Now().Add(time.Second)
		}
		s.clock.SetTime(next)
		if err := s.settle(); err != nil {
			return err
		}
	}
	return nil
}

// Now is the simulated time.
func (s *Sim) Now() time.Time { return s.clock.Now().In(s.location) }

// Restart stops the process and starts another from what it left, as a crash or a deploy would.
func (s *Sim) Restart() error {
	if err := s.settle(); err != nil {
		return err
	}
	s.stop()
	<-s.stopped
	s.mu.Lock()
	clear(s.runs)
	s.mu.Unlock()
	if err := s.start(); err != nil {
		return err
	}
	return s.settle()
}

func (s *Sim) Close() {
	s.stop()
	<-s.stopped
}

func (s *Sim) Value(device, name string) (any, bool) {
	snap, ok := s.store.Get(key(device))
	if !ok {
		return nil, false
	}
	if name == capability.Color {
		return capability.Shown(snap.Values)
	}
	v, known := snap.Values[name]
	return v, known
}

// Writes are what your automations have written, oldest first.
func (s *Sim) Writes() []Write {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

// Claims are the claims on a device's capability, which only a decided one has.
func (s *Sim) Claims(device, name string) []Claim {
	var out []Claim
	for _, c := range s.engine.ControlOf(key(device)) {
		if c.Capability != name {
			continue
		}
		for _, o := range c.Claims {
			var v any
			if err := json.Unmarshal(o.Value, &v); err != nil {
				continue
			}
			if name == capability.Color {
				v, _ = capability.Validate(name, v)
			}
			out = append(out, Claim{Source: control.SourceRef(o.Source).String(), Level: o.Level, Value: v, Winner: o.Winner, Latched: o.Latched})
		}
	}
	return out
}

// Finished says a flow has run to the end, successfully, and nothing of it is running.
func (s *Sim) Finished(rule string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.ended[rule], engine.ResultSucceeded) && s.runs[rule] == 0
}

// Failed says how the runs of a flow that didn't succeed ended.
func (s *Sim) Failed(rule string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.ended[rule]), func(r string) bool { return r == engine.ResultSucceeded })
}

// settle waits for the engine and every run to catch up with the clock, then puts what they did in
// order.
func (s *Sim) settle() error {
	defer s.order()
	deadline := time.NewTimer(s.settleFor)
	defer deadline.Stop()
	recheck := time.NewTicker(settleRecheck)
	defer recheck.Stop()
	for !s.engine.Idle() {
		select {
		case <-s.engine.MaybeIdle():
		case <-recheck.C:
		case <-deadline.C:
			return errors.New("the home didn't settle: a condition or flow step may be stuck")
		}
	}
	return nil
}
