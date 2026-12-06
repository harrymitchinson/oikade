package oikade

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"oikade.dev/internal/control"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/ident"
)

// Look is writes, and other looks, that apply wherever it's put: in a scene, or in the scene list.
// Home.Look makes one:
//
//	warm := home.Look("warm-lounge").Set(lounge.On.To(true), lounge.Brightness.To(40))
//
// For each capability of each device, the first part that writes it wins, so a tweak goes before
// the look it tweaks. docs/scenes.md says how looks, scenes and the list fit together.
type Look struct{ made }

// Scene is writes, looks and scenes that apply while its conditions are true. Home.Scene makes one, and
// Home.Scenes ranks it:
//
//	film := home.Scene("film", LoungeTV.On).Set(LoungeLamp.Brightness.To(15), warm)
//
// Delay, Linger, LingerUntil and LatchUntil are a decision's Case's, on the scene's conditions. Its
// state is worked out once, and kept under scene/<name>, however many places use it.
type Scene struct{ made }

// made is a look or a scene.
type made struct {
	name string
	look bool
	when []Condition
	// delay and linger are a scene's, lingerUntil nil for none, and until a latch's end.
	delay, linger time.Duration
	lingerUntil   *Time
	latch         bool
	until         Condition
	parts         []part
	once          once
	mistakes      []error
	// at is where the home's code made it, for check's mistakes.
	at string
}

// part is a Write, a *Look or a *Scene, which a scene's Set takes, and lookPart a Write or a *Look,
// which a look's takes.
type (
	part     interface{ inScene() }
	lookPart interface {
		part
		inLook()
	}
)

func (Write) inScene()  {}
func (*Look) inScene()  {}
func (*Scene) inScene() {}
func (Write) inLook()   {}
func (*Look) inLook()   {}

// ranked is a *Look, a *Scene or a *Flow, which the scene list ranks, and nested a *Look or a
// *Scene, which a look or a scene holds.
type (
	ranked interface{ inList() }
	nested interface{ scene() *made }
)

func (*Look) inList()  {}
func (*Scene) inList() {}
func (*Flow) inList()  {}

func (l *Look) scene() *made {
	if l == nil {
		return nil
	}
	return &l.made
}

func (s *Scene) scene() *made {
	if s == nil {
		return nil
	}
	return &s.made
}

// Look adds a look to the home. Its name is unique among the home's looks and scenes, and oikade
// status, pause and resume name it by it, as scene/warm-lounge.
func (h *Home) Look(name string) *Look {
	l := &Look{made{name: name, look: true, at: calledFrom(1)}}
	h.scenes = append(h.scenes, &l.made)
	return l
}

// Set adds writes and looks to the look, after those it has.
func (l *Look) Set(parts ...lookPart) *Look {
	for _, p := range parts {
		l.parts = append(l.parts, p)
	}
	return l
}

// String is its ref, such as scene/warm-lounge.
func (l *Look) String() string { return l.scene().ref() }

// For claims the look's writes for d, in a flow's Set, ranked where the scene list names the flow:
//
//	r.Set(party.For(2 * time.Hour))
func (l *Look) For(d time.Duration) Claim { return l.claimed().For(d) }

// UntilReleased claims the look's writes until a Release of the flow.
func (l *Look) UntilReleased() Claim { return l.claimed().UntilReleased() }

// UntilNext claims the look's writes, each until the value without it next changes.
func (l *Look) UntilNext() Claim { return l.claimed().UntilNext() }

// claimed is a claim of the look's writes with no end, named so that a look isn't a flowPart: a flow
// claims a look with an end.
func (l *Look) claimed() Claim {
	if l == nil {
		return Claim{err: errors.New("a part is a nil look")}
	}
	return Claim{writes: l.flat(nil)}
}

// flat is a look's writes, and its looks' in turn, in order. seen keeps from going round a loop,
// which check refuses.
func (m *made) flat(seen []*made) []Write {
	var out []Write
	for _, p := range m.parts {
		switch p := p.(type) {
		case Write:
			out = append(out, p)
		case nested:
			if l := p.scene(); l != nil && !slices.Contains(seen, l) {
				out = append(out, l.flat(append(seen, m))...)
			}
		}
	}
	return out
}

// Scene adds a scene to the home, which applies while every condition is true. Its name is unique
// among the home's looks and scenes, and oikade status, pause and resume name it by it, as
// scene/film. Keep it: a scene's delay and latch are kept under its name.
func (h *Home) Scene(name string, when Condition, more ...Condition) *Scene {
	s := &Scene{made{name: name, when: append([]Condition{when}, more...), at: calledFrom(1)}}
	h.scenes = append(h.scenes, &s.made)
	return s
}

// Set adds writes, looks and scenes to the scene, after those it has. A scene inside it applies while
// its own conditions and this scene's are true.
func (s *Scene) Set(parts ...part) *Scene {
	s.parts = append(s.parts, parts...)
	return s
}

// Delay is how long the scene's conditions must stay true before it applies.
func (s *Scene) Delay(d time.Duration) *Scene {
	return s.option("Delay", func(m *made) { m.delay = d })
}

// Linger is how long the scene still applies once its conditions are false.
func (s *Scene) Linger(d time.Duration) *Scene {
	return s.option("Linger", func(m *made) { m.linger = d })
}

// LingerUntil keeps the scene applying once its conditions are false, until the next t, as a Case's
// LingerUntil does.
func (s *Scene) LingerUntil[U string | Time](t U) *Scene {
	return s.option("LingerUntil", func(m *made) { m.lingerUntil = new(timeOf(t)) })
}

// LatchUntil keeps the scene applying once it starts, until c is true. A flow's Release of
// "scene/<name>" ends it too.
func (s *Scene) LatchUntil(c Condition) *Scene {
	return s.option("LatchUntil", func(m *made) {
		m.latch, m.until = true, c
		if c == nil {
			m.mistakes = append(m.mistakes, errors.New("LatchUntil needs a condition"))
		}
	})
}

func (s *Scene) option(name string, set func(*made)) *Scene {
	s.once = s.once.note(name)
	set(&s.made)
	return s
}

// String is its ref, such as scene/film.
func (s *Scene) String() string { return s.scene().ref() }

// calledFrom is the file and line skip frames above its caller, such as home.go:42 or
// rooms/living.go:12, relative to where oikade check runs, or the file's name alone outside it.
func calledFrom(skip int) string {
	_, file, line, ok := runtime.Caller(skip + 1)
	if !ok {
		return ""
	}
	name := filepath.Base(file)
	if wd := workingDir(); wd != "" {
		if rel, err := filepath.Rel(wd, file); err == nil && filepath.IsLocal(rel) {
			name = rel
		}
	}
	return name + ":" + strconv.Itoa(line)
}

