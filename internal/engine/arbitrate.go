package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
)

// ControlState is what a Device's arbiters remember, by capability.
type ControlState map[string]control.State

// ControlStates keeps each Device's ControlState.
type ControlStates = States[ControlState]

// unreadableStates is States that can tell a state it can't read from one that isn't there.
type unreadableStates interface {
	Unreadable(key ident.ID) error
}

// UnreadableClaims is who holds a device whose saved claims can't be read.
const UnreadableClaims = "an unreadable claim record"

// allLevels is a release of every claim, whatever its level.
const allLevels = control.LevelDefault

// Sources of claims that aren't Rules.
const (
	// SourceDevice is a change the engine didn't write, as from a wall switch.
	SourceDevice = control.SourceDevice
	// SourceMatter is a change a Matter bridge announced writing, for a Matter controller such as
	// the Home app.
	SourceMatter = control.SourceMatter
	// SourceCommand is a change oikade asked for.
	SourceCommand = control.SourceCommand
	// rulePrefix starts a Rule's source, Rule/<key>.
	rulePrefix = control.SourceRule
)

// bridgeSlack is how much longer than a capability's settle a bridge's or a command's write is
// waited for: after it announces a write, the device's change to that value is taken as the write.
// It allows for slow plugins and for a report held back while the write settles, so it's 30 s for a
// capability that settles in the default 5 s.
const bridgeSlack = 25 * time.Second

// bridgeWrite is a write a Matter bridge or an oikade command announced, waiting for the device to
// report it until it expires. Until it has settled, the device's other reports are it catching up,
// as for the engine's own writes.
type bridgeWrite struct {
	source           string
	value            float64
	settled, expires time.Time
}

// arb is one arbitrated capability. Use it with e.mu held.
type arb struct {
	spec control.Entry
	a    *control.Arbiter
	// d is the last decision.
	d control.Decision
	// due is a decision to write, waiting for flushWrites to send it with the rest of its device's.
	// writing is true while it's being written, and pending asks for another decision when it ends.
	due, writing, pending bool
	// wrote is when the engine last wrote the device, and retry when to try a failed write again.
	wrote, retry time.Time
	// seen is the last report queued when that write started, and started the same for the write
	// under way. A report up to one is the device before that write, so it says nothing about it.
	seen, started uint64
	// before is set when a report from before the write under way differed from the device's
	// value, which is news only if the write fails.
	before bool
	// next is when the decision can next change without new input. Zero means never.
	next time.Time
	// dropped is set when a report was ignored while a write settled, so the device's value is
	// looked at again once it has.
	dropped bool
	// unconfirmed is a write the device is yet to report. lost is one its driver's last process may
	// have taken with it, so that the next report is what the device is, not somebody changing it.
	// A write that's taken ends it.
	unconfirmed, lost bool
	// away is set when the device has gone offline since the arbiter last looked, so it looks again
	// when it's back, and a write under way meanwhile may not have reached it.
	away bool
}

func ruleSource(name string) string { return rulePrefix + name }

func claimLevel(p Priority) control.Level {
	switch p {
	case PrioritySafety:
		return control.Safety
	case PriorityOverride:
		return control.Override
	}
	return control.Normal
}

// Arbitration decides arbitrated capabilities for an engine that runs none itself, as in your
// process, whose claims live in the host so they outlive it. Its methods may block, so the engine
// never calls them with its lock held.
type Arbitration interface {
	// Claim makes a claim, and reports false when the capability isn't arbitrated.
	Claim(ctx context.Context, dev ident.ID, name string, c control.Claim) bool
	// ReleaseClaim ends a source's claim, and reports false when the capability isn't arbitrated.
	ReleaseClaim(ctx context.Context, dev ident.ID, name, source string) bool
	// ReleaseClaims ends a source's claims below a level on every arbitrated capability.
	// allLevels means all of them.
	ReleaseClaims(ctx context.Context, source string, below control.Level) error
	// Claims makes and ends claims as one batch, and returns once they're saved. Every arbiter
	// they touch settles before any device is written, so each device's part is one set. It
	// returns the claims on capabilities that aren't arbitrated, by their place in changes.
	Claims(ctx context.Context, changes []ClaimChange) (unarbitrated []int, err error)
}

// ClaimChange is a claim made, or a source's claim ended, as part of a batch.
type ClaimChange struct {
	Device     ident.ID
	Capability string
	// Claim is the claim made, or nil when Source's claim ends.
	Claim  *control.Claim
	Source string
}

// claimBatch gathers the claims and ends that one write group's hold writes make in a look, so
// they settle together. A group's writes run one after another, so it needs no lock.
type claimBatch struct {
	changes []ClaimChange
	// rules are the rule each claim is for, which must still be loaded when it's made, and writes
	// the hold write each change is for.
	rules  []ident.ID
	writes []*batchWrite
}

// batchWrite is a hold write's part of a batch. failed says a claim of its that wasn't arbitrated
// failed when it was written instead.
type batchWrite struct {
	failed bool
}

// inBatch is a hold write's batch, in its context.
type inBatch struct {
	b *claimBatch
	w *batchWrite
}

func (in inBatch) add(rule ident.ID, c ClaimChange) {
	in.b.changes = append(in.b.changes, c)
	in.b.rules = append(in.b.rules, rule)
	in.b.writes = append(in.b.writes, in.w)
}

type batchKey struct{}

// withBatch is ctx gathering the claims a hold write makes under it into b, for w, rather than
// making each at once.
func withBatch(ctx context.Context, b *claimBatch, w *batchWrite) context.Context {
	return context.WithValue(ctx, batchKey{}, inBatch{b: b, w: w})
}

func batchOf(ctx context.Context) (inBatch, bool) {
	in, ok := ctx.Value(batchKey{}).(inBatch)
	return in, ok
}

// ControlChanged implements hub.ControlWatcher: Run looks at the device's arbiters again.
func (e *Engine) ControlChanged(dev ident.ID) {
	if e.Arbitration != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.controlDue[dev] = true
	e.signal()
}

// Discovered implements driver.Sink: an arbitrated device its driver has found can be written, now
// rather than whenever a write that failed was due to be tried again. A device is discovered again
// when it moves room or changes type, which a hold's when may read, so those look again too.
func (e *Engine) Discovered(dev ident.ID, _ driver.Info) {
	e.membersChanged(dev)
	if snap, ok := e.Store.Get(dev); ok && len(snap.Control) > 0 {
		e.mu.Lock()
		for _, ar := range e.arbs[dev] {
			ar.retry = time.Time{}
		}
		e.mu.Unlock()
		e.ControlChanged(dev)
	}
}

