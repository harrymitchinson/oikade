package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/schedule"
	"oikade.dev/internal/sun"
)

// Mode decides what happens when a trigger fires while a run is in progress.
type Mode string

const (
	// ModeSingle ignores triggers while a run is in progress.
	ModeSingle Mode = "Single"
	// ModeRestart cancels the run in progress and starts again.
	ModeRestart Mode = "Restart"
)

// Priority is the level of a rule's claims. Empty means Normal.
type Priority string

const (
	PrioritySafety   Priority = "Safety"
	PriorityOverride Priority = "Override"
	PriorityNormal   Priority = "Normal"
)

// Until says what ends a claim. Empty means its for, or nothing.
type Until string

const (
	// UntilNext ends the claim when the result without it next changes.
	UntilNext Until = "Next"
	// UntilReleased ends the claim at a release action.
	UntilReleased Until = "Released"
)

// Vars are what a condition sees: "devices", each device's capability values by name; "members",
// each device's hub.Member by name, for reading a room; "now", a time.Time; "tz", the household's
// IANA timezone, and "location", the same as a *time.Location; "site", the *sun.Site sun times are
// for, or nil; VarSignals, what it reads a signal by; and for a flow's trigger, "trigger".
type Vars = map[string]any

// Condition is a rule's condition. An error means it can't be evaluated yet, as before a device it
// reads has reported: a flow doesn't run, and a hold keeps its state. It runs with the engine's
// lock held, so it must not block, and rules share its Vars, so it must not change them. A panic
// counts as an error.
type Condition func(Vars) (bool, error)

// EmptyRoom is a condition's error when it read a room that has no members, of the read's types if
// it has them. Unlike a room whose members haven't reported yet, it won't pass by waiting, so a
// hold warns about it.
type EmptyRoom struct{ Room string }

func (e EmptyRoom) Error() string { return fmt.Sprintf("room %s has no members", e.Room) }

// RoomRead is a room a condition read, with the device types it read there. No types means any.
type RoomRead struct {
	Room  string            `json:"room"`
	Types []devicetype.Type `json:"types,omitempty"`
}

func (r RoomRead) Equal(o RoomRead) bool { return r.Room == o.Room && slices.Equal(r.Types, o.Types) }

// VarRoomReads is the Vars key of a *[]RoomRead that a condition adds each room it reads to.
const VarRoomReads = "roomReads"

// DeviceRead is a device's capability a condition read, whether or not it has been reported, and the
// room it was read as a member of, if it was.
type DeviceRead struct{ Device, Capability, Room string }

// VarDeviceReads is the Vars key of a map[DeviceRead]bool that a condition adds each of its reads to.
const VarDeviceReads = "deviceReads"

// brokenCondition is a condition with a bug in it, rather than one that can't be evaluated yet.
type brokenCondition struct{ error }

// guarded turns a panic in a condition into an error: one condition reading a device that hasn't
// reported mustn't stop every other rule.
func guarded(c Condition) Condition {
	if c == nil {
		return nil
	}
	return func(v Vars) (ok bool, err error) {
		defer func() {
			if r := recover(); r != nil {
				ok, err = false, brokenCondition{fmt.Errorf("condition panicked: %v", r)}
			}
		}()
		return c(v)
	}
}

// checkDays rejects a value that isn't a weekday, which would never match.
func checkDays(days []time.Weekday) error {
	for _, d := range days {
		if d < time.Sunday || d > time.Saturday {
			return fmt.Errorf("unknown day %d", int(d))
		}
	}
	return nil
}

// Change fires when a capability changes on a device, or on any device in a room, or when a signal
// changes.
type Change struct {
	Device string
	Room   string
	// DeviceTypes limits a room's change to devices of these types, as on a Set. None means any
	// device in the room.
	DeviceTypes []devicetype.Type
	Capability  string
	// Signal names a signal, in place of a device's or a room's capability.
	Signal string
	// To, if set, fires only on a change to this value.
	To any
}

func (c Change) check() []error {
	if c.Signal != "" {
		return c.checkSignal()
	}
	var errs []error
	if (c.Device == "") == (c.Room == "") {
		errs = append(errs, errors.New("exactly one of device or room is required"))
	}
	if err := checkTypes(c.Room, c.DeviceTypes); err != nil {
		errs = append(errs, err)
	}
	if _, ok := capability.Lookup(c.Capability); !ok {
		errs = append(errs, fmt.Errorf("unknown capability %q", c.Capability))
	} else if c.To != nil {
		if _, err := capability.Validate(c.Capability, c.To); err != nil {
			errs = append(errs, fmt.Errorf("a change to %v: %w", c.To, err))
		}
	}
	return errs
}