var workingDir = sync.OnceValue(func() string {
	wd, _ := os.Getwd()
	return wd
})

func placed(at string, err error) error {
	if at == "" || err == nil {
		return err
	}
	return fmt.Errorf("%s: %w", at, err)
}

func (m *made) ref() string {
	if m == nil {
		return "a nil scene"
	}
	return ident.NewRef(ident.Scene, m.name).String()
}

// SceneList ranks the home's scenes, from Home.Scenes, in three sections, top to bottom: Safety,
// Rank and Default. For each capability of each device, the first look or scene that applies and
// writes it wins. A tap in the Home app beats Rank and Default, for the capability it changes, and
// never Safety:
//
//	home.Scenes().
//		Safety(windowOpen).
//		OverrideFor(time.Hour).
//		OverrideFor(2*time.Hour, BedroomAC.On).
//		Limits(BedroomAC.On, oikade.Limits{MinimumOff: 5 * time.Minute}).
//		Rank(hot).
//		Default(acOff)
//
// The order of the calls doesn't matter. Within a section, it's the order of the arguments, and a
// second call adds to the end. A capability nothing applies to has no winner: nothing writes it, and
// it stays as the last scene left it.
type SceneList struct {
	safety, rank, def []listed
	overrides         []listOverride
	limits            []listLimits
	mistakes          []error
	at                string
}

type listed struct {
	r  ranked
	at string
}

type listCall struct{ what, at string }

// listOverride is one of a list's override calls, for the capabilities it names, or for every other
// one.
type listOverride struct {
	listCall
	overFor   time.Duration
	untilNext bool
	none      bool
	only      []handle
}

type listLimits struct {
	listCall
	h   handle
	lim Limits
}

// writable is a Bool, a Number or a Choice, a device's or a group's, which the list's override calls
// take.
type writable interface{ handle() handle }

// Scenes is the home's scene list. A home has one.
func (h *Home) Scenes() *SceneList {
	l := &SceneList{at: calledFrom(1)}
	h.lists = append(h.lists, l)
	return l
}

func (l *SceneList) add(to *[]listed, at string, r ...ranked) *SceneList {
	for _, x := range r {
		*to = append(*to, listed{x, at})
	}
	return l
}

// Safety adds looks, scenes and flows that a tap in the Home app can't beat, such as a window that
// turns the air conditioner off, or a leak flow that shuts the mains valve. A flow ranks at its place
// on each capability the list writes.
func (l *SceneList) Safety(r ...ranked) *SceneList {
	return l.add(&l.safety, calledFrom(1), r...)
}

// Rank adds looks, scenes and flows below Safety, which a tap beats for its override time. A flow
// ranks at its place on each capability the list writes, and a flow the list doesn't rank can't set
// one.
func (l *SceneList) Rank(r ...ranked) *SceneList {
	return l.add(&l.rank, calledFrom(1), r...)
}

// Default adds looks below Rank: what applies when nothing above does.
func (l *SceneList) Default(looks ...*Look) *SceneList {
	at := calledFrom(1)
	for _, look := range looks {
		l.def = append(l.def, listed{look, at})
	}
	return l
}

// OverrideFor has a tap in the Home app win over Rank and Default for d: on the capabilities given,
// or with none, on every capability no other override call names.
func (l *SceneList) OverrideFor(d time.Duration, only ...writable) *SceneList {
	at := calledFrom(1)
	if d <= 0 {
		l.mistakes = append(l.mistakes, placed(at, fmt.Errorf("OverrideFor %v must be positive", d)))
	}
	return l.override(listOverride{listCall: listCall{"OverrideFor", at}, overFor: d}, only)
}

// OverrideUntilNext has a tap win over Rank and Default until the list's value for its capability
// next changes, as one does with no override call: on the capabilities given, or with none, on every
// capability no other override call names. A tap made while nothing sets a capability ends when a
// scene starts setting it.
func (l *SceneList) OverrideUntilNext(only ...writable) *SceneList {
	return l.override(listOverride{listCall: listCall{"OverrideUntilNext", calledFrom(1)}, untilNext: true}, only)
}

// NoOverride writes a tap back at once: on the capabilities given, or with none, on every capability
// no other override call names.
func (l *SceneList) NoOverride(only ...writable) *SceneList {
	return l.override(listOverride{listCall: listCall{"NoOverride", calledFrom(1)}, none: true}, only)
}

func (l *SceneList) override(o listOverride, only []writable) *SceneList {
	for _, w := range only {
		if w == nil {
			l.mistakes = append(l.mistakes, placed(o.at, fmt.Errorf("%s has a nil capability", o.what)))
			continue
		}
		o.only = append(o.only, w.handle())
	}
	l.overrides = append(l.overrides, o)
	return l
}

// Limits hold a capability the list writes back, whichever look or scene wins, safety ones
// included, as a decision's do.
func (l *SceneList) Limits(b Bool, lim Limits) *SceneList {
	l.limits = append(l.limits, listLimits{listCall: listCall{"Limits", calledFrom(1)}, h: b.handle(), lim: lim})
	return l
}

// The list's sections, as a write's key names them.
const (
	sectionSafety  = "safety"
	sectionRank    = "rank"
	sectionDefault = "default"
)

// sceneUse is a write where the list uses it: in a section, inside a chain of looks and scenes,
// outermost first.
type sceneUse struct {
	key     string
	section string
	chain   []*made
	write   Write
	// order is its place in the list, from the top, and part its place in the look or scene that
	// holds it.
	order, part int
}

// in names where the write is, innermost first: "scene/warm-lounge, in scene/film".
func (u sceneUse) in() string {
	out := make([]string, 0, len(u.chain))
	for _, v := range slices.Backward(u.chain) {
		out = append(out, v.ref())
	}
	return strings.Join(out, ", in ")
}

// target is how a write's key names what it writes: a device's ref, a room's or a group's.
func (w Write) target() string {
	switch {
	case w.room != "":
		return ident.NewRef(ident.Room, w.room).String()
	case w.group != nil:
		return ident.NewRef(ident.Group, w.group.name).String()
	}
	return ident.DeviceRef(w.device).String()
}

// typedTarget is a room's write's target, with the device types it's for, such as
// room/living/OnOffLight+DimmableLight, for a look or a scene that writes the room's capability for
// other types too.
func typedTarget(w Write) string {
	types := make([]string, len(w.types))
	for i, t := range w.types {
		types[i] = string(t)
	}
	if len(types) == 0 {
		types = []string{"all"}
	}
	return w.target() + "/" + strings.Join(types, "+")
}

// named is how a mistake names what a write writes.
func (w Write) named() string { return handle{w.device, w.capability, w.group}.named() }