// DriverReturned says a driver has a new process. A write its last one took but hadn't reported may
// have died with it, so the device is what it last reported, and what the new process reports next
// isn't an outside change. Either way the arbiter writes again if that's wrong, once the device has
// reported: a report of what the store already holds changes nothing, so it can't wait for one.
func (e *Engine) DriverReturned(instance driver.InstanceKey) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for dev, arbs := range e.arbs {
		snap, ok := e.Store.Get(dev)
		if !ok || snap.Instance != instance {
			continue
		}
		for name, ar := range arbs {
			if ar.unconfirmed {
				ar.lose(snap, name)
			}
		}
	}
}

// lose says a write the device hasn't reported may never have reached it: the device is what it
// last reported, and its next report isn't somebody changing it. The arbiter writes again if that's
// wrong. Call with e.mu held.
func (ar *arb) lose(snap hub.Snapshot, name string) {
	ar.unconfirmed, ar.lost, ar.dropped = false, true, false
	if v, reported := snap.Value(name); reported {
		ar.a.Wrote(capability.Float(v))
	}
}

// colorShown is a report of the colour a light shows, from a report that changed any of its parts.
// Its parts aren't arbitrated: its colour is.
func (e *Engine) colorShown(dev ident.ID, changes []driver.Update) (driver.Update, bool) {
	if !slices.ContainsFunc(changes, func(u driver.Update) bool { return capability.PartOf(u.Capability) == capability.Color }) {
		return driver.Update{}, false
	}
	snap, ok := e.Store.Get(dev)
	if !ok {
		return driver.Update{}, false
	}
	c, ok := capability.Shown(snap.Values)
	return driver.Update{Device: dev, Capability: capability.Color, Value: c}, ok
}

// ColorFit is what a light can show of a colour: a white within its range of colour temperature,
// and on a light without one, that white's colour, and a colour the nearest inside its gamut.
func ColorFit(info driver.Info) control.Fit {
	return func(v float64) (float64, control.Limit) {
		c, ok := capability.ColorOf(v)
		if !ok {
			return v, control.NoLimit
		}
		c = capability.ForLight(info.Capabilities, c)
		if fitted, outside := capability.InGamut(info.Gamut, c); outside {
			return fitted.Float(), control.Gamut
		}
		r, ranged := info.Ranges[capability.ColorTemperature]
		if !c.White || !ranged {
			return c.Float(), control.NoLimit
		}
		k, limit := control.Within(r)(c.Kelvin)
		return capability.White(k).Float(), limit
	}
}

// set writes a device's set as it takes it (Expand).
func (e *Engine) set(ctx context.Context, dev ident.ID, writes ...driver.Write) error {
	if !slices.ContainsFunc(writes, func(w driver.Write) bool { return w.Capability == capability.Color }) {
		return e.Setter.Set(ctx, dev, writes...)
	}
	snap, _ := e.Store.Get(dev)
	out, err := Expand(dev, snap.Info.Capabilities, writes)
	if err != nil {
		return err
	}
	return e.Setter.Set(ctx, dev, out...)
}

// Expand is a set as a device with these capabilities takes it: a colour as its parts
// (capability.Parts). A colour it can't show is an error.
func Expand(dev ident.ID, capabilities []string, writes []driver.Write) ([]driver.Write, error) {
	out := make([]driver.Write, 0, len(writes)+1)
	for _, w := range writes {
		c, ok := w.Value.(capability.LightColor)
		switch {
		case w.Capability != capability.Color || !ok:
			out = append(out, w)
			continue
		case !capability.Takes(capabilities, capability.Color, c):
			return nil, fmt.Errorf("%s has no hue, so it shows no %v", dev.Name, c)
		}
		for _, p := range capability.Parts(capabilities, c) {
			out = append(out, driver.Write{Capability: p.Capability, Value: p.Value, By: w.By})
		}
	}
	return out, nil
}

// offline says the device's driver has said it can't reach it. A driver that never says counts as
// reaching it.
func offline(snap hub.Snapshot) bool { return snap.Online != nil && !*snap.Online }

// availabilityChanged keeps a device's arbiters to what reaches it. A write it hasn't reported when
// it goes offline is lost: a plugin publishes the command and nobody hears whether the device took
// it. Nothing is written while it's away, and its arbiters decide again when it's back, so what
// they want is written then. Call it after the store has the device's availability.
func (e *Engine) availabilityChanged(dev ident.ID, online bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	arbs := e.arbs[dev]
	if !online {
		snap, _ := e.Store.Get(dev)
		lost := false
		for name, ar := range arbs {
			ar.away = true
			// A report held back while the write settles may be somebody changing it: decide
			// looks at it once the write has settled, as before.
			if ar.unconfirmed && !ar.dropped {
				ar.lose(snap, name)
				lost = true
			}
		}
		if lost {
			e.markSave(dev)
			e.reportControl(dev)
		}
		return
	}
	// Plugins say online again with every read, so only an arbiter that saw it go looks again. One
	// still writing looks once its write ends.
	for _, ar := range arbs {
		if ar.away && !ar.writing {
			ar.away = false
			e.controlDue[dev] = true
		}
	}
	if e.controlDue[dev] {
		e.signal()
	}
}

