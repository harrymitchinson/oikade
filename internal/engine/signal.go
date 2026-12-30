package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"oikade.dev/internal/ident"
)

// SignalStatesNamespace keeps a SignalState per Signal, at its name.
const SignalStatesNamespace = "signals"

// VarSignals is the Vars key of what a condition reads a signal by: a func(name string) (bool,
// error), whose error is a mistake, such as a signal the engine doesn't have.
const VarSignals = "signals"

// Signal is a Bool the engine works out from When, under a name of its own. It's worked out before
// any hold or flow looks, so they read its value now, and its change triggers flows. OnDelay and
// OffDelay are a hold's. A When that can't be evaluated counts as false.
//
// When reads the home without the devices that are offline, or, with a MaxAge, haven't reported for
// that long, as if they had never reported. Zero MaxAge means no limit.
//
// A scene's state is a signal too, named by its ref, which may latch.
type Signal struct {
	Name              string
	When              Condition
	OnDelay, OffDelay time.Duration
	// OffUntil is a hold's. One that isn't a time, which CheckTime says, is logged and left out.
	OffUntil Timer
	MaxAge   time.Duration
	// Latch keeps the signal true once it turns true, until Until is, or a Release names it.
	Latch bool
	Until Condition
	// Why, if set, says what When says now, for oikade status. It reads the same Vars.
	Why func(Vars) string
}

// SignalState is what a signal needs across a restart.
type SignalState struct {
	Value bool `json:"value"`
	// Since is when Value last changed, or when the signal started.
	Since time.Time `json:"since,omitzero"`
	// OnAt is when an OnDelay ends, and OffAt when an OffDelay ends. Zero means none is running.
	OnAt  time.Time `json:"onAt,omitzero"`
	OffAt time.Time `json:"offAt,omitzero"`
	// Latched is a latched signal's, until its Until or a Release ends it.
	Latched bool `json:"latched,omitempty"`
}

// SignalStates keeps each Signal's SignalState, at its name.
type SignalStates = States[SignalState]

// signalState is a signal as the engine runs it. Use it with e.mu held.
type signalState struct {
	Signal
	// timing is the signal's delays, as a hold's step takes them.
	timing *hold
	// saved is the state as last worked out, and fresh says there was none to load.
	saved SignalState
	fresh bool
	// stopped is why the signal's When couldn't be evaluated at its last look, so each stretch is
	// logged once. Empty means it could.
	stopped string
	// reads are what its conditions have read at any look, since a condition that's settled early
	// reads less at one look than at the next.
	reads map[DeviceRead]bool
	// left are the devices it reads that its last look left out as dead, by name, and why what Why
	// said then.
	left []string
	why  string
	// released is set by a Release, for the next look to end the latch.
	released bool
}

// signals are the engine's signals, in the order they're worked out. Use them with e.mu held.
type signals struct {
	list []*signalState
	// values are each signal's value now, by name.
	values map[string]bool
	// next is when they're next looked at with no device change. Zero means at once.
	next time.Time
	// ctx is Run's, which saves outlive, and saving the states waiting to be saved, latest only.
	ctx    context.Context
	saving map[string]*SignalState
	// offline are the devices last heard going offline, so a repeat doesn't look again.
	offline map[string]bool
}

// initSignals loads the signals' saved states, so a flow resumed before the first look reads them.
func (e *Engine) initSignals() {
	e.signals.values = map[string]bool{}
	for _, sig := range e.Signals {
		until, err := offUntil(sig.OffUntil)
		if err != nil {
			e.Log.Error("Ignored Signal's OffUntil", "err", err, "signal", signalRef(sig.Name))
		}
		s := &signalState{Signal: sig, timing: &hold{
			onDelay: sig.OnDelay, offDelay: sig.OffDelay, offUntil: until, latch: sig.Latch,
		}}
		s.When, s.Until = guarded(sig.When), guarded(sig.Until)
		s.saved, s.fresh = e.SignalStates.Get(ident.ID{Name: sig.Name})
		s.fresh = !s.fresh
		e.signals.list = append(e.signals.list, s)
		e.signals.values[sig.Name] = s.saved.Value
	}
}

// releaseSignal ends a scene's latch at its next look, and reports whether there's a scene of that
// name. A plain signal has no latch, so its name isn't one a release takes. Call with e.mu held.
func (e *Engine) releaseSignal(name string) bool {
	if !strings.HasPrefix(name, string(ident.Scene)+"/") {
		return false
	}
	i := slices.IndexFunc(e.signals.list, func(s *signalState) bool { return s.Name == name })
	if i < 0 {
		return false
	}
	e.signals.list[i].released = true
	e.signals.next = time.Time{}
	return true
}

// signalReader is what conditions read signals by, from values.
func signalReader(values map[string]bool) func(string) (bool, error) {
	return func(name string) (bool, error) {
		v, ok := values[name]
		if !ok {
			return false, fmt.Errorf("no signal %s", name)
		}
		return v, nil
	}
}