// compiledScenes is the home's looks and scenes compiled: a signal for each one's state, a hold for
// each use of a write, the arbitration of each capability the list writes, and what the manifest
// says of them.
type compiledScenes struct {
	signals  []engine.Signal
	uses     []sceneUse
	flows    []listFlow
	owned    listOwned
	control  []wire.DeviceControl
	rules    []wire.RuleInfo
	warnings []string
}

// listFlow is a flow the list ranks, at its place.
type listFlow struct {
	flow    *Flow
	section string
	order   int
}

// listOwned are the capabilities the list writes, each device's, with the types of each room's
// devices it writes, and the flows it ranks, with whether each is in Safety, which alone may set
// them.
type listOwned struct {
	devices map[roomCap]bool
	rooms   map[roomCap][][]devicetype.Type
	flows   map[string]bool
}

// compileScenes checks the home's looks, scenes and list against its decisions, and compiles them.
func (h *Home) compileScenes(decided []compiledDecision) (compiledScenes, error) {
	var out compiledScenes
	var errs []error
	said := map[string]bool{}
	bad := func(at, format string, a ...any) {
		err := placed(at, fmt.Errorf(format, a...))
		if !said[err.Error()] {
			said[err.Error()] = true
			errs = append(errs, err)
		}
	}
	names := map[string]bool{}
	for _, m := range h.scenes {
		if err := ident.CheckName(ident.Scene, m.name); err != nil {
			errs = append(errs, placed(m.at, err))
		} else if names[m.name] {
			bad(m.at, "%s is made twice: looks and scenes share their names", m.ref())
		}
		names[m.name] = true
		sig, err := m.compile(h.options)
		if err != nil {
			bad(m.at, "%s: %w", m.ref(), err)
		}
		out.signals = append(out.signals, sig)
	}
	insideItself(h.scenes, bad)
	if len(h.lists) > 1 {
		bad(h.lists[1].at, "home.Scenes is called %d times: a home has one scene list", len(h.lists))
	}
	if len(h.lists) == 0 {
		for _, m := range h.scenes {
			if !m.look {
				bad(m.at, "%s isn't in home.Scenes: add it to Rank", m.ref())
			}
		}
		return out, errors.Join(errs...)
	}
	l := h.lists[0]
	errs = append(errs, l.mistakes...)
	reached := map[*made]bool{}
	sections := []struct {
		name  string
		items []listed
	}{{sectionSafety, l.safety}, {sectionRank, l.rank}, {sectionDefault, l.def}}
	keys := map[string]bool{}
	ranks := map[string]bool{}
	order := 0
	for _, sec := range sections {
		seen := map[*made]bool{}
		for _, item := range sec.items {
			var m *made
			switch r := item.r.(type) {
			case *Flow:
				switch {
				case r == nil:
					bad(item.at, "home.Scenes: %s has a nil flow", sectionCall(sec.name))
				case !slices.Contains(h.flows, r):
					bad(item.at, "home.Scenes: %s is a flow this home doesn't have", ident.NewRef(ident.Flow, r.name))
				case ranks[r.name]:
					bad(item.at, "home.Scenes: %s is in the list twice: rank it once", ident.NewRef(ident.Flow, r.name))
				default:
					ranks[r.name] = true
					out.flows = append(out.flows, listFlow{flow: r, section: sec.name, order: order})
					order++
				}
				continue
			case nested:
				m = r.scene()
			}
			switch {
			case m == nil:
				bad(item.at, "home.Scenes: %s has a nil look, scene or flow", sectionCall(sec.name))
				continue
			case !slices.Contains(h.scenes, m):
				bad(item.at, "home.Scenes: %s is another home's", m.ref())
				continue
			case seen[m]:
				bad(item.at, "home.Scenes: %s is in %s twice", m.ref(), sectionCall(sec.name))
				continue
			}
			seen[m] = true
			reached[m] = true
			for _, u := range expand(sec.name, []*made{m}, reached, keys, bad) {
				u.order = order
				order++
				out.uses = append(out.uses, u)
			}
		}
	}
	for _, m := range h.scenes {
		if !m.look && !reached[m] {
			bad(m.at, "%s isn't in home.Scenes: add it to Rank", m.ref())
		}
	}
	for _, m := range h.scenes {
		if !writes(m, nil) {
			bad(m.at, "%s writes nothing: give its Set a write", m.ref())
		}
	}
	if len(errs) > 0 {
		return out, errors.Join(errs...)
	}
	lines, err := lineUp(out.uses, out.flows, decided, l)
	if err != nil {
		return out, err
	}
	out.control, out.owned = lines.control, lines.owned
	out.warnings = lines.warnings
	for i := range out.uses {
		out.uses[i].write.except = lines.except[out.uses[i].key]
	}
	out.rules = sceneRules(h.scenes, reached, out.uses)
	return out, nil
}

// sectionCall names a section by the list's method that adds to it.
func sectionCall(section string) string {
	switch section {
	case sectionSafety:
		return "Safety"
	case sectionRank:
		return "Rank"
	}
	return "Default"
}

// compile checks a look or a scene on its own, and makes the signal its state is worked out by.
func (m *made) compile(o Options) (engine.Signal, error) {
	errs := slices.Clone(m.mistakes)
	errs = append(errs, m.once.err())
	sig := engine.Signal{Name: control.SceneKey(m.name), Latch: m.latch}
	if m.look {
		sig.When = func(engine.Vars) (bool, error) { return true, nil }
		return sig, errors.Join(errs...)
	}
	if slices.Contains(m.when, nil) {
		errs = append(errs, errors.New("it has a nil condition"))
		return sig, errors.Join(errs...)
	}
	var cond Condition = allOf(slices.Clone(m.when))
	if len(m.when) == 1 {
		cond = m.when[0]
	}
	errs = append(errs, checkCondition(cond, o))
	if m.until != nil {
		errs = append(errs, checkCondition(m.until, o))
		sig.Until = toEngine(m.until)
	}
	if m.delay < 0 {
		errs = append(errs, fmt.Errorf("Delay %v must not be negative", m.delay))
	}
	if m.linger < 0 {
		errs = append(errs, fmt.Errorf("Linger %v must not be negative", m.linger))
	}
	until, err := lingerUntil(m.lingerUntil, o)
	errs = append(errs, err)
	sig.When, sig.Why = toEngine(cond), signalWhy(cond)
	sig.OnDelay, sig.OffDelay, sig.OffUntil = max(m.delay, 0), max(m.linger, 0), until
	return sig, errors.Join(errs...)
}