// ensure creates or updates the device's arbiters from its control entries, and drops those
// whose entry has gone. Call with e.mu held.
func (e *Engine) ensure(dev ident.ID) {
	snap, ok := e.Store.Get(dev)
	if !ok {
		// The device left the store, as when it moves between driver instances. Its arbiters go,
		// but their saved state stays for when it comes back.
		for name := range e.arbs[dev] {
			e.dropArb(dev, name, false)
		}
		return
	}
	arbs := e.arbs[dev]
	if arbs == nil {
		arbs = map[string]*arb{}
		e.arbs[dev] = arbs
	}
	var saved ControlState
	loaded := false
	for _, c := range snap.Control {
		old := arbs[c.Capability]
		if old != nil && old.spec.Equal(c) {
			continue
		}
		settings, err := ControlSettings(c, e.Location)
		if err != nil {
			// The capability stays unarbitrated.
			e.Log.Info("Ignored invalid control entry", "device", ref(dev), "err", err)
			e.dropArb(dev, c.Capability, true)
			continue
		}
		var st control.State
		if old != nil {
			st = old.a.State()
		} else {
			if !loaded {
				if err := e.unreadableClaims(dev); err != nil {
					// It may hold a Safety claim, so it stays, and no arbiter starts empty to save
					// over it. UnreadableClaim refuses writes in the meantime.
					e.Log.Error("Refused writes to a device whose claims can't be read", "err", err, "device", ref(dev))
					return
				}
				saved, _ = e.Controls.Get(dev)
				loaded = true
			}
			st = saved[c.Capability]
		}
		a, err := control.New(settings, e.Clock, st)
		if err != nil {
			e.Log.Error("Failed to start arbiter", "err", err, "device", ref(dev), "capability", c.Capability)
			e.dropArb(dev, c.Capability, true)
			continue
		}
		ar := &arb{spec: c, a: a}
		switch {
		case old != nil:
			// A write in progress finishes on the new arbiter.
			ar.writing, ar.pending, ar.wrote, ar.retry, ar.dropped = old.writing, old.pending, old.wrote, old.retry, old.dropped
			ar.seen, ar.started, ar.before = old.seen, old.started, old.before
			ar.unconfirmed, ar.lost, ar.away = old.unconfirmed, old.lost, old.away
		case st.Known:
			// Started from what was saved, as after the host starts: the device may have changed
			// meanwhile, so its first report is what it is now, not an outside change, as when its
			// driver returns (DriverReturned). The arbiter writes again if that's wrong.
			if v, reported := snap.Value(c.Capability); reported {
				a.Wrote(capability.Float(v))
			} else {
				ar.lost = true
			}
		}
		arbs[c.Capability] = ar
	}
	for name := range arbs {
		if !snap.Controls(name) {
			e.dropArb(dev, name, true)
		}
	}
	if len(arbs) == 0 {
		delete(e.arbs, dev)
	}
}

// dropArb forgets an arbiter. forget also drops its saved state, as when its control entry has
// gone. Call with e.mu held.
func (e *Engine) dropArb(dev ident.ID, name string, forget bool) {
	if _, ok := e.arbs[dev][name]; !ok {
		return
	}
	delete(e.arbs[dev], name)
	e.metrics.controlLevel.Delete(ref(dev), name)
	if len(e.arbs[dev]) == 0 {
		delete(e.arbs, dev)
	}
	if forget {
		e.markSave(dev)
	}
	e.reportControl(dev)
}

// markSave asks saveControls to save the device's arbiters. Call with e.mu held.
func (e *Engine) markSave(dev ident.ID) {
	e.saveDue[dev] = true
	e.askSave()
}

// syncControls brings the device's arbiters up to date with its control entries and decides
// each. Call with e.mu held.
func (e *Engine) syncControls(dev ident.ID) {
	e.ensure(dev)
	for name, ar := range e.arbs[dev] {
		e.decide(dev, name, ar)
	}
}

// arbiter returns the capability's arbiter, or nil when it isn't arbitrated. Call with e.mu held.
func (e *Engine) arbiter(dev ident.ID, name string) *arb {
	if ar := e.arbs[dev][name]; ar != nil {
		return ar
	}
	if snap, ok := e.Store.Get(dev); !ok || !snap.Controls(name) {
		return nil
	}
	e.ensure(dev)
	return e.arbs[dev][name]
}

// decide works out what the device should be, and leaves a write due for flushWrites. Call with
// e.mu held, and flushWrites once whatever is deciding has settled every arbiter it touches.
func (e *Engine) decide(dev ident.ID, name string, ar *arb) {
	if ar.writing {
		ar.pending = true
		return
	}
	// A later decision in the same batch may find nothing to write.
	ar.due = false
	now := e.Clock.Now()
	snap, ok := e.Store.Get(dev)
	v, reported := snap.Value(name)
	switch st := ar.a.State(); {
	case ok && reported && !st.Known:
		// The device reported before the arbiter knew it, as on a first start.
		ar.a.Wrote(capability.Float(v))
	case ar.dropped && !now.Before(e.settles(dev, name, ar)):
		// A report ignored while the write settled may have been a real change.
		ar.dropped = false
		if f := capability.Float(v); reported && !capability.Near(name, f, st.Value) {
			e.recordOutside(dev, name, ar, f)
		}
	}
	// The engine writes only to a device its driver has reported, so it reads the range from that
	// report, not the registry's copy.
	ar.a.Takes(nil)
	if r, ranged := snap.Info.Ranges[name]; ranged {
		ar.a.Covers(&r)
	} else if name == capability.Color {
		ar.a.Fits(ColorFit(snap.Info))
		ar.a.Takes(func(v float64) bool {
			c, _ := capability.ColorOf(v)
			return capability.Takes(snap.Info.Capabilities, capability.Color, c)
		})
	} else {
		ar.a.Covers(nil)
	}
	d := ar.a.Decide()
	ar.d, ar.next = d, d.Next
	if ar.dropped {
		ar.next = earliestOf(ar.next, e.settles(dev, name, ar))
	}
	e.markSave(dev)
	e.reportControl(dev)
	if !d.Write {
		return
	}
	switch {
	case !ok || !snap.Discovered || !snap.Info.Found:
		// Its driver can't take a write yet. Discovered decides again.
		return
	case now.Before(ar.retry):
		ar.next = earliestOf(ar.next, ar.retry)
		return
	case offline(snap):
		// availabilityChanged decides again when it's back.
		ar.away = true
		return
	}
	ar.due = true
	e.writesDue[dev] = true
	// Run sends it, should whatever decided not.
	e.signal()
}

// writer is whose write a decision is: a rule's, when its claim won. A decision no rule's claim
// won, the default's or an outside change's, is nobody's write but arbitration's own.
func writer(source string) string {
	if !strings.HasPrefix(source, rulePrefix) {
		return ""
	}
	return source
}