// lookAtSignals works out every signal at now, in order, into devices, and returns the names of
// those whose value changed. A signal reads only those before it, which this look has worked out
// already. devices are the home's, or nil to read them. Call with e.mu held.
func (e *Engine) lookAtSignals(now time.Time, devices *home) (changed []string) {
	if len(e.signals.list) == 0 {
		return nil
	}
	if devices == nil {
		devices = e.home()
	}
	done := make(map[string]bool, len(e.signals.list))
	read := func(name string) (bool, error) {
		if v, ok := done[name]; ok {
			return v, nil
		}
		if _, ok := e.signals.values[name]; ok {
			return false, fmt.Errorf("%s is read before it's worked out: a signal reads only the signals made before it",
				signalRef(name))
		}
		return false, fmt.Errorf("no signal %s", name)
	}
	// On the minute, so a signal of a time of day changes on its edge.
	next := now.Truncate(whenEvery).Add(whenEvery)
	for _, s := range e.signals.list {
		view, dead, aged := devices.forSignal(s.MaxAge, now)
		next = soonest(next, aged)
		vars := e.conditionVars(now, view)
		vars[VarSignals] = read
		if s.reads == nil {
			s.reads = map[DeviceRead]bool{}
		}
		vars[VarDeviceReads] = s.reads
		on, err := s.When(vars)
		e.signalStopped(s, err)
		on = on && err == nil
		ended := s.released
		s.released = false
		if s.saved.Latched && !ended && s.Until != nil {
			until, err := s.Until(vars)
			ended = err == nil && until
		}
		e.signalWhy(s, vars, s.leftOut(devices, dead))
		st := e.stepSignal(s, on, ended, now)
		if st.Value != s.saved.Value && !s.fresh {
			changed = append(changed, s.Name)
			e.Log.Info("Changed Signal", "signal", signalRef(s.Name), "value", st.Value)
			if e.OnSignal != nil {
				e.OnSignal(s.Name, st)
			}
		}
		if st != s.saved || s.fresh {
			s.saved, s.fresh = st, false
			e.saveSignal(s.Name, st)
		}
		done[s.Name] = st.Value
		next = soonest(next, futureOf(now, st.OnAt), futureOf(now, st.OffAt))
	}
	e.signals.values = done
	e.signals.next = next
	devices.signals = maps.Clone(done)
	return changed
}

// stepSignal moves a signal's state on to now, given whether its When is true, and whether its latch
// has ended. A signal with no saved state starts at what its When says, which is no change. Call with
// e.mu held.
func (e *Engine) stepSignal(s *signalState, on, unlatched bool, now time.Time) SignalState {
	if s.fresh {
		return SignalState{Value: on, Since: now, Latched: on && s.Latch}
	}
	was := HoldState{Active: s.saved.Value, OnAt: s.saved.OnAt, OffAt: s.saved.OffAt, Latched: s.saved.Latched && !unlatched}
	st, value := s.timing.step(was, on, true, now, offClock{loc: e.Location, suns: e.suns})
	out := SignalState{Value: value, Since: s.saved.Since, OnAt: st.OnAt, OffAt: st.OffAt, Latched: st.Latched}
	if value != s.saved.Value {
		out.Since = now
	}
	return out
}

// forSignal is the home as a signal reads it: without the devices that are offline or, with a
// maxAge, haven't reported for that long. left are those of them with values, by name, whether or
// not the signal reads them, and aged is when the next of the rest gets too old, or zero for never.
func (h *home) forSignal(maxAge time.Duration, now time.Time) (view *home, left []string, aged time.Time) {
	var dead []string
	for name, l := range h.liveness {
		old := l.LastSeen.Add(maxAge)
		switch {
		case l.Offline, maxAge > 0 && !now.Before(old):
			dead = append(dead, name)
		case maxAge > 0:
			aged = soonest(aged, old)
		}
	}
	if len(dead) == 0 {
		return h, nil, aged
	}
	view = &home{devices: maps.Clone(h.devices), members: h.members, signals: h.signals, liveness: h.liveness}
	for _, name := range dead {
		if len(view.devices[name]) > 0 {
			left = append(left, name)
		}
		// Kept, with no values, so a read of it hasn't reported rather than naming no device.
		view.devices[name] = map[string]any{}
	}
	slices.Sort(left)
	return view, left, aged
}

// leftOut are those of dead, the home's dead devices, that the signal reads a value of: one h has,
// read from the device itself, or from the room it's still in.
func (s *signalState) leftOut(h *home, dead []string) []string {
	if len(dead) == 0 {
		return nil
	}
	read := map[string]bool{}
	for r := range s.reads {
		if _, has := h.devices[r.Device][r.Capability]; has && (r.Room == "" || h.members[r.Device].Room == r.Room) {
			read[r.Device] = true
		}
	}
	var left []string
	for _, name := range dead {
		if read[name] {
			left = append(left, name)
		}
	}
	return left
}