// expand is the writes a look or a scene makes where it's used, at the end of chain, in order: its
// own writes and its looks' and scenes' in turn. A write, a look or a scene given twice is refused,
// since the second can never win. One inside itself is insideItself's to refuse.
func expand(section string, chain []*made, reached map[*made]bool, keys map[string]bool,
	bad func(string, string, ...any),
) []sceneUse {
	m := chain[len(chain)-1]
	var out []sceneUse
	inner := make([]string, len(chain))
	for i, c := range chain {
		inner[len(chain)-1-i] = c.name
	}
	var looks []*made
	// A room's capability written for different device types is a write for each, named by its types.
	var roomWrites []Write
	split := map[[2]string]bool{}
	for _, p := range m.parts {
		if w, ok := p.(Write); ok && w.room != "" {
			if slices.ContainsFunc(roomWrites, func(o Write) bool { return o.room == w.room && o.capability == w.capability }) {
				split[[2]string{w.room, w.capability}] = true
			}
			roomWrites = append(roomWrites, w)
		}
	}
	var written []Write
	for i, p := range m.parts {
		switch p := p.(type) {
		case Write:
			if err := p.check(); err != nil {
				bad(p.at, "%s: %w", m.ref(), err)
				continue
			}
			target := p.target()
			if split[[2]string{p.room, p.capability}] {
				target = typedTarget(p)
			}
			u := sceneUse{
				key:     control.SceneUseKey(inner, section, target, p.capability),
				section: section, chain: slices.Clone(chain), write: p, part: i,
			}
			if keys[u.key] || p.room != "" && slices.ContainsFunc(written, func(o Write) bool {
				return o.room == p.room && o.capability == p.capability && typesMeet(o.types, p.types)
			}) {
				bad(p.at, "%s writes %s twice, so the second can never win: take it out", m.ref(), p.named())
				continue
			}
			keys[u.key] = true
			written = append(written, p)
			out = append(out, u)
		case nested:
			l := p.scene()
			if l == nil {
				bad(m.at, "%s has a nil %s", m.ref(), kindOf(p))
				continue
			}
			switch {
			case slices.Contains(chain, l):
				continue
			case slices.Contains(looks, l):
				bad(m.at, "%s has %s twice, so the second can never win: take it out", m.ref(), l.ref())
				continue
			}
			looks = append(looks, l)
			if !l.look && l.latch {
				bad(l.at, "%s latches inside %s, so its latch could start while %s doesn't apply: latch %s, or take %s out "+
					"and rank it in home.Scenes", l.ref(), m.ref(), m.ref(), chain[0].ref(), l.ref())
			}
			reached[l] = true
			out = append(out, expand(section, append(slices.Clone(chain), l), reached, keys, bad)...)
		default:
			bad(m.at, "%s has a nil part", m.ref())
		}
	}
	return out
}

// kindOf is what a nested is, for a mistake.
func kindOf(r nested) string {
	if _, ok := r.(*Look); ok {
		return "look"
	}
	return "scene"
}

// insideItself refuses a look or a scene inside itself, directly or through others, once for each
// loop.
func insideItself(scenes []*made, bad func(string, string, ...any)) {
	said := map[string]bool{}
	var walk func(path []*made)
	walk = func(path []*made) {
		m := path[len(path)-1]
		for _, p := range m.parts {
			r, ok := p.(nested)
			if !ok || r.scene() == nil {
				continue
			}
			l := r.scene()
			if i := slices.Index(path, l); i >= 0 {
				if i != 0 {
					continue // Found from where it starts.
				}
				loop := make([]string, 0, len(path)+1)
				for _, c := range path {
					loop = append(loop, c.ref())
				}
				members := strings.Join(slices.Sorted(slices.Values(loop)), " ")
				if said[members] {
					continue // The same loop, found from another of its looks.
				}
				said[members] = true
				inner := m
				if len(path) > 1 {
					inner = path[1]
				}
				bad(l.at, "%s is inside itself: %s, %s: take %s out of %s", l.ref(), strings.Join(loop, ", "), l.ref(),
					inner.ref(), l.ref())
				continue
			}
			walk(append(slices.Clone(path), l))
		}
	}
	for _, m := range scenes {
		walk([]*made{m})
	}
}

// writes says whether a look or a scene writes anything, itself or through its looks and scenes,
// which seen keeps from going round a loop that expand refuses.
func writes(m *made, seen []*made) bool {
	if slices.Contains(seen, m) {
		return true
	}
	for _, p := range m.parts {
		switch p := p.(type) {
		case Write:
			return true
		case nested:
			if l := p.scene(); l != nil && writes(l, append(seen, m)) {
				return true
			}
		}
	}
	return false
}

// check refuses a write the list can't make: one with no capability, or a group's to a capability
// no member has.
func (w Write) check() error {
	switch {
	case w.capability == "":
		return errors.New("a write has no capability: give one of a device's, such as LoungeLamp.On")
	case w.device == "" && w.room == "" && w.group == nil:
		return fmt.Errorf("a write of %s has no device", w.capability)
	case w.group != nil && w.group.room == "" && len(w.devices) == 0:
		return fmt.Errorf("no member of %s has %s", w.group.what(), w.capability)
	}
	if err := checkColors(handle{w.device, w.capability, w.group}, []any{w.value}); err != nil {
		return err
	}
	if _, err := engine.NewHold(ident.ID{Name: "check"}, engine.Hold{
		Device: "check", Capability: w.capability, Value: w.value, When: func(engine.Vars) (bool, error) { return true, nil },
	}); err != nil {
		return fmt.Errorf("%s: %s", w.named(), strings.TrimPrefix(err.Error(), "hold: "))
	}
	return nil
}

// hold is the hold a use of a write is: active while every look and scene on its chain applies, at
// Safety in the list's Safety section.
func (u sceneUse) hold() engine.Hold {
	w := u.write
	priority := engine.PriorityNormal
	if u.section == sectionSafety {
		priority = engine.PrioritySafety
	}
	h := engine.Hold{
		Device: w.device, Devices: slices.Clone(w.devices), Room: w.room, DeviceTypes: w.types, Except: w.except,
		Capability: w.capability, Value: w.value, Priority: priority,
	}
	if w.group != nil && w.group.room == "" {
		h.Device = ""
	}
	chain := make([]string, len(u.chain))
	for i, m := range u.chain {
		chain[i] = control.SceneKey(m.name)
	}
	h.When = func(vars engine.Vars) (bool, error) {
		read, _ := vars[engine.VarSignals].(func(string) (bool, error))
		if read == nil {
			return false, errors.New("no scene states to read")
		}
		for _, name := range chain {
			on, err := read(name)
			if err != nil || !on {
				return false, err
			}
		}
		return true, nil
	}
	h.WhyNot = func(vars engine.Vars) string {
		read, _ := vars[engine.VarSignals].(func(string) (bool, error))
		for _, name := range chain {
			if on, err := read(name); err == nil && !on {
				return name + " doesn't apply"
			}
		}
		return ""
	}
	return h
}