func (c Change) checkSignal() []error {
	var errs []error
	if c.Device != "" || c.Room != "" || c.Capability != "" || len(c.DeviceTypes) > 0 {
		errs = append(errs, errors.New("a signal's change names no device, room or capability"))
	}
	if _, ok := c.To.(bool); c.To != nil && !ok {
		errs = append(errs, fmt.Errorf("a signal's change to %v: a signal is true or false", c.To))
	}
	return errs
}

// Timer is a time of day: At, SunTime or Limited.
type Timer interface {
	timer() (timeTrigger, error)
}

// At is a wall-clock time, "HH:MM". No days means every day.
type At struct {
	Time string
	Days []time.Weekday
}

func (a At) timer() (timeTrigger, error) {
	t, err := atTime(a.Time)
	if err != nil {
		return t, err
	}
	t.days = slices.Clone(a.Days)
	return t, checkDays(a.Days)
}

// SunTime is a sunrise or sunset, moved by at most 6 hours. No days means every day.
type SunTime struct {
	Event  sun.Event
	Offset time.Duration
	Days   []time.Weekday
}

func (s SunTime) timer() (timeTrigger, error) {
	if s.Event != sun.Sunrise && s.Event != sun.Sunset {
		return timeTrigger{}, fmt.Errorf("unknown event %v", s.Event)
	}
	t := timeTrigger{typ: TypeSun, event: s.Event, offset: s.Offset, days: slices.Clone(s.Days)}
	return t, errors.Join(checkSunOffset(s.Offset), checkDays(s.Days))
}

// Limited is Time kept on one side of Limit, both worked out on the same local day, the day of
// Time's sunrise or sunset: the earlier of the two with NeverAfter, and the later without. A day Time
// doesn't happen, nor does Limited, and a day Limit doesn't happen, it limits nothing. Limit takes no
// days, and Time's apply to the limited time.
type Limited struct {
	Time, Limit Timer
	NeverAfter  bool
}

func (l Limited) timer() (timeTrigger, error) {
	t, err := compileTimer(l.Time)
	by, byErr := compileTimer(l.Limit)
	if byErr == nil && len(by.days) > 0 {
		byErr = errors.New("days belong on the time, not its limit")
	}
	if byErr != nil {
		byErr = fmt.Errorf("limit: %w", byErr)
	}
	t.limits = append(slices.Clip(t.limits), timeLimit{by: by, after: l.NeverAfter})
	return t, errors.Join(err, byErr)
}

// Action is what a flow applies: Set, Sets, Delay or Release.
type Action interface {
	action() (action, error)
}

// Set writes a capability on a device or a room. For, Until and Priority make it a claim on an
// arbitrated capability.
type Set struct {
	Device string
	Room   string
	// DeviceTypes limits a room's set to devices of these types, from devicetype.Rooms. None means
	// every device in the room with the capability.
	DeviceTypes []devicetype.Type
	Capability  string
	// Value is a bool, a number or one of the capability's names.
	Value    any
	For      time.Duration
	Until    Until
	Priority Priority
}

func (s Set) action() (action, error) {
	if (s.Device == "") == (s.Room == "") {
		return action{}, errors.New("exactly one of device or room is required")
	}
	if err := checkTypes(s.Room, s.DeviceTypes); err != nil {
		return action{}, err
	}
	v, err := writableValue(s.Capability, s.Value)
	if err != nil {
		return action{}, err
	}
	if s.For < 0 {
		return action{}, errors.New("for must be positive")
	}
	switch s.Until {
	case "", UntilNext:
	case UntilReleased:
		if s.For != 0 {
			return action{}, errors.New("for can't be combined with until: Released")
		}
	default:
		return action{}, fmt.Errorf("unknown until %q", s.Until)
	}
	if err := checkPriority(s.Priority); err != nil {
		return action{}, err
	}
	return action{
		device: s.Device, room: s.Room, types: slices.Clone(s.DeviceTypes), capability: s.Capability, value: v,
		claimFor: s.For, until: s.Until, priority: s.Priority,
	}, nil
}