// earliestOf returns the earlier of two times, where zero means none.
func earliestOf(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// controlWrite is one arbiter's decision in a device's set.
type controlWrite struct {
	name  string
	ar    *arb
	value float64
}

// flushWrites sends the writes decisions have left due: one set to each device, of its arbiters
// that have a write due and aren't writing. Call with e.mu held, once whatever decided has settled
// every arbiter it touches, so a device's part of it goes as one change.
func (e *Engine) flushWrites() {
	ctx := e.writeCtx
	seen := e.queued.Load()
	for dev := range e.writesDue {
		var writes []controlWrite
		for name, ar := range e.arbs[dev] {
			if ar.due && !ar.writing {
				ar.due, ar.writing, ar.started = false, true, seen
				writes = append(writes, controlWrite{name: name, ar: ar, value: ar.d.Value})
			}
		}
		if len(writes) == 0 {
			continue
		}
		slices.SortFunc(writes, func(a, b controlWrite) int { return strings.Compare(a.name, b.name) })
		set := make([]driver.Write, len(writes))
		for i, w := range writes {
			set[i] = driver.Write{Capability: w.name, Value: ValueOf(w.name, w.value), By: writer(w.ar.d.Source)}
		}
		e.goBusy(func() { e.writeControl(ctx, dev, set, writes) })
	}
	clear(e.writesDue)
}

// writeControl writes a device's decisions as one set, each for the claim source that won it,
// records them, and decides again. Only the write is the winners': the next decision may be
// anyone's.
func (e *Engine) writeControl(ctx context.Context, dev ident.ID, set []driver.Write, writes []controlWrite) {
	err := e.set(ctx, dev, set...)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		names := make([]string, len(writes))
		for i, w := range writes {
			names[i] = w.name
		}
		e.Log.Error("Failed to write arbitrated capabilities", "err", err, "device", ref(dev), "capabilities", names)
	}
	now := e.Clock.Now()
	for _, w := range writes {
		w.ar.writing = false
		// An edited control entry replaced the arbiter meanwhile: the write is its.
		cur := e.arbs[dev][w.name]
		if cur == nil {
			continue
		}
		cur.writing = false
		went, before := cur.away, cur.before
		cur.away, cur.before = false, false
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			cur.retry = now.Add(retryFailed)
			cur.dropped = cur.dropped || before
		} else {
			cur.a.Wrote(w.value)
			cur.wrote, cur.retry, cur.seen = now, time.Time{}, cur.started
			cur.unconfirmed, cur.lost = true, false
			if went && !cur.dropped {
				snap, _ := e.Store.Get(dev)
				cur.lose(snap, w.name)
			}
		}
		cur.pending = false
		e.decide(dev, w.name, cur)
	}
	e.flushWrites()
	e.signal()
}

// ValueOf turns an arbiter value into the capability's value.
func ValueOf(name string, v float64) any {
	spec, _ := capability.Lookup(name)
	switch spec.Kind {
	case capability.KindBool:
		return v != 0
	case capability.KindName:
		if n, ok := capability.NameOf(name, v); ok {
			return n
		}
	case capability.KindColor:
		if c, ok := capability.ColorOf(v); ok {
			return c
		}
	}
	return v
}

// outside records a reported value on an arbitrated capability, from the report queue numbered
// seq. A value the engine didn't write is an outside change, and no value isn't one. Call with e.mu
// held.
func (e *Engine) outside(u driver.Update, seq uint64) {
	if u.Value == nil {
		return
	}
	ar := e.arbs[u.Device][u.Capability]
	if ar == nil {
		if !e.controlDue[u.Device] {
			return
		}
		// The device's arbiters are due to be set up: do it now, so this report counts.
		if ar = e.arbiter(u.Device, u.Capability); ar == nil {
			return
		}
	}
	v := capability.Float(u.Value)
	st := ar.a.State()
	switch {
	case !st.Known:
		// The first value seen is the device's, not a change.
		ar.a.Wrote(v)
	case seq <= ar.seen:
		// Should the device go before it reports the write, lose takes this as what it is.
		return
	case capability.Near(u.Capability, v, st.Value):
		// The write, or its rounding: the arbiter keeps what it wrote, so it doesn't write again.
		ar.unconfirmed, ar.lost = false, false
		return
	case ar.writing && seq <= ar.started:
		ar.before = true
		return
	case ar.lost && !ar.writing:
		ar.lost = false
		ar.a.Wrote(v)
	case ar.writing || e.settling(u.Device, u.Capability, ar, v):
		e.Log.Debug("Ignored report while a write settles", "device", u.Device, "capability", u.Capability, "value", u.Value)
		ar.dropped = true
		if !ar.writing {
			ar.next = earliestOf(ar.next, e.settles(u.Device, u.Capability, ar))
			e.signal()
		}
		return
	default:
		e.recordOutside(u.Device, u.Capability, ar, v)
	}
	e.decide(u.Device, u.Capability, ar)
	// The decision may end later, as an Override does after overrideHold.
	e.signal()
}

// settles is when the last write to a capability has settled: the engine's, or a bridge's or a
// command's on its way. Call with e.mu held.
func (e *Engine) settles(dev ident.ID, name string, ar *arb) time.Time {
	t := ar.wrote.Add(capability.SettleOf(name))
	if w, ok := e.bridgeWrites[dev][name]; ok && w.settled.After(t) {
		t = w.settled
	}
	return t
}

// settling says a report of v is the device catching up with a write: within the settle of the
// engine's last write, or of a bridge's write that v isn't, as a blind travels after a Home app
// slider. The report a bridge's write is waiting for counts at once. Call with e.mu held.
func (e *Engine) settling(dev ident.ID, name string, ar *arb, v float64) bool {
	now := e.Clock.Now()
	if now.Before(ar.wrote.Add(capability.SettleOf(name))) {
		return true
	}
	w, ok := e.bridgeWrites[dev][name]
	return ok && now.Before(w.settled) && !w.matches(name, v, now)
}

func (e *Engine) recordOutside(dev ident.ID, name string, ar *arb, v float64) {
	source := SourceDevice
	if w, ok := e.bridgeWrites[dev][name]; ok && w.matches(name, v, e.Clock.Now()) {
		// A report on the way, as while a dimmer ramps, leaves the write for the final value.
		e.forgetBridgeWrite(dev, name)
		source = w.source
	}
	if err := ar.a.Outside(source, v); err != nil {
		e.Log.Error("Failed to record outside change", "err", err, "device", ref(dev), "capability", name, "source", control.SourceRef(source))
	}
}

// MatterWrote records that a Matter bridge is writing value to an arbitrated capability, so the
// device's change to it is recorded as from Matter rather than the device. Bridges announce a
// write before making it, and the bus delivers in order, so this comes before the change.
func (e *Engine) MatterWrote(dev ident.ID, name string, value any) {
	e.bridgeWrote(SourceMatter, dev, name, value)
}

// ForgetMatterWrite undoes MatterWrote for a write that never reached the device, so the device's
// next report isn't taken for it.
func (e *Engine) ForgetMatterWrite(dev ident.ID, name string) {
	e.forgetWriteOf(SourceMatter, dev, name)
}

// ForgetCommandWrite undoes CommandWrote, as ForgetMatterWrite does MatterWrote.
func (e *Engine) ForgetCommandWrite(dev ident.ID, name string) {
	e.forgetWriteOf(SourceCommand, dev, name)
}