// listLines is what lineUp works out: each capability's arbitration, the devices each room write
// leaves to their decisions, by its key, and the warnings.
type listLines struct {
	control  []wire.DeviceControl
	except   map[string][]string
	owned    listOwned
	warnings []string
}

// reach is a declared device's capability that some uses of writes reach, in the list's order.
type reach struct {
	device, capability string
	uses               []sceneUse
	// via is the group the first use reaches it through, for a mistake.
	via []string
}

// lineUp works out who owns each capability the list writes, as docs/scenes.md says, and the lines
// of each one's arbitration, in the list's order: Safety, the override line, Rank and Default.
func lineUp(uses []sceneUse, flows []listFlow, decided []compiledDecision, l *SceneList) (listLines, error) {
	out := listLines{except: map[string][]string{}}
	var errs []error
	h := declaredHome()
	reaches, rooms, roomUses := h.reachedBy(uses)
	named := l.namedOnly(&reaches)
	for _, rc := range rooms {
		ru := roomUses[rc]
		except, err := h.roomLines(rc, ru, decided, reaches)
		if err != nil {
			errs = append(errs, err)
		}
		for _, u := range ru {
			out.except[u.key] = except
		}
	}
	reaches = slices.DeleteFunc(reaches, func(r *reach) bool {
		if len(r.uses) > 0 {
			return false
		}
		errs = append(errs, placed(named[r].at, fmt.Errorf("home.Scenes: %s names %s, which nothing in the list writes: "+
			"take it out", named[r].what, ident.CapabilityRef(r.device, r.capability))))
		return true
	})
	for _, r := range reaches {
		if err := ownedByList(r, decided, h.roomOf[r.device], h.typesOf[r.device]); err != nil {
			errs = append(errs, placed(r.uses[0].write.at, err))
		}
	}
	if len(errs) > 0 {
		return out, errors.Join(errs...)
	}
	if errs = h.neverWins(uses); len(errs) > 0 {
		return out, errors.Join(errs...)
	}
	for _, r := range reaches {
		e, err := l.entry(r.device, "", r.capability, h.roomOf[r.device], h.typesOf[r.device], r.uses, flows)
		if err != nil {
			errs = append(errs, placed(r.uses[0].write.at, fmt.Errorf("%s: %w", ident.CapabilityRef(r.device, r.capability),
				err)))
			continue
		}
		out.control = append(out.control, wire.DeviceControl{Device: r.device, Entry: e})
	}
	for _, rc := range rooms {
		for _, typed := range roomEntries(roomUses[rc]) {
			e, err := l.entry("", rc.room, rc.capability, "", typed.types, typed.uses, flows)
			if err != nil {
				errs = append(errs, placed(typed.uses[0].write.at, fmt.Errorf("room %s %s: %w", rc.room, rc.capability, err)))
				continue
			}
			out.control = append(out.control, wire.DeviceControl{Room: rc.room, DeviceTypes: typed.types, Entry: e})
		}
	}
	errs = append(errs, l.checkCalls(reaches, h.roomOf, h.typesOf))
	out.warnings = undefaulted(uses, h.roomOf, h.typesOf)
	out.owned = h.owned(reaches, rooms, roomUses, out.except, flows)
	return out, errors.Join(errs...)
}

// owned is what the list writes, of the devices it reaches and the declared devices its room writes
// reach, and the flows it ranks.
func (h declaredSet) owned(reaches []*reach, rooms []roomCap, roomUses map[roomCap][]sceneUse,
	except map[string][]string, flows []listFlow,
) listOwned {
	o := listOwned{devices: map[roomCap]bool{}, rooms: map[roomCap][][]devicetype.Type{}, flows: map[string]bool{}}
	own := func(device, capability string) {
		if k := (roomCap{device, capability}); !o.devices[k] {
			o.devices[k] = true
			if room := h.roomOf[device]; room != "" {
				o.rooms[roomCap{room, capability}] = append(o.rooms[roomCap{room, capability}], h.typesOf[device])
			}
		}
	}
	for _, r := range reaches {
		own(r.device, r.capability)
	}
	for _, rc := range rooms {
		ru := roomUses[rc]
		for _, d := range h.devices {
			if h.roomOf[d.key] == rc.room && !slices.Contains(except[ru[0].key], d.key) &&
				slices.Contains(d.capabilities, rc.capability) &&
				slices.ContainsFunc(ru, func(u sceneUse) bool { return devicetype.Any(h.typesOf[d.key], u.write.types) }) {
				own(d.key, rc.capability)
			}
		}
	}
	for _, f := range flows {
		o.flows[f.flow.name] = f.section == sectionSafety
	}
	return o
}

// rank is where the list ranks a flow's Set of w: whether the list writes it, on a device, or on a
// room's device of w's types, and if so, whether it ranks the flow, and in Safety.
func (o listOwned) rank(flowName string, w Write) (writes, ranked, safety bool) {
	if w.device == "" {
		if !slices.ContainsFunc(o.rooms[roomCap{w.room, w.capability}], func(types []devicetype.Type) bool {
			return devicetype.Any(types, w.types)
		}) {
			return false, false, false
		}
	} else if !o.devices[roomCap{w.device, w.capability}] {
		return false, false, false
	}
	safety, ranked = o.flows[flowName]
	return true, ranked, safety
}

// neverWins refuses a write that can never win: one that, in every place it's used and on every
// device it covers, has a write above it that applies whenever it does, as one with no condition or
// the same enclosing scenes does. It can't tell one condition implying another, and a room's write
// reaches devices the code doesn't declare, so only a room's write above it, of its types, beats a
// room's.
func (h declaredSet) neverWins(uses []sceneUse) []error {
	type partOf struct {
		in    *made
		index int
	}
	var parts []partOf
	first := map[partOf]error{}
	won := map[partOf]bool{}
	for i, u := range uses {
		p := partOf{u.chain[len(u.chain)-1], u.part}
		if !slices.Contains(parts, p) {
			parts = append(parts, p)
		}
		v, beaten := h.beatenBy(uses[:i], u)
		switch {
		case !beaten:
			won[p] = true
		case first[p] == nil:
			first[p] = placed(u.write.at, cannotWin(u, v))
		}
	}
	var errs []error
	for _, p := range parts {
		if !won[p] {
			errs = append(errs, first[p])
		}
	}
	return errs
}

// beatenBy is a write above u that applies whenever u does, on every device u covers, if there is one.
func (h declaredSet) beatenBy(above []sceneUse, u sceneUse) (sceneUse, bool) {
	w := u.write
	over := func(v sceneUse) bool { return v.write.capability == w.capability && scenesWithin(v.chain, u.chain) }
	if w.room != "" {
		i := slices.IndexFunc(above, func(v sceneUse) bool {
			return over(v) && v.write.room == w.room && typesCover(v.write.types, w.types)
		})
		if i < 0 {
			return sceneUse{}, false
		}
		return above[i], true
	}
	devices := []string{w.device}
	if w.group != nil {
		devices = w.devices
	}
	var by sceneUse
	for j, dev := range devices {
		i := slices.IndexFunc(above, func(v sceneUse) bool { return over(v) && h.reaches(v.write, dev) })
		if i < 0 {
			return sceneUse{}, false
		}
		if j == 0 {
			by = above[i]
		}
	}
	return by, len(devices) > 0
}