// Sets is a step of several sets, made as one. Every set is checked before any is made, and one
// that fails refuses them all. The first that sets a device's capability wins, their claims are made
// together and their For starts at one time, and each device gets its writes as one set.
type Sets []Set

func (s Sets) action() (action, error) {
	if len(s) == 0 {
		return action{}, errors.New("a set needs a write")
	}
	a := action{sets: make([]action, 0, len(s))}
	var errs []error
	for _, set := range s {
		one, err := set.action()
		if err != nil && len(s) > 1 {
			err = fmt.Errorf("%s %s: %w", cmp.Or(set.Device, set.Room), set.Capability, err)
		}
		errs = append(errs, err)
		a.sets = append(a.sets, one)
	}
	return a, errors.Join(errs...)
}

// checkTypes checks a room rule's device types: only a room takes them, and each is one a device
// that's on or off can be, Thermostat or RoomAirConditioner.
func checkTypes(room string, types []devicetype.Type) error {
	if len(types) > 0 && room == "" {
		return errors.New("device types limit a room, and there's no room")
	}
	for _, t := range types {
		if !devicetype.ForRooms(t) {
			return fmt.Errorf("unknown device type %q: use one of %s", t, devicetype.Join(devicetype.Rooms))
		}
	}
	return nil
}

// Delay waits before the next action.
type Delay time.Duration

func (d Delay) action() (action, error) {
	if d <= 0 {
		return action{}, errors.New("delay must be positive")
	}
	return action{delay: time.Duration(d)}, nil
}

// Release ends the named rule's claims.
type Release string

func (r Release) action() (action, error) {
	if r == "" {
		return action{}, errors.New("release needs a rule")
	}
	return action{release: string(r)}, nil
}

// Trigger is when a flow starts.
type Trigger struct {
	Changes []Change
	Timers  []Timer
	// Condition, if set, must hold for the trigger to fire.
	Condition Condition
	// StartingDeadline is how late a missed timer may still fire on startup.
	StartingDeadline time.Duration
	// Since is when a missed timer was last accounted for. Zero means when the rule loads, so
	// nothing before that counts as missed. Keep it across restarts to catch up on what was
	// missed while down.
	Since time.Time
	// Generation is the rule's version. Load ignores a rule with the same key and generation as
	// the loaded one, so a changed rule needs a higher one. Zero means 1.
	Generation int64
}

func (t Trigger) compile(key ident.ID) (*Compiled, []error) {
	c := &Compiled{
		Key: key, Generation: max(t.Generation, 1), Mode: ModeSingle, condition: guarded(t.Condition),
		StartingDeadline: t.StartingDeadline, Since: t.Since, sinceLoad: t.Since.IsZero(), changes: slices.Clone(t.Changes),
	}
	var errs []error
	if len(t.Changes) == 0 && len(t.Timers) == 0 {
		errs = append(errs, errors.New("a trigger is required"))
	}
	if t.StartingDeadline < 0 {
		errs = append(errs, errors.New("startingDeadline must not be negative"))
	}
	for i, change := range t.Changes {
		for _, err := range change.check() {
			errs = append(errs, fmt.Errorf("changes[%d]: %w", i, err))
		}
	}
	for i, timer := range t.Timers {
		tt, err := compileTimer(timer)
		if err != nil {
			errs = append(errs, fmt.Errorf("timers[%d]: %w", i, err))
			continue
		}
		c.timers = append(c.timers, tt)
	}
	return c, errs
}

func compileTimer(t Timer) (timeTrigger, error) {
	if t == nil {
		return timeTrigger{}, errors.New("no time")
	}
	return t.timer()
}

// Body is what a flow runs when its trigger fires. It returns the run's result, as Rule metrics
// count it, and ends when ctx does.
type Body func(ctx context.Context) string

// Flow runs Body when its trigger fires.
type Flow struct {
	Trigger
	// Mode defaults to ModeSingle.
	Mode Mode
	Body Body
}

// NewFlow compiles a flow written in Go.
func NewFlow(key ident.ID, f Flow) (*Compiled, error) {
	c, errs := f.compile(key)
	switch f.Mode {
	case "":
	case ModeSingle, ModeRestart:
		c.Mode = f.Mode
	default:
		errs = append(errs, fmt.Errorf("unknown mode %q", f.Mode))
	}
	if f.Body == nil {
		errs = append(errs, errors.New("a flow needs a body"))
	}
	c.body = f.Body
	return c, errors.Join(errs...)
}