// forgetWriteOf forgets the write to a capability if it's still source's: one from elsewhere since
// is still on its way.
func (e *Engine) forgetWriteOf(source string, dev ident.ID, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if w, ok := e.bridgeWrites[dev][name]; ok && w.source == source {
		e.forgetBridgeWrite(dev, name)
	}
}

// CommandWrote records that oikade is writing value to an arbitrated capability, which
// counts as a person's change, like one from Matter.
func (e *Engine) CommandWrote(dev ident.ID, name string, value any) {
	e.bridgeWrote(SourceCommand, dev, name, value)
}

func (e *Engine) bridgeWrote(source string, dev ident.ID, name string, value any) {
	if !e.arbitrated(dev, name) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Clock.Now()
	// Writes nobody reported go once they're too old to match.
	for d, ws := range e.bridgeWrites {
		for n, w := range ws {
			if !now.Before(w.expires) {
				e.forgetBridgeWrite(d, n)
			}
		}
	}
	settle := capability.SettleOf(name)
	w := bridgeWrite{source: source, value: capability.Float(value), settled: now.Add(settle), expires: now.Add(settle + bridgeSlack)}
	if ar := e.arbs[dev][name]; ar != nil {
		if st := ar.a.State(); st.Known && w.matches(name, st.Value, now) {
			// The device already has it, so no change will come.
			e.forgetBridgeWrite(dev, name)
			return
		}
	}
	if e.bridgeWrites[dev] == nil {
		e.bridgeWrites[dev] = map[string]bridgeWrite{}
	}
	e.bridgeWrites[dev][name] = w
}

// matches reports whether a value reported at now is the write's.
func (w bridgeWrite) matches(name string, v float64, now time.Time) bool {
	return capability.Near(name, v, w.value) && now.Before(w.expires)
}

// forgetBridgeWrite drops a bridge's write. Call with e.mu held.
func (e *Engine) forgetBridgeWrite(dev ident.ID, name string) {
	delete(e.bridgeWrites[dev], name)
	if len(e.bridgeWrites[dev]) == 0 {
		delete(e.bridgeWrites, dev)
	}
}