// reaches says a write reaches a declared device: the device's own, a group's it's a member of, or
// its room's of its types.
func (h declaredSet) reaches(w Write, device string) bool {
	switch {
	case w.room != "":
		return w.room == h.roomOf[device] && devicetype.Any(h.typesOf[device], w.types)
	case w.group != nil:
		return slices.Contains(w.devices, device)
	}
	return w.device == device
}

// scenesWithin says every scene on chain is on within too, so chain's writes apply whenever within's
// do. A look has no condition.
func scenesWithin(chain, within []*made) bool {
	return !slices.ContainsFunc(chain, func(m *made) bool { return !m.look && !slices.Contains(within, m) })
}

// cannotWin says why u's write can never win, from v, the write above it that applies whenever it
// does, and how to fix it: where they're in one look or scene, move it before v's part, and
// otherwise rank its look or scene above v's.
func cannotWin(u, v sceneUse) error {
	what := u.write.named()
	k := 0
	for k < len(u.chain) && k < len(v.chain) && u.chain[k] == v.chain[k] {
		k++
	}
	if k == 0 {
		a, b := u.chain[0].ref(), v.chain[0].ref()
		fix := fmt.Sprintf("rank %s above %s in home.Scenes", a, b)
		if u.section != v.section {
			fix = fmt.Sprintf("move %s into home.Scenes' %s, above %s", a, sectionCall(v.section), b)
		}
		return fmt.Errorf("%s writes %s below %s, which writes it whenever %s applies: %s, or take the write out of %s",
			a, what, b, a, fix, u.chain[len(u.chain)-1].ref())
	}
	in := u.chain[k-1]
	subject, applies, move := in.ref(), in.ref(), "the write"
	if len(u.chain) > k {
		subject, applies, move = u.chain[k].ref()+", in "+in.ref()+",", u.chain[k].ref(), u.chain[k].ref()
	}
	above, before := in.ref()+"'s write of "+v.write.named(), "that write"
	if len(v.chain) > k {
		above, before = v.chain[k].ref(), v.chain[k].ref()
	}
	return fmt.Errorf("%s writes %s after %s, which writes it whenever %s applies: move %s before %s in %s", subject,
		what, above, applies, move, before, in.ref())
}

// namedOnly adds to reaches the devices' capabilities that an override call or Limits names, a
// device's or a group's, and no device or group write reaches, so that a room's write gives them
// their own arbitration, with the call's. It returns the call that names each one it added.
func (l *SceneList) namedOnly(reaches *[]*reach) map[*reach]listCall {
	added := map[*reach]listCall{}
	name := func(h handle, call listCall) {
		members := []string{h.device}
		switch {
		case h.g != nil && h.g.room != "":
			return
		case h.g != nil:
			members = h.g.has(h.capability)
		}
		for _, dev := range members {
			if !slices.ContainsFunc(*reaches, func(r *reach) bool { return r.device == dev && r.capability == h.capability }) {
				r := &reach{device: dev, capability: h.capability}
				*reaches = append(*reaches, r)
				added[r] = call
			}
		}
	}
	for _, o := range l.overrides {
		for _, h := range o.only {
			name(h, o.listCall)
		}
	}
	for _, lim := range l.limits {
		name(lim.h, lim.listCall)
	}
	return added
}

// declaredSet are the devices the code declares, with each one's types and room.
type declaredSet struct {
	devices []*declaredDevice
	typesOf map[string][]devicetype.Type
	roomOf  map[string]string
}

func declaredHome() declaredSet {
	devices, _ := declaredDevices()
	h := declaredSet{devices: devices, typesOf: map[string][]devicetype.Type{}, roomOf: map[string]string{}}
	for _, d := range devices {
		h.typesOf[d.key] = devicetype.Of(d.typ, "", d.capabilities)
		if d.room != nil {
			h.roomOf[d.key] = d.room.room
		}
	}
	return h
}

// roomCap is a room's capability that a room's write sets.
type roomCap struct{ room, capability string }

// reachedBy are the devices' capabilities that uses' device and group writes reach, and the rooms'
// that their room writes do, each in the list's order.
func (h declaredSet) reachedBy(uses []sceneUse) (reaches []*reach, rooms []roomCap, roomUses map[roomCap][]sceneUse) {
	roomUses = map[roomCap][]sceneUse{}
	reachOf := func(device, capability string) *reach {
		i := slices.IndexFunc(reaches, func(r *reach) bool { return r.device == device && r.capability == capability })
		if i >= 0 {
			return reaches[i]
		}
		r := &reach{device: device, capability: capability}
		reaches = append(reaches, r)
		return r
	}
	for _, u := range uses {
		w := u.write
		if w.room != "" {
			rc := roomCap{w.room, w.capability}
			if _, ok := roomUses[rc]; !ok {
				rooms = append(rooms, rc)
			}
			roomUses[rc] = append(roomUses[rc], u)
			continue
		}
		members := []string{w.device}
		via := ""
		if w.group != nil {
			members, via = w.devices, w.group.what()
		}
		for _, dev := range members {
			r := reachOf(dev, w.capability)
			r.uses = append(r.uses, u)
			r.via = append(r.via, via)
		}
	}
	return reaches, rooms, roomUses
}

// roomLines refuses a room's decision on what the list's room writes, ru, set, and returns the
// devices with a decision of their own, which those writes skip. A declared device in the room, of
// its types, that the list writes on its own or in a group takes the room's lines in reaches.
func (h declaredSet) roomLines(rc roomCap, ru []sceneUse, decided []compiledDecision, reaches []*reach) (
	except []string, err error,
) {
	for _, d := range decided {
		if d.g == nil || d.g.room != rc.room || d.capability != rc.capability ||
			!slices.ContainsFunc(ru, func(u sceneUse) bool { return typesMeet(d.g.types, u.write.types) }) {
			continue
		}
		err = placed(ru[0].write.at, fmt.Errorf("room %s %s is set by %s and by room %s's decision: move room %s's "+
			"decision into home.Scenes, with its cases as scenes and its Default as a look at the end", rc.room,
			rc.capability, ru[0].in(), rc.room, rc.room))
	}
	for _, d := range decided {
		if d.g == nil && d.capability == rc.capability && d.device != "" {
			except = append(except, d.device)
		}
	}
	slices.Sort(except)
	except = slices.Compact(except)
	for _, d := range h.devices {
		if h.roomOf[d.key] != rc.room || slices.Contains(except, d.key) || !slices.Contains(d.capabilities, rc.capability) {
			continue
		}
		i := slices.IndexFunc(reaches, func(r *reach) bool { return r.device == d.key && r.capability == rc.capability })
		if i < 0 {
			continue
		}
		for _, u := range ru {
			if devicetype.Any(h.typesOf[d.key], u.write.types) {
				reaches[i].uses = append(reaches[i].uses, u)
				reaches[i].via = append(reaches[i].via, "room "+rc.room)
			}
		}
	}
	return except, err
}