// KeepSince sets when a missed timer was last accounted for, for a rule whose fires are kept
// outside the engine. Call it before Load.
func (c *Compiled) KeepSince(t time.Time) {
	c.Since, c.sinceLoad = t, false
}

// HasTimers reports whether the rule fires at times of day.
func (c *Compiled) HasTimers() bool { return len(c.timers) > 0 }

// Apply runs one action for a flow, including the claim a set makes on an arbitrated capability. A
// flow can act on what went wrong, so each of these is an error: a set with no end on an arbitrated
// capability, a room member that arbitrates it and so was left out, and an action cut short by ctx,
// which a flow must not take for done. A room member of another type than the set's is left out as
// written, and logged once.
func (e *Engine) Apply(ctx context.Context, key ident.ID, a Action) error {
	act, err := a.action()
	if err != nil {
		return err
	}
	sets := act.sets
	if act.device != "" || act.room != "" {
		sets = []action{act}
	}
	var refused []error
	for _, s := range sets {
		if s.device != "" && !s.ends() && e.arbitrated(ident.ID{Name: s.device}, s.capability) {
			refused = append(refused, fmt.Errorf("%s %s is arbitrated, so a set needs for or until", s.device, s.capability))
		}
	}
	if len(refused) > 0 {
		return errors.Join(refused...)
	}
	var ok bool
	var arbitrated []string
	if len(sets) > 0 {
		ok, arbitrated = e.actSets(ctx, key, sets)
	} else {
		ok = e.act(ctx, key, act)
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case !ok:
		return errors.New("the action failed, and the log says why")
	case len(arbitrated) > 0:
		return fmt.Errorf("left out %s", strings.Join(arbitrated, ", "))
	}
	return nil
}

// waitRecheck bounds how long WaitFor goes without looking, since a change can be dropped when the
// engine falls behind.
const waitRecheck = 30 * time.Second

// WaitFor returns true once cond holds, or false at until. Zero means no limit. It looks now, and
// again after each change. Like any condition, cond runs with the engine's lock held, so one stuck
// in a loop stops heartbeats and gets the process replaced.
func (e *Engine) WaitFor(ctx context.Context, key ident.ID, cond Condition, until time.Time) (bool, error) {
	if cond == nil {
		return false, errors.New("a wait needs a condition")
	}
	cond = guarded(cond)
	logged := false
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		changed, ok, err := e.look(cond)
		var broken brokenCondition
		if err != nil && !logged && errors.As(err, &broken) {
			logged = true
			e.Log.Error("Failed to evaluate flow condition", "err", err, "rule", e.ruleRef(key))
		}
		if err == nil && ok {
			return true, nil
		}
		wait := waitRecheck
		if !until.IsZero() {
			rest := until.Sub(e.Clock.Now())
			if rest <= 0 {
				return false, nil
			}
			wait = min(wait, rest)
		}
		timer := e.Clock.NewTimer(wait)
		unpark := e.park(ctx, e.Clock.Now().Add(wait), changed)
		select {
		case <-ctx.Done():
			timer.Stop()
			unpark()
			return false, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C():
		}
		unpark()
	}
}