// claim makes a Rule's claim on an arbitrated capability. It reports false when the capability
// isn't arbitrated, so the caller writes it as usual. A Rule that is no longer loaded, or a run
// that was cancelled, claims nothing.
func (e *Engine) claim(ctx context.Context, rule, dev ident.ID, name string, c control.Claim) bool {
	if e.Arbitration != nil {
		return e.claimElsewhere(ctx, rule, dev, name, c)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ar := e.arbiter(dev, name)
	if ar == nil {
		return false
	}
	if ctx.Err() != nil || e.rules[rule] == nil {
		return true
	}
	if in, ok := batchOf(ctx); ok {
		in.add(rule, ClaimChange{Device: dev, Capability: name, Claim: &c})
		return true
	}
	e.makeClaim(dev, name, ar, c)
	e.flushWrites()
	return true
}

// claimElsewhere is claim for an engine whose claims live in Arbitration.
func (e *Engine) claimElsewhere(ctx context.Context, rule, dev ident.ID, name string, c control.Claim) bool {
	if !e.arbitrated(dev, name) {
		return false
	}
	e.mu.Lock()
	loaded := e.rules[rule] != nil
	e.mu.Unlock()
	if ctx.Err() != nil || !loaded {
		return true
	}
	if in, ok := batchOf(ctx); ok {
		in.add(rule, ClaimChange{Device: dev, Capability: name, Claim: &c})
		return true
	}
	return e.Arbitration.Claim(ctx, dev, name, c)
}

// Claim makes a claim for a rule that runs elsewhere, as the host does for your process, and
// returns once it's saved, so a claim it reported survives a crash. ctx is the engine's, not the
// request's: the write it leads to outlives the request. It reports false when the capability isn't
// arbitrated.
func (e *Engine) Claim(ctx context.Context, dev ident.ID, name string, c control.Claim) (bool, error) {
	e.mu.Lock()
	ar := e.arbiter(dev, name)
	if ar == nil {
		e.mu.Unlock()
		return false, nil
	}
	e.makeClaim(dev, name, ar, c)
	e.markSave(dev)
	e.flushWrites()
	e.mu.Unlock()
	return true, e.flushControls(ctx, dev)
}

// makeClaim gives the arbiter a claim and decides again. Call with e.mu held.
func (e *Engine) makeClaim(dev ident.ID, name string, ar *arb, c control.Claim) {
	if err := ar.a.Claim(c); err != nil {
		e.Log.Error("Failed to claim", "err", err, "device", ref(dev), "capability", name, "source", control.SourceRef(c.Source))
		return
	}
	e.decide(dev, name, ar)
	e.signal()
}

// releaseClaim ends a source's claim on an arbitrated capability. It reports false when the
// capability isn't arbitrated.
func (e *Engine) releaseClaim(ctx context.Context, dev ident.ID, name, source string) bool {
	in, batched := batchOf(ctx)
	end := ClaimChange{Device: dev, Capability: name, Source: source}
	if e.Arbitration != nil {
		if !batched {
			return e.Arbitration.ReleaseClaim(ctx, dev, name, source)
		}
		if !e.arbitrated(dev, name) {
			return false
		}
		in.add(ident.ID{}, end)
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if batched {
		if e.arbiter(dev, name) == nil {
			return false
		}
		in.add(ident.ID{}, end)
		return true
	}
	ok := e.releaseHere(dev, name, source)
	e.flushWrites()
	return ok
}

// releaseHere ends a source's claim, and reports false when the capability isn't arbitrated. Call
// with e.mu held.
func (e *Engine) releaseHere(dev ident.ID, name, source string) bool {
	ar := e.arbiter(dev, name)
	if ar == nil {
		return false
	}
	ar.a.Release(source)
	e.decide(dev, name, ar)
	e.markSave(dev)
	e.signal()
	return true
}

// commit makes a batch's claims and ends together, so every arbiter they touch settles before any
// device is written. A claim for a rule that has gone meanwhile isn't made: its end has been. A
// claim on a capability that turns out not to be arbitrated, as when its device's claims can't be
// read, is returned as a write instead, as a single claim would be written, for the caller to send
// with its own.
func (e *Engine) commit(ctx context.Context, b *claimBatch) deviceWrites {
	sets := deviceWrites{}
	e.mu.Lock()
	var changes []ClaimChange
	var writes []*batchWrite
	for i, c := range b.changes {
		if c.Claim == nil || ctx.Err() == nil && e.rules[b.rules[i]] != nil {
			changes, writes = append(changes, c), append(writes, b.writes[i])
		}
	}
	if len(changes) == 0 {
		e.mu.Unlock()
		return sets
	}
	var unarbitrated []int
	if e.Arbitration == nil {
		unarbitrated = e.changeAll(changes)
		e.flushWrites()
		e.mu.Unlock()
	} else {
		e.mu.Unlock()
		var err error
		if unarbitrated, err = e.Arbitration.Claims(ctx, changes); err != nil {
			// The session has ended, and the next process starts from what's on disk.
			return sets
		}
	}
	// The batch's first claim on a capability is at the highest level.
	for _, i := range unarbitrated {
		if c := changes[i]; c.Claim != nil {
			sets.add(c.Device, driver.Write{Capability: c.Capability, Value: ValueOf(c.Capability, c.Claim.Value), By: c.Claim.Source}, writes[i])
		}
	}
	return sets
}

// deviceWrites are writes by device, each capability once, with the hold or flow writes each is for.
type deviceWrites map[ident.ID]*deviceSet

type deviceSet struct {
	writes []driver.Write
	owners []*batchWrite
}

// add adds w for owner, unless the device's set already has its capability.
func (d deviceWrites) add(dev ident.ID, w driver.Write, owner *batchWrite) {
	s := d[dev]
	if s == nil {
		s = &deviceSet{}
		d[dev] = s
	}
	if !slices.ContainsFunc(s.writes, func(had driver.Write) bool { return had.Capability == w.Capability }) {
		s.writes, s.owners = append(s.writes, w), append(s.owners, owner)
	}
}

// send sends each device its writes as one set, in the order of their refs, and tells the owners
// of a set that fails. It reports whether every set went, and failed hears each that didn't.
func (e *Engine) send(ctx context.Context, d deviceWrites, failed func(dev ident.ID, capabilities []string, err error)) bool {
	ok := true
	for _, dev := range slices.SortedFunc(maps.Keys(d), func(a, b ident.ID) int { return cmp.Compare(a.Name, b.Name) }) {
		if ctx.Err() != nil {
			return ok
		}
		s := d[dev]
		err := e.set(ctx, dev, s.writes...)
		if err == nil || ctx.Err() != nil {
			continue
		}
		ok = false
		names := make([]string, len(s.writes))
		for i, w := range s.writes {
			names[i] = w.Capability
		}
		failed(dev, names, err)
		for _, w := range s.owners {
			if w != nil {
				w.failed = true
			}
		}
	}
	return ok
}

// changeAll makes and ends claims, and returns those on capabilities that aren't arbitrated, by
// their place in changes. Call with e.mu held, and flushWrites after.
func (e *Engine) changeAll(changes []ClaimChange) []int {
	var unarbitrated []int
	for i, c := range changes {
		if !e.change(c) && c.Claim != nil {
			unarbitrated = append(unarbitrated, i)
		}
	}
	return unarbitrated
}

// change makes or ends a claim, and reports false when the capability isn't arbitrated. Call with
// e.mu held, and flushWrites after.
func (e *Engine) change(c ClaimChange) bool {
	if c.Claim == nil {
		return e.releaseHere(c.Device, c.Capability, c.Source)
	}
	ar := e.arbiter(c.Device, c.Capability)
	if ar == nil {
		return false
	}
	e.makeClaim(c.Device, c.Capability, ar, *c.Claim)
	e.markSave(c.Device)
	return true
}

// Claims makes and ends claims for rules that run elsewhere, as one batch, as the host does for
// your process: every arbiter they touch settles before any device is written, so each device's
// part is one set. It returns once they're saved, with the claims on capabilities that aren't
// arbitrated, by their place in changes. ctx is the engine's, as with Claim.
func (e *Engine) Claims(ctx context.Context, changes []ClaimChange) ([]int, error) {
	e.mu.Lock()
	unarbitrated := e.changeAll(changes)
	e.flushWrites()
	e.mu.Unlock()
	var changed []ident.ID
	for i, c := range changes {
		if !slices.Contains(unarbitrated, i) {
			changed = append(changed, c.Device)
		}
	}
	if len(changed) == 0 {
		return unarbitrated, nil
	}
	return unarbitrated, e.flushControls(ctx, changed...)
}

// ReleaseClaim ends a source's claim for a rule that runs elsewhere, and returns once that's saved.
// ctx is the engine's, as with Claim. It reports false when the capability isn't arbitrated.
func (e *Engine) ReleaseClaim(ctx context.Context, dev ident.ID, name, source string) (bool, error) {
	e.mu.Lock()
	ok := e.releaseHere(dev, name, source)
	e.flushWrites()
	e.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, e.flushControls(ctx, dev)
}

// ReleaseClaims ends a source's claims below a level on every arbitrated capability, for a rule
// that runs elsewhere, and returns once that's saved. ctx is the engine's, as with Claim.
func (e *Engine) ReleaseClaims(ctx context.Context, source string, below control.Level) error {
	e.mu.Lock()
	changed := e.releaseSource(source, below)
	e.flushWrites()
	e.mu.Unlock()
	if len(changed) == 0 {
		return nil
	}
	return e.flushControls(ctx, changed...)
}

// endClaims ends a source's claims below a level, here or in Arbitration. A failure there has ended
// the session, and the next process starts from what's on disk. Call without e.mu held.
func (e *Engine) endClaims(ctx context.Context, source string, below control.Level) error {
	if e.Arbitration != nil {
		return e.Arbitration.ReleaseClaims(ctx, source, below)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.releaseSource(source, below)
	e.flushWrites()
	return nil
}

// ReleaseFlow ends a flow's claims, whichever of its runs made them, but for Safety ones. They end
// only by an explicit release, so a failed notification can't reopen a valve.
func (e *Engine) ReleaseFlow(ctx context.Context, key ident.ID) error {
	return e.endClaims(ctx, ruleSource(key.Name), control.Safety)
}

// ReleaseRule ends the claims of a rule that runs elsewhere, but for Safety ones, as ReleaseFlow
// does, and returns once that's saved. ctx is the engine's, as with Claim.
func (e *Engine) ReleaseRule(ctx context.Context, key ident.ID) error {
	return e.ReleaseClaims(ctx, ruleSource(key.Name), control.Safety)
}

// ForgetDevice ends what's on record for a device that has left the store for good: its arbiters,
// and the saved claims that would otherwise wait for the next device of that name. It returns once
// that's on disk.
func (e *Engine) ForgetDevice(ctx context.Context, dev ident.ID) error {
	e.mu.Lock()
	e.ensure(dev)
	e.mu.Unlock()
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if err := e.Controls.Delete(ctx, dev); err != nil {
		return err
	}
	delete(e.savedControls, dev)
	return nil
}

func (e *Engine) unreadableClaims(dev ident.ID) error {
	if s, ok := e.Controls.(unreadableStates); ok {
		return s.Unreadable(dev)
	}
	return nil
}

// UnreadableClaim is the Safety claim a device's saved claims count as while they can't be read,
// because they might be one. It holds the whole device until they can be, or ForgetDevice clears
// them.
func (e *Engine) UnreadableClaim(dev ident.ID) (control.Claim, bool) {
	if e.unreadableClaims(dev) == nil {
		return control.Claim{}, false
	}
	return control.Claim{Source: UnreadableClaims, Level: control.Safety}, true
}

// SavedClaims returns the live claims on record for a device with no arbiters, such as one the host
// hasn't heard from.
func (e *Engine) SavedClaims(dev ident.ID) []control.Claim {
	if c, ok := e.UnreadableClaim(dev); ok {
		return []control.Claim{c}
	}
	saved, ok := e.Controls.Get(dev)
	if !ok {
		return nil
	}
	now := e.Clock.Now()
	var claims []control.Claim
	for _, st := range saved {
		for _, c := range st.Claims {
			if c.Expires.IsZero() || c.Expires.After(now) {
				claims = append(claims, c)
			}
		}
	}
	return claims
}

// SavedSafety finds a Safety claim on record against value, for a capability with no arbiter yet.
func (e *Engine) SavedSafety(dev ident.ID, name string, value float64) (control.Claim, bool) {
	if c, ok := e.UnreadableClaim(dev); ok {
		return c, true
	}
	saved, ok := e.Controls.Get(dev)
	if !ok {
		return control.Claim{}, false
	}
	now := e.Clock.Now()
	for _, c := range saved[name].Claims {
		if c.Level == control.Safety && c.Value != value && (c.Expires.IsZero() || c.Expires.After(now)) {
			return c, true
		}
	}
	return control.Claim{}, false
}

type ClaimedCapability struct {
	Device     string
	Capability string
}

// SourceClaims returns what a source holds claims on, below a level.
func (e *Engine) SourceClaims(source string, below control.Level) []ClaimedCapability {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureDue()
	var claimed []ClaimedCapability
	for dev, arbs := range e.arbs {
		for name, ar := range arbs {
			if slices.ContainsFunc(ar.a.State().Claims, func(c control.Claim) bool {
				return c.Source == source && c.Level < below
			}) {
				claimed = append(claimed, ClaimedCapability{Device: dev.Name, Capability: name})
			}
		}
	}
	return claimed
}

func (e *Engine) ClaimOf(dev ident.ID, name, source string) (control.Claim, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ar := e.arbiter(dev, name)
	if ar == nil {
		return control.Claim{}, false
	}
	i := slices.IndexFunc(ar.a.State().Claims, func(c control.Claim) bool { return c.Source == source })
	if i < 0 {
		return control.Claim{}, false
	}
	return ar.a.State().Claims[i], true
}

// ensureDue loads the arbiters of devices the engine has yet to look at. They stay due, because
// that's still to do. Call with e.mu held.
func (e *Engine) ensureDue() {
	for dev := range e.controlDue {
		e.ensure(dev)
	}
}

// RuleClaims returns the rules holding claims, each with the highest level it holds.
// It counts devices the engine has yet to look at, whose claims are still only on disk.
func (e *Engine) RuleClaims() map[string]control.Level {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureDue()
	held := map[string]control.Level{}
	for _, arbs := range e.arbs {
		for _, ar := range arbs {
			for _, c := range ar.a.State().Claims {
				if rule, ok := strings.CutPrefix(c.Source, rulePrefix); ok && c.Level >= held[rule] {
					held[rule] = c.Level
				}
			}
		}
	}
	for _, dev := range e.savedDevices() {
		for _, c := range e.SavedClaims(dev) {
			if rule, ok := strings.CutPrefix(c.Source, rulePrefix); ok && c.Level >= held[rule] {
				held[rule] = c.Level
			}
		}
	}
	return held
}

// savedDevices are the devices with claims on record and no arbiters, whose driver hasn't
// attached, so that the claims are only on disk. Call with e.mu held.
func (e *Engine) savedDevices() []ident.ID {
	listed, ok := e.Controls.(interface {
		Names() ([]string, error)
	})
	if !ok {
		return nil
	}
	names, err := listed.Names()
	if err != nil {
		e.Log.Error("Failed to list saved claims", "err", err)
		return nil
	}
	var devices []ident.ID
	for _, name := range names {
		dev := ident.ID{Name: name}
		if len(e.arbs[dev]) == 0 {
			devices = append(devices, dev)
		}
	}
	return devices
}

// endSaved ends a source's claims that are only on disk. A device whose record can't be read is
// left alone: what's in it isn't known.
func (e *Engine) endSaved(ctx context.Context, source string) error {
	e.mu.Lock()
	devices := e.savedDevices()
	e.mu.Unlock()
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	var errs []error
	for _, dev := range devices {
		saved, ok := e.Controls.Get(dev)
		if !ok {
			continue
		}
		changed := false
		for name, st := range saved {
			kept := slices.DeleteFunc(slices.Clone(st.Claims), func(c control.Claim) bool { return c.Source == source })
			if len(kept) != len(st.Claims) {
				st.Claims, changed = kept, true
				saved[name] = st
			}
		}
		if changed {
			errs = append(errs, e.Controls.Put(ctx, dev, saved))
		}
	}
	return errors.Join(errs...)
}

// EndRule ends every claim of a rule that no longer exists, Safety ones included, as Remove does
// for one in this engine. It returns once that's saved. ctx is the engine's, as with Claim.
func (e *Engine) EndRule(ctx context.Context, rule string) error {
	e.mu.Lock()
	e.ensureDue()
	e.mu.Unlock()
	if err := e.ReleaseClaims(ctx, ruleSource(rule), allLevels); err != nil {
		return err
	}
	return e.endSaved(ctx, ruleSource(rule))
}

// Responsive returns once the engine's lock is free. A condition stuck in a loop holds that lock,
// so a heartbeat that waits for this stops, and the host replaces the process.
func (e *Engine) Responsive() {
	e.mu.Lock()
	defer e.mu.Unlock()
}

// releaseSource ends a source's claims below a level on every arbitrated capability, and returns
// the devices that changed. Call with e.mu held. A device the engine has yet to look at, as when a
// flow run is dropped as the process starts, is loaded first, or its claims would come back from
// disk once it's looked at.
func (e *Engine) releaseSource(source string, below control.Level) []ident.ID {
	e.ensureDue()
	var changed []ident.ID
	for dev, arbs := range e.arbs {
		for name, ar := range arbs {
			if slices.ContainsFunc(ar.a.State().Claims, func(c control.Claim) bool {
				return c.Source == source && (below == allLevels || c.Level < below)
			}) {
				ar.a.Release(source)
				e.decide(dev, name, ar)
				e.markSave(dev)
				changed = append(changed, dev)
			}
		}
	}
	e.signal()
	return changed
}

func (e *Engine) arbitrated(dev ident.ID, name string) bool {
	snap, ok := e.Store.Get(dev)
	return ok && snap.Controls(name)
}

// reportControl sets the gauge of the device's arbitrated capabilities. Call with e.mu held.
func (e *Engine) reportControl(dev ident.ID) {
	label := ref(dev)
	for name, ar := range e.arbs[dev] {
		level := float64(ar.d.Level)
		if ar.d.None {
			level = -1
		}
		e.metrics.controlLevel.Set(level, label, name)
	}
}

// ControlOf says who holds each of a device's arbitrated capabilities, and why.
func (e *Engine) ControlOf(dev ident.ID) []control.Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureDue()
	out := make([]control.Status, 0, len(e.arbs[dev]))
	for name, ar := range e.arbs[dev] {
		out = append(out, controlStatus(name, ar.d))
	}
	slices.SortFunc(out, func(a, b control.Status) int {
		return strings.Compare(a.Capability, b.Capability)
	})
	return out
}

func levelName(l control.Level) string {
	switch l {
	case control.Safety:
		return control.NameSafety
	case control.Override:
		return control.NameOverride
	case control.Normal:
		return control.NameNormal
	}
	return control.NameDefault
}

func jsonValue(name string, v float64) json.RawMessage {
	raw, _ := json.Marshal(ValueOf(name, v))
	return raw
}

// controlStatus is a decision as oikade status shows it.
func controlStatus(name string, d control.Decision) control.Status {
	s := control.Status{Capability: name, Value: jsonValue(name, d.Value), Level: levelName(d.Level)}
	if d.None {
		s.Level = control.NameNone
		if d.Limit == control.NoLimit {
			// It wants nothing, so there's no value to show.
			s.Value = nil
		}
	}
	switch d.Limit {
	case control.NoLimit:
	case control.RangeMin, control.RangeMax, control.Gamut:
		s.Limit = d.Limit.String()
	default:
		s.Limit, s.LimitUntil = d.Limit.String(), d.Next.Truncate(time.Second)
	}
	for _, c := range d.Claims {
		cc := control.ClaimStatus{
			Source: c.Source, Level: levelName(c.Level), Value: jsonValue(name, c.Value),
			Latched: c.Latched, Winner: c.Source == d.Source,
		}
		if !c.Expires.IsZero() {
			cc.Expires = c.Expires.Truncate(time.Second)
		}
		s.Claims = append(s.Claims, cc)
	}
	if r := d.Reverted; r != nil {
		s.Claims = append(s.Claims, control.ClaimStatus{
			Source: r.Source, Level: control.NameOverride, Value: jsonValue(name, r.Value), Reverted: true,
		})
	}
	return s
}

// saveTimeout bounds the last save when the engine stops.
const saveTimeout = 5 * time.Second

// saveControls saves the arbiters' state of every device that changed. It runs until ctx ends,
// then saves what's left. A failed save is tried again.
func (e *Engine) saveControls(ctx context.Context) {
	var retry <-chan time.Time
	// owed is a save asked for and not yet made: busy counts it until a save succeeds, so a failed
	// one waiting to retry isn't idle.
	owed := false
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
			defer cancel()
			e.saveDevices(last)
			return
		case <-e.saveWake:
			if owed {
				e.busy.Add(-1) // already counted
			}
			owed = true
		case <-retry:
		}
		retry = nil
		if failed := e.saveDevices(ctx); len(failed) > 0 {
			retry = time.After(retryFailed)
		} else if owed {
			owed = false
			e.busy.Add(-1)
		}
	}
}