// signalWhy logs a change in the devices a signal leaves out as dead, and tells OnSignalWhy when that
// or what its conditions say changed. Call with e.mu held.
func (e *Engine) signalWhy(s *signalState, vars Vars, left []string) {
	why := ""
	if s.Why != nil && e.OnSignalWhy != nil {
		why = s.Why(vars)
	}
	moved := !slices.Equal(left, s.left)
	switch {
	case moved && len(left) == 0:
		e.Log.Info("Counted every Device in Signal again", "signal", signalRef(s.Name))
	case moved:
		e.Log.Info("Left dead Devices out of Signal", "signal", signalRef(s.Name), "devices", left)
	}
	if !moved && why == s.why {
		return
	}
	s.left, s.why = left, why
	if e.OnSignalWhy != nil {
		e.OnSignalWhy(s.Name, why, slices.Clone(left))
	}
}

// Availability implements driver.Sink: a device going offline has the signals look at once, as
// they leave it out. One coming back counts at the next look, by the minute or with a report, rather
// than at once, which would most often come between its coming back and its report. Its arbiters
// write nothing while it's away (availabilityChanged).
func (e *Engine) Availability(dev ident.ID, online bool) {
	e.availabilityChanged(dev, online)
	if len(e.Signals) == 0 {
		return
	}
	e.mu.Lock()
	// A driver can say the same again, as a plugin does when it restarts.
	went := !online && !e.signals.offline[dev.Name]
	if online {
		delete(e.signals.offline, dev.Name)
	} else {
		if e.signals.offline == nil {
			e.signals.offline = map[string]bool{}
		}
		e.signals.offline[dev.Name] = true
	}
	if went {
		e.signals.next = e.Clock.Now()
	}
	e.mu.Unlock()
	if went {
		e.signal()
	}
}

// futureOf is t if it's after now, and zero otherwise, so a delay that ended isn't looked at again.
func futureOf(now, t time.Time) time.Time {
	if t.After(now) {
		return t
	}
	return time.Time{}
}

// signalStopped logs the start and end of a stretch in which a signal's When can't be evaluated,
// once each. Call with e.mu held.
func (e *Engine) signalStopped(s *signalState, err error) {
	why := ""
	if err != nil {
		why = err.Error()
	}
	if why == s.stopped {
		return
	}
	log := e.Log.With("signal", signalRef(s.Name))
	_, broken := errors.AsType[brokenCondition](err)
	switch {
	case broken:
		log.Error("Failed to evaluate Signal; counting its conditions as false", "err", err)
	case err != nil:
		log.Info("Could not evaluate Signal; counting its conditions as false until it can", "err", err)
	case s.stopped != "":
		log.Info("Evaluated Signal again")
	}
	s.stopped = why
}

// signalsDue says whether the signals are due a look now. Call with e.mu held.
func (e *Engine) signalsDue(now time.Time) bool {
	return len(e.signals.list) > 0 && !now.Before(e.signals.next)
}

// signalsChanged sets off what a change of signals does with no device change, as at a delay's
// end: the flows they trigger, the holds that may read them, and the flows waiting on a condition.
// Call with e.mu held.
func (e *Engine) signalsChanged(changed []string, now time.Time) {
	for _, s := range e.rules {
		if s.hold != nil && s.hold.loaded && s.c.hold.when != nil {
			s.next = fire{At: now}
		}
	}
	e.triggerSignals(changed)
	close(e.changes)
	e.changes = make(chan struct{})
}

// triggerSignals queues the flows that the signals' changes trigger, to start after the look's hold
// writes. Call with e.mu held.
func (e *Engine) triggerSignals(changed []string) {
	for _, name := range changed {
		value := e.signals.values[name]
		var vars Vars
		for key, s := range e.rules {
			if s.hold != nil || !s.c.matchesSignal(name, value) {
				continue
			}
			if vars == nil {
				vars = e.vars(map[string]any{triggerType: TypeChange, "signal": name, "value": value, "previous": !value})
			}
			e.triggerAfterWrites(key, s, vars)
		}
	}
}

// saveSignal saves a signal's state apart from the engine, which can't wait for the host. Only the
// latest waiting state is saved, so an older one never lands after a newer. Call with e.mu held.
func (e *Engine) saveSignal(name string, st SignalState) {
	sg := &e.signals
	if sg.saving == nil {
		sg.saving = map[string]*SignalState{}
	}
	_, busy := sg.saving[name]
	sg.saving[name] = &st
	if busy {
		return
	}
	ctx := sg.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	e.goBusy(func() {
		for {
			e.mu.Lock()
			next := sg.saving[name]
			if next == nil {
				delete(sg.saving, name)
				e.mu.Unlock()
				return
			}
			sg.saving[name] = nil
			e.mu.Unlock()
			if err := e.SignalStates.Put(ctx, ident.ID{Name: name}, *next); err != nil && ctx.Err() == nil {
				e.Log.Error("Failed to save Signal", "err", err, "signal", signalRef(name))
			}
		}
	})
}

// signalRef names a signal in a log line. A scene's state is under its ref.
func signalRef(name string) string { return SignalRef(name).String() }

// SignalRef is a signal's ref, from its name: a scene's state's name is its ref already.
func SignalRef(name string) ident.Ref {
	if strings.HasPrefix(name, string(ident.Scene)+"/") {
		return ident.Ref(name)
	}
	return ident.NewRef(ident.Signal, name)
}
