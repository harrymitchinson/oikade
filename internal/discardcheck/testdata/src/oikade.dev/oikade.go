// Package oikade stands in for the real one, which analysistest can't load from the module.
package oikade

type Write struct{}

func (w Write) For(d int) Claim { return Claim{} }
func (w Write) part()           {}

type Claim struct{}

func (c Claim) UntilNext() Claim               { return c }
func (c Claim) For(d int) Claim                { return c }
func (c Claim) part()                          {}
func (r *FlowRun) Do(name string) (int, error) { return 0, nil }

type flowPart interface{ part() }

type Condition interface{ holds() bool }

type Change interface{ change() }

type Bool struct{}

func (b Bool) To(v bool) Write       { return Write{} }
func (b Bool) holds() bool           { return false }
func (b Bool) Becomes(v bool) Change { return nil }

type Number struct{}

func (n Number) Above(v float64) Condition { return nil }

type Group struct{ On Bool }

func (h *Home) Room(name string) Group { return Group{} }

type Hours struct{}

func Daily(start, end string) Hours { return Hours{} }
func (h Hours) holds() bool         { return false }

func Not(c Condition) Condition { return c }

type Home struct{}

func NewHome() *Home { return &Home{} }

func (h *Home) Run() {}

// Decision and Flow are added to their home as they're built.
type Decision struct{}

func (h *Home) Decide(b Bool) *Decision                             { return &Decision{} }
func (d *Decision) Case(name string, v bool, c Condition) *Decision { return d }
func (d *Decision) Default(v bool) *Decision                        { return d }

type Flow struct{}

type OnOffLight struct{}

func Device[T any](hardware string) T { var t T; return t }

func (h *Home) Flow(name string, run func(*FlowRun)) *Flow { return &Flow{} }
func (f *Flow) When(c ...Change) *Flow                     { return f }

// Signal is added to its home as it's made, and shows in oikade status whether or not a rule reads
// it.
type Signal struct{}

func (h *Home) Signal(name string, when ...Condition) Signal { return Signal{} }
func (s Signal) Linger(d int) Signal                         { return s }

// Look, Scene and SceneList are the home's as they're made.
type (
	Look      struct{}
	Scene     struct{}
	SceneList struct{}
)

func (h *Home) Look(name string) *Look                   { return &Look{} }
func (l *Look) Set(parts ...any) *Look                   { return l }
func (h *Home) Scene(name string, when Condition) *Scene { return &Scene{} }
func (s *Scene) Set(parts ...any) *Scene                 { return s }
func (h *Home) Scenes() *SceneList                       { return &SceneList{} }
func (l *SceneList) Rank(scenes ...any) *SceneList       { return l }

type Plugin struct{}

func (h *Home) Plugin(name string, factory any) *Plugin { return &Plugin{} }
func (p *Plugin) HideFromMatter() *Plugin               { return p }

// Var declares a value as it's read, so a discarded one still does something.
func Var(name string) string { return "" }

type FlowRun struct{}

func (r *FlowRun) Set(p flowPart, more ...flowPart) {}
func (r *FlowRun) WaitFor() bool                    { return false }
func (r *FlowRun) Release(rule string)              {}

type Snapshot struct{}

func (s Snapshot) Get(b Bool) bool { return false }