// Look evaluates cond once, on the home now, for a flow's look. A panic in it is an error, and a
// mistake, rather than a value that hasn't been reported, is logged.
func (e *Engine) Look(ctx context.Context, key ident.ID, cond Condition) (bool, error) {
	if cond == nil {
		return false, errors.New("a look needs a condition")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, ok, err := e.look(guarded(cond))
	if _, ok := errors.AsType[brokenCondition](err); ok {
		e.Log.Error("Failed to evaluate flow condition", "err", err, "rule", e.ruleRef(key))
	}
	return ok, err
}

// look evaluates a wait's condition, and returns what will close on the next change. Nothing that
// goes wrong in it can leave e.mu held, which would stop every rule and heartbeat.
func (e *Engine) look(cond Condition) (changed <-chan struct{}, ok bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	changed = e.changes
	ok, err = cond(e.vars(map[string]any{triggerType: "wait"}))
	return changed, ok, err
}

// NewTrigger compiles a trigger with nothing to run yet, for a flow to attach to.
func NewTrigger(key ident.ID, t Trigger) (*Compiled, error) {
	c, errs := t.compile(key)
	return c, errors.Join(errs...)
}

// Window is when a hold may be active. It's open from Start until the first End after it, so it
// may cross midnight. Start and End take no days of their own: Days limits which starts count.
type Window struct {
	Start, End Timer
	Days       []time.Weekday
}

func (w *Window) compile() (*window, error) {
	start, startErr := windowTime(w.Start)
	if startErr != nil {
		startErr = fmt.Errorf("start: %w", startErr)
	}
	end, endErr := windowTime(w.End)
	if endErr != nil {
		endErr = fmt.Errorf("end: %w", endErr)
	}
	return &window{start: start, end: end, days: slices.Clone(w.Days)}, errors.Join(startErr, endErr, checkDays(w.Days))
}

// Contains reports whether t is inside the window, by the rules a hold's window keeps, in loc and
// at site, which may be nil when the window has no sun times. An error is a window that doesn't
// compile.
func (w *Window) Contains(t time.Time, loc *time.Location, site *sun.Site) (bool, error) {
	c, err := w.compile()
	if err != nil {
		return false, err
	}
	in, _ := c.at(t, loc, newSunCache(site))
	return in, nil
}

// CrossingChange returns the first day of year, in loc and at site, on which the window starts or
// stops crossing midnight, and whether it crosses from then. One whose start passes its end is open
// until the next end, so its length jumps by about a day. It reports false when that never changes,
// as for a window of clock times. Days that aren't among Days, or when either edge doesn't happen,
// are left out.
func (w *Window) CrossingChange(year int, loc *time.Location, site *sun.Site) (day time.Time, crosses, ok bool, err error) {
	c, err := w.compile()
	if err != nil || !c.start.usesSun() && !c.end.usesSun() {
		return time.Time{}, false, false, err
	}
	suns := newSunCache(site)
	first := true
	var was time.Duration
	for d := time.Date(year, time.January, 1, 12, 0, 0, 0, loc); d.Year() == year; d = d.AddDate(0, 0, 1) {
		start, ok := c.start.on(d.Year(), d.Month(), d.Day(), loc, suns)
		if !ok || len(c.days) > 0 && !slices.Contains(c.days, start.In(loc).Weekday()) {
			continue
		}
		end, ok := c.endAfter(start, loc, suns)
		if !ok {
			continue
		}
		open := end.Sub(start)
		if !first && (open-was > crossingJump || was-open > crossingJump) {
			return time.Date(year, d.Month(), d.Day(), 0, 0, 0, 0, loc), open > was, true, nil
		}
		first, was = false, open
	}
	return time.Time{}, false, false, nil
}

// crossingJump is more than a window's length moves from one day to the next as the sun does, or as
// the clocks change, and less than the day it moves when it starts or stops crossing midnight.
const crossingJump = 12 * time.Hour

func windowTime(t Timer) (timeTrigger, error) {
	tt, err := compileTimer(t)
	if err == nil && len(tt.days) > 0 {
		return tt, errors.New("days belong on the window")
	}
	return tt, err
}

// Hold keeps a capability at Value while its Window is open and When is true. It needs at least
// one of them, or else a Budget, which is then the only one.
type Hold struct {
	Device string
	// Devices are a group's members, which the hold writes as one, keeping one delay and latch.
	Devices []string
	Room    string
	// DeviceTypes limits a room's hold to devices of these types, as on a Set, and Except leaves out
	// the devices named, which have decisions of their own.
	DeviceTypes []devicetype.Type
	Except      []string
	Capability  string
	// Value is a bool, a number or one of the capability's names.
	Value    any
	Priority Priority
	// Window, if set, must be open.
	Window *Window
	// When, if set, must be true. It's looked at on every device change and every minute.
	When              Condition
	OnDelay, OffDelay time.Duration
	// OffUntil, if set, keeps the hold active past its OffDelay until the next time it names.
	OffUntil Timer
	// Latch keeps the hold active once it starts, until a Release, or Until. It needs When.
	Latch bool
	// Until, if set, ends a latch when it's true. It's looked at as When is.
	Until Condition
	// WhyNot, if set, says why the hold is inactive, for OnWhyNot. It's called when When or Window
	// is known to be false.
	WhyNot func(Vars) string
	// Budget, if set, plans when the hold is active each day. Its target and value are the hold's.
	// With When, it's active only in a planned slot while When is true too.
	Budget *schedule.Spec
	// Follow, if set, is the hold's value, worked out from the home on every look: the hold is
	// active while it returns no error, which says why not, and holds the value rounded to Step, or
	// the capability's own step when Step is zero, within the capability's bounds. It writes again
	// only when the rounded value changes. Value is unused.
	Follow func(Vars) (float64, error)
	Step   float64
	// Generation is the rule's version, as on a Trigger. Zero means 1.
	Generation int64
}

// checkTarget checks what a hold writes: a device, a group's members or a room's devices.
func checkTarget(h Hold) []error {
	var errs []error
	if btoi(h.Device != "")+btoi(h.Room != "")+btoi(len(h.Devices) > 0) != 1 {
		errs = append(errs, errors.New("hold: exactly one of device, devices or room is required"))
	}
	if len(h.Except) > 0 && h.Room == "" {
		errs = append(errs, errors.New("hold: except needs a room"))
	}
	if err := checkTypes(h.Room, h.DeviceTypes); err != nil {
		errs = append(errs, fmt.Errorf("hold: %w", err))
	}
	return errs
}

// NewHold compiles a hold written in Go. It reports every problem.
func NewHold(key ident.ID, h Hold) (*Compiled, error) {
	c := &Compiled{Key: key, Generation: max(h.Generation, 1), Mode: ModeSingle}
	c.hold = &hold{
		device: h.Device, devices: slices.Clone(h.Devices), room: h.Room, types: slices.Clone(h.DeviceTypes),
		except: slices.Clone(h.Except), capability: h.Capability, priority: h.Priority,
		when:    guarded(h.When),
		onDelay: h.OnDelay, offDelay: h.OffDelay, latch: h.Latch, until: guarded(h.Until), whyNot: h.WhyNot,
	}
	errs := checkTarget(h)
	if h.Follow != nil {
		step, err := followStep(h.Capability, h.Step)
		if err != nil {
			errs = append(errs, fmt.Errorf("hold: %w", err))
		}
		c.hold.follow, c.hold.followStep = guardedFollow(h.Follow), step
	} else {
		v, err := writableValue(h.Capability, h.Value)
		if err != nil {
			errs = append(errs, fmt.Errorf("hold: %w", err))
		}
		c.hold.value = v
	}
	if err := checkPriority(h.Priority); err != nil {
		errs = append(errs, err)
	}
	delays := h.OnDelay != 0 || h.OffDelay != 0 || h.OffUntil != nil
	switch {
	case h.Follow != nil:
		if h.Budget != nil || h.Window != nil || h.When != nil || delays || h.Latch {
			errs = append(errs, errors.New("hold: follow must be the only condition"))
		}
	case h.Budget != nil:
		if h.Window != nil || delays || h.Latch {
			errs = append(errs, errors.New("hold: a budget's only other condition is when"))
		}
		spec := *h.Budget
		spec.Device, spec.Capability, spec.Value = h.Device, h.Capability, h.Value
		c.hold.budget = &budgetHold{
			compile: func(e *control.Entry) (*schedule.Budget, error) { return schedule.CompileSpec(spec, e) },
		}
	case h.Window == nil && h.When == nil:
		errs = append(errs, errors.New("hold: a window or when is required"))
	}
	if h.Latch && h.When == nil {
		errs = append(errs, errors.New("hold: latch needs when"))
	}
	if h.Until != nil && !h.Latch {
		errs = append(errs, errors.New("hold: until needs a latch"))
	}
	if h.Window != nil {
		win, err := h.Window.compile()
		if err != nil {
			errs = append(errs, fmt.Errorf("hold.window: %w", err))
		}
		c.hold.window = win
	}
	if h.OnDelay < 0 {
		errs = append(errs, errors.New("hold: onDelay must not be negative"))
	}
	if h.OffDelay < 0 {
		errs = append(errs, errors.New("hold: offDelay must not be negative"))
	}
	until, err := offUntil(h.OffUntil)
	if err != nil {
		errs = append(errs, fmt.Errorf("hold.offUntil: %w", err))
	}
	c.hold.offUntil = until
	return c, errors.Join(errs...)
}

// offUntil compiles an OffUntil, which is nil for none.
func offUntil(t Timer) (*timeTrigger, error) {
	if t == nil {
		return nil, nil
	}
	tt, err := windowTime(t)
	if err != nil {
		return nil, err
	}
	return &tt, nil
}

// CheckTime says what's wrong with t as a time of day with no days, as a Window's edge and an
// OffUntil are.
func CheckTime(t Timer) error {
	_, err := windowTime(t)
	return err
}