// typesCover says the device type limit outer takes in every device inner does.
func typesCover(outer, inner []devicetype.Type) bool {
	return len(outer) == 0 ||
		len(inner) > 0 && !slices.ContainsFunc(inner, func(t devicetype.Type) bool { return !slices.Contains(outer, t) })
}

// typesMeet says two device type limits share a device type, or one of them has none.
func typesMeet(a, b []devicetype.Type) bool {
	return len(a) == 0 || len(b) == 0 ||
		slices.ContainsFunc(a, func(t devicetype.Type) bool { return slices.Contains(b, t) })
}

// ownedByList refuses a decision on a device's capability that the list writes on its own or in a
// group, by its first use: the device's own, a group's, or its room's.
func ownedByList(r *reach, decided []compiledDecision, room string, types []devicetype.Type) error {
	device, capability := r.device, r.capability
	what := ident.CapabilityRef(device, capability).String()
	u := r.uses[0]
	by := u.in()
	if r.via[0] != "" {
		by += ", through " + r.via[0]
	}
	for _, d := range decided {
		if d.capability != capability || d.device == "" {
			continue
		}
		switch {
		case d.g == nil && d.device == device && !d.derived:
			hint := "write its cases as scenes"
			if len(d.cases) > 0 {
				hint = fmt.Sprintf("write %s as a scene", control.RuleRef(d.cases[0].key))
			}
			return fmt.Errorf("%s is set by %s and by its own decision: %s, or take the write out of %s", what, by, hint,
				u.chain[len(u.chain)-1].ref())
		case d.g != nil && d.g.room == "" && slices.Contains(d.g.has(capability), device):
			return fmt.Errorf("%s is set by %s and by %s's decision: write the group's cases as scenes, or take the write "+
				"out of %s", what, by, d.g.what(), u.chain[len(u.chain)-1].ref())
		case d.g != nil && d.g.room != "" && d.g.room == room && devicetype.Any(types, d.g.types):
			return fmt.Errorf("%s is set by %s and by room %s's decision: move room %s's decision into home.Scenes, with "+
				"its cases as scenes and its Default as a look at the end", what, by, room, room)
		}
	}
	return nil
}

// typedUses are a room's uses of writes on one capability that reach its devices of types.
type typedUses struct {
	types []devicetype.Type
	uses  []sceneUse
}

// roomEntries splits a room's writes of one capability by the device types they're limited to, so
// that each of the room's devices takes the lines of the writes that reach it: one entry when they
// have the same, and otherwise one for each type, then one for the writes with none.
func roomEntries(uses []sceneUse) []typedUses {
	if !slices.ContainsFunc(uses[1:], func(u sceneUse) bool { return !sameTypes(u.write.types, uses[0].write.types) }) {
		return []typedUses{{types: uses[0].write.types, uses: uses}}
	}
	var types []devicetype.Type
	for _, u := range uses {
		types = append(types, u.write.types...)
	}
	slices.Sort(types)
	var out []typedUses
	for _, t := range slices.Compact(types) {
		one := typedUses{types: []devicetype.Type{t}}
		for _, u := range uses {
			if len(u.write.types) == 0 || slices.Contains(u.write.types, t) {
				one.uses = append(one.uses, u)
			}
		}
		out = append(out, one)
	}
	all := typedUses{}
	for _, u := range uses {
		if len(u.write.types) == 0 {
			all.uses = append(all.uses, u)
		}
	}
	if len(all.uses) > 0 {
		out = append(out, all)
	}
	return out
}

// entry is the arbitration of a capability the list writes, on a device or a room: its lines in the
// list's order, its override call's and its limits, and no default.
func (l *SceneList) entry(device, room, capability, deviceRoom string, types []devicetype.Type,
	uses []sceneUse, flows []listFlow,
) (control.Entry, error) {
	e := control.Entry{Capability: capability}
	o := l.overrideOf(device, room, capability, deviceRoom, types)
	switch {
	case o == nil || o.untilNext:
		e.External, e.OverrideHold = control.NameOverride, control.NameNext
	case o.none:
		e.External = control.NameRevert
	default:
		e.External, e.OverrideHold = control.NameOverride, o.overFor.String()
	}
	type listLine struct {
		order           int
		section, source string
	}
	lines := make([]listLine, 0, len(uses)+len(flows))
	for _, u := range uses {
		lines = append(lines, listLine{u.order, u.section, u.key})
	}
	for _, f := range flows {
		lines = append(lines, listLine{f.order, f.section, f.flow.name})
	}
	slices.SortFunc(lines, func(a, b listLine) int { return cmp.Compare(a.order, b.order) })
	over := false
	for _, ln := range lines {
		if ln.section != sectionSafety && !over && e.External == control.NameOverride {
			e.Lines, over = append(e.Lines, control.LineOverride), true
		}
		e.Lines = append(e.Lines, control.SourceRule+ln.source)
	}
	if !over && e.External == control.NameOverride {
		e.Lines = append(e.Lines, control.LineOverride)
	}
	if lim := l.limitsOf(device, room, capability, deviceRoom, types); lim != nil {
		e.MinimumOn, e.MaximumOn = control.Duration(lim.MinimumOn), control.Duration(lim.MaximumOn)
		e.MinimumOff, e.MaximumStartsPerDay = control.Duration(lim.MinimumOff), lim.MaximumStartsPerDay
	}
	_, err := engine.ControlSettings(e, nil)
	return e, err
}

// covers says whether h names a device's capability, or a room's: the device's own, a group's it's a
// member of, or its room's of its types, or the room's own of types, which are a room's entry's or
// write's.
func (h handle) covers(device, room, capability, deviceRoom string, types []devicetype.Type) bool {
	switch {
	case h.capability != capability:
		return false
	case h.g == nil:
		return device != "" && h.device == device
	case h.g.room != "" && room != "":
		return h.g.room == room && typesCover(h.g.types, types)
	case h.g.room != "":
		return h.g.room == deviceRoom && devicetype.Any(types, h.g.types)
	}
	return device != "" && slices.Contains(h.g.has(capability), device)
}