// askSave wakes saveControls, which counts as busy until it has saved.
func (e *Engine) askSave() {
	e.busy.Add(1)
	select {
	case e.saveWake <- struct{}{}:
	default:
		e.busy.Add(-1) // a save is already asked for
	}
}

// flushControls saves what's marked for saving, and returns once it's saved. Claims from another
// process use it: its answer is a promise that the claim outlives a crash, which saveControls is
// too late to keep. It reports failure only for devices, or for any device if none are named, and
// leaves saveControls to try again.
func (e *Engine) flushControls(ctx context.Context, devices ...ident.ID) error {
	failed := e.saveDevices(ctx)
	if len(failed) == 0 {
		return nil
	}
	e.askSave()
	if len(devices) > 0 && !slices.ContainsFunc(devices, func(d ident.ID) bool { return slices.Contains(failed, d) }) {
		return nil
	}
	return fmt.Errorf("couldn't save the arbiters of %d devices", len(failed))
}

// saveDevices saves the devices marked for saving, unless their state is as last saved, and
// returns those it couldn't save, marked for saving again. A device whose arbiters have all gone
// has its saved state deleted, unless it has left the store, as when it moves between driver
// instances.
func (e *Engine) saveDevices(ctx context.Context) []ident.ID {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	saved := e.savedControls
	e.mu.Lock()
	states := map[ident.ID]ControlState{}
	for dev := range e.saveDue {
		if _, present := e.Store.Get(dev); !present && len(e.arbs[dev]) == 0 {
			continue
		}
		st := ControlState{}
		for name, ar := range e.arbs[dev] {
			st[name] = ar.a.State()
		}
		states[dev] = st
	}
	clear(e.saveDue)
	e.mu.Unlock()
	var failed []ident.ID
	for dev, st := range states {
		raw, _ := json.Marshal(st)
		if saved[dev] == string(raw) {
			continue
		}
		var err error
		if len(st) == 0 {
			if _, ok := e.Controls.Get(dev); ok {
				err = e.Controls.Delete(ctx, dev)
			}
		} else {
			err = e.Controls.Put(ctx, dev, st)
		}
		if err != nil {
			if ctx.Err() == nil {
				e.Log.Error("Failed to save control state", "err", err, "device", ref(dev))
			}
			failed = append(failed, dev)
			continue
		}
		saved[dev] = string(raw)
	}
	// With saveMu held, so nobody flushing can find nothing due while a save has failed.
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, dev := range failed {
		e.saveDue[dev] = true
	}
	return failed
}