// overrideOf is the override call for a device's capability, or a room's: the one that names it, or
// the one that names none. Nil is none.
func (l *SceneList) overrideOf(device, room, capability, deviceRoom string, types []devicetype.Type) *listOverride {
	var every *listOverride
	for i, o := range l.overrides {
		if len(o.only) == 0 {
			every = &l.overrides[i]
			continue
		}
		if slices.ContainsFunc(o.only, func(h handle) bool { return h.covers(device, room, capability, deviceRoom, types) }) {
			return &l.overrides[i]
		}
	}
	return every
}

// limitsOf are the Limits for a device's capability, or a room's, if the list gives any.
func (l *SceneList) limitsOf(device, room, capability, deviceRoom string, types []devicetype.Type) *Limits {
	for _, lim := range l.limits {
		if lim.h.covers(device, room, capability, deviceRoom, types) {
			return &lim.lim
		}
	}
	return nil
}

// checkCalls refuses a capability in two override calls, or in two Limits, and two override calls
// that name none.
func (l *SceneList) checkCalls(reaches []*reach, roomOf map[string]string,
	typesOf map[string][]devicetype.Type,
) error {
	var errs []error
	var every []listCall
	for _, o := range l.overrides {
		if len(o.only) == 0 {
			every = append(every, o.listCall)
		}
		for _, h := range o.only {
			if err := checkGroup(h); err != nil {
				errs = append(errs, placed(o.at, fmt.Errorf("home.Scenes: %s: %w", o.what, err)))
			}
		}
	}
	if len(every) > 1 {
		errs = append(errs, placed(every[1].at,
			errors.New("home.Scenes: two override calls name no capability: keep one, as a capability has one override")))
	}
	for _, r := range reaches {
		var calls, limits []listCall
		for _, o := range l.overrides {
			if slices.ContainsFunc(o.only, func(h handle) bool {
				return h.covers(r.device, "", r.capability, roomOf[r.device], typesOf[r.device])
			}) {
				calls = append(calls, o.listCall)
			}
		}
		for _, lim := range l.limits {
			if lim.h.covers(r.device, "", r.capability, roomOf[r.device], typesOf[r.device]) {
				limits = append(limits, lim.listCall)
			}
		}
		what := ident.CapabilityRef(r.device, r.capability)
		if len(calls) > 1 {
			errs = append(errs, placed(calls[1].at,
				fmt.Errorf("home.Scenes: %s is in two override calls: name it in one", what)))
		}
		if len(limits) > 1 {
			errs = append(errs, placed(limits[1].at, fmt.Errorf("home.Scenes: %s is in two Limits: give it one", what)))
		}
	}
	return errors.Join(errs...)
}

// undefaulted warns of each capability that Safety or Rank writes and Default doesn't, which keeps
// the value the last scene left it at once none applies.
func undefaulted(uses []sceneUse, roomOf map[string]string, typesOf map[string][]devicetype.Type) []string {
	var defaults []handle
	for _, u := range uses {
		if u.section == sectionDefault {
			w := u.write
			defaults = append(defaults, handle{w.device, w.capability, w.group})
		}
	}
	covered := func(device, room, capability string, roomTypes []devicetype.Type) bool {
		types := typesOf[device]
		if room != "" {
			types = roomTypes
		}
		return slices.ContainsFunc(defaults, func(h handle) bool {
			return h.covers(device, room, capability, roomOf[device], types)
		})
	}
	var order []string
	by := map[string][]string{}
	for _, u := range uses {
		w := u.write
		if u.section == sectionDefault {
			continue
		}
		var ref string
		switch {
		case w.room != "":
			if covered("", w.room, w.capability, w.types) {
				continue
			}
			ref = ident.NewRef(ident.Room, w.room, w.capability).String()
		case w.group != nil:
			if !slices.ContainsFunc(w.devices, func(d string) bool { return !covered(d, "", w.capability, nil) }) {
				continue
			}
			ref = ident.NewRef(ident.Group, w.group.name, w.capability).String()
		default:
			if covered(w.device, "", w.capability, nil) {
				continue
			}
			ref = ident.CapabilityRef(w.device, w.capability).String()
		}
		if _, ok := by[ref]; !ok {
			order = append(order, ref)
		}
		if in := u.by(); !slices.Contains(by[ref], in) {
			by[ref] = append(by[ref], in)
		}
	}
	out := make([]string, 0, len(order))
	for _, ref := range order {
		stop := "it stops"
		if len(by[ref]) > 1 {
			stop = "they stop"
		}
		out = append(out, fmt.Sprintf("%s is set only by %s, so once %s nothing sets it, and it stays as it was left: "+
			"a look in home.Scenes' Default is what it is then", ref, andJoined(by[ref]), stop))
	}
	return out
}

// andJoined joins names as a sentence does: "a, b and c".
func andJoined(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// by names the scenes that decide when a write applies, innermost first, or the look the list ranks
// if it's in looks alone: "scene/film".
func (u sceneUse) by() string {
	var out []string
	for _, v := range slices.Backward(u.chain) {
		if !v.look {
			out = append(out, v.ref())
		}
	}
	if len(out) == 0 {
		return u.chain[0].ref()
	}
	return strings.Join(out, ", in ")
}

// sceneRules are what the manifest says of the looks and scenes the list reaches, and of each use of
// a write: whether it's in Safety, and where it's used.
func sceneRules(scenes []*made, reached map[*made]bool, uses []sceneUse) []wire.RuleInfo {
	var out []wire.RuleInfo
	for _, m := range scenes {
		if !reached[m] {
			continue
		}
		info := wire.RuleInfo{Name: control.SceneKey(m.name), Kind: wire.KindScene, Latch: m.latch}
		for _, u := range uses {
			i := slices.Index(u.chain, m)
			if i < 0 {
				continue
			}
			info.Safety = info.Safety || u.section == sectionSafety
			if i > 0 && !slices.Contains(info.In, control.SceneKey(u.chain[i-1].name)) {
				info.In = append(info.In, control.SceneKey(u.chain[i-1].name))
			}
		}
		slices.Sort(info.In)
		out = append(out, info)
	}
	for _, u := range uses {
		info := wire.RuleInfo{
			Name: u.key, Kind: wire.KindWrite, Safety: u.section == sectionSafety,
			Device: u.write.device, Capability: u.write.capability,
		}
		if u.write.group != nil {
			info.Device = ""
		}
		for _, m := range u.chain {
			info.Scenes = append(info.Scenes, control.SceneKey(m.name))
		}
		if info.Safety && u.write.room != "" {
			info.Rooms = []wire.RoomOfTypes{{
				Room: u.write.room, Capability: u.write.capability, DeviceTypes: u.write.types, Except: u.write.except,
			}}
		}
		out = append(out, info)
	}
	return out
}
