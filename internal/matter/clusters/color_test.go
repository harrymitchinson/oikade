package clusters

import (
	"errors"
	"math"
	"slices"
	"testing"

	"oikade.dev/internal/color"
	"oikade.dev/internal/matter/im"
	"oikade.dev/internal/matter/tlv"
)

// send runs a command straight on its cluster, with integer fields by tag, and returns its error.
func send(t *testing.T, cl *im.Cluster, id uint32, fields ...any) error {
	t.Helper()
	var w tlv.Writer
	w.StartStructure(tlv.Anonymous)
	for tag, v := range fields {
		switch v := v.(type) {
		case int:
			if v < 0 {
				w.PutInt(tlv.Context(uint8(tag)), int64(v))
			} else {
				w.PutUint(tlv.Context(uint8(tag)), uint64(v))
			}
		case uint16:
			w.PutUint(tlv.Context(uint8(tag)), uint64(v))
		}
	}
	w.End()
	r := tlv.NewReader(w.Bytes())
	if err := r.Next(); err != nil {
		t.Fatal(err)
	}
	_, err := command(t, cl, id).Invoke(nil, r)
	return err
}

// attr reads an attribute's value straight from its cluster.
func attr(t *testing.T, cl *im.Cluster, id uint32) any {
	t.Helper()
	for _, a := range cl.Attributes {
		if a.ID == id {
			var w tlv.Writer
			if err := a.Read(nil, &w, tlv.Anonymous); err != nil {
				t.Fatal(err)
			}
			v, err := im.DecodeValue(w.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	t.Fatalf("%s has no attribute %#x", Name(cl.ID), id)
	return nil
}

func has(cl *im.Cluster, id uint32) bool {
	return slices.ContainsFunc(cl.Attributes, func(a im.Attribute) bool { return a.ID == id })
}

// heardColor is a colour light's Color Control, of 2000 to 6536 K (153 to 500 mireds), with what
// it tells.
type heardColor struct {
	*Color
	whites []float64
	colors []color.HS
}

func newHeardColor(features uint32) *heardColor {
	h := &heardColor{Color: NewColor(features, 2000, 6536)}
	h.OnWhite = func(k float64) { h.whites = append(h.whites, k) }
	h.OnColor = func(c color.HS) { h.colors = append(h.colors, c) }
	return h
}

func (h *heardColor) mode(t *testing.T) uint64 {
	t.Helper()
	m, e := attr(t, h.cluster, attrColorMode), attr(t, h.cluster, attrEnhancedColorMode)
	if m != e {
		t.Errorf("ColorMode %v, EnhancedColorMode %v", m, e)
	}
	return m.(uint64)
}

const allColor = ColorHS | ColorXY | ColorCT

func TestEachColorCommandReportsOneChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmd    uint32
		fields []any
		mode   uint64
		white  float64
		color  *color.HS
	}{
		{"MoveToColorTemperature", CommandMoveToColorTemperature, []any{370, 0, 0, 0}, ColorModeCT, 1e6 / 370, nil},
		{"MoveToHueAndSaturation", CommandMoveToHueAndSaturation, []any{127, 254, 0, 0, 0}, ColorModeHS, 0, &color.HS{Hue: 180, Saturation: 100}},
		{"MoveToHue", CommandMoveToHue, []any{127, 0, 0, 0, 0}, ColorModeHS, 0, nil},
		{"MoveToSaturation", CommandMoveToSaturation, []any{127, 0, 0, 0}, ColorModeHS, 0, nil},
		{"MoveToColor", CommandMoveToColor, []any{toXY(0.17), toXY(0.7), 0, 0, 0}, ColorModeXY, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeardColor(allColor)
			if err := send(t, h.cluster, tc.cmd, tc.fields...); err != nil {
				t.Fatal(err)
			}
			if got := h.mode(t); got != tc.mode {
				t.Errorf("ColorMode %d, want %d", got, tc.mode)
			}
			if len(h.whites)+len(h.colors) != 1 {
				t.Fatalf("told of %v and %v, want one change", h.whites, h.colors)
			}
			switch {
			case tc.mode == ColorModeCT:
				if len(h.whites) != 1 || math.Abs(h.whites[0]-tc.white) > 1e-9 {
					t.Errorf("told of whites %v, want %v K", h.whites, tc.white)
				}
			case tc.color != nil && h.colors[0] != *tc.color:
				t.Errorf("told of %v, want %v", h.colors[0], *tc.color)
			}
		})
	}
}

// TestColorViewsAreKeptInStep: a controller that writes hue and saturation reads the same colour back
// as xy, one that writes xy reads its hue and saturation, and one that writes a white reads its
// colour in both.
func TestColorViewsAreKeptInStep(t *testing.T) {
	h := newHeardColor(allColor)
	if err := send(t, h.cluster, CommandMoveToHueAndSaturation, 162, 178, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	want := color.FromMatter(162, 178).XY()
	if x, y := attr(t, h.cluster, attrCurrentX), attr(t, h.cluster, attrCurrentY); x != uint64(toXY(want.X)) || y != uint64(toXY(want.Y)) {
		t.Errorf("hue and saturation read back as xy %v, %v, want %d, %d", x, y, toXY(want.X), toXY(want.Y))
	}

	if err := send(t, h.cluster, CommandMoveToColor, toXY(0.2), toXY(0.6), 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	wantH, wantS := color.XY{X: fromXY(toXY(0.2)), Y: fromXY(toXY(0.6))}.HS().Matter()
	if hue, sat := attr(t, h.cluster, attrCurrentHue), attr(t, h.cluster, attrCurrentSaturation); hue != uint64(wantH) || sat != uint64(wantS) {
		t.Errorf("xy read back as hue and saturation %v, %v, want %d, %d", hue, sat, wantH, wantS)
	}
	if got := h.colors[1]; math.Abs(got.Hue-color.FromMatter(wantH, wantS).Hue) > 1 {
		t.Errorf("told of %v for xy, whose hue is %d", got, wantH)
	}

	if err := send(t, h.cluster, CommandMoveToColorTemperature, 370, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	white := color.White(1e6 / 370)
	if x := attr(t, h.cluster, attrCurrentX); x != uint64(toXY(white.X)) {
		t.Errorf("a white of 370 mireds reads back as x %v, want %d", x, toXY(white.X))
	}
	if ct := attr(t, h.cluster, attrColorTemperatureMireds); ct != uint64(370) {
		t.Errorf("ColorTemperatureMireds %v, want 370", ct)
	}
}

func TestAColorTemperaturePastThePhysicalRangeLandsAtItsEnd(t *testing.T) {
	h := newHeardColor(allColor)
	if lo, hi := attr(t, h.cluster, 0x400B), attr(t, h.cluster, 0x400C); lo != uint64(153) || hi != uint64(500) {
		t.Fatalf("physical range %v to %v mireds, want 153 to 500", lo, hi)
	}
	for _, tc := range []struct{ write, want int }{{600, 500}, {100, 153}, {0, 153}} {
		if err := send(t, h.cluster, CommandMoveToColorTemperature, tc.write, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		if got := attr(t, h.cluster, attrColorTemperatureMireds); got != uint64(tc.want) {
			t.Errorf("%d mireds landed at %v, want %d", tc.write, got, tc.want)
		}
		if k := h.whites[len(h.whites)-1]; math.Abs(k-1e6/float64(tc.want)) > 1e-9 {
			t.Errorf("%d mireds told as %v K, want %v", tc.write, k, 1e6/float64(tc.want))
		}
	}
	if err := send(t, h.cluster, CommandMoveToColorTemperature, 0xFF00, 0, 0, 0); !errors.Is(err, im.StatusConstraintError) {
		t.Errorf("past what ColorTemperatureMireds holds: %v, want a constraint error", err)
	}
}

func TestColorMovesAndSteps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmd    uint32
		fields []any
		attr   uint32
		want   uint64
	}{
		{"MoveColorTemperature up goes to the warmest", CommandMoveColorTemperature, []any{moveUp, 10, 0, 0, 0, 0}, attrColorTemperatureMireds, 500},
		{"MoveColorTemperature down to the coolest", CommandMoveColorTemperature, []any{moveDown, 10, 0, 0, 0, 0}, attrColorTemperatureMireds, 153},
		{"MoveColorTemperature down to its minimum", CommandMoveColorTemperature, []any{moveDown, 10, 200, 0, 0, 0}, attrColorTemperatureMireds, 200},
		{"StepColorTemperature up", CommandStepColorTemperature, []any{moveUp, 30, 0, 0, 0, 0, 0}, attrColorTemperatureMireds, 280},
		{"StepColorTemperature up to its maximum", CommandStepColorTemperature, []any{moveUp, 30, 0, 0, 260, 0, 0}, attrColorTemperatureMireds, 260},
		{"StepHue wraps", CommandStepHue, []any{moveDown, 10, 0, 0, 0}, attrCurrentHue, 250},
		{"MoveSaturation up", CommandMoveSaturation, []any{moveUp, 10, 0, 0}, attrCurrentSaturation, 254},
		{"StepSaturation down stops at 0", CommandStepSaturation, []any{moveDown, 200, 0, 0, 0}, attrCurrentSaturation, 0},
		{"StepColor", CommandStepColor, []any{-1000, 2000, 0, 0, 0}, attrCurrentY, uint64(toXY(color.White(4000).Y) + 2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeardColor(allColor)
			h.SetWhite(4000) // 250 mireds
			if tc.attr == attrCurrentHue {
				h.SetColor(color.FromMatter(5, 100))
			}
			if err := send(t, h.cluster, tc.cmd, tc.fields...); err != nil {
				t.Fatal(err)
			}
			if got := attr(t, h.cluster, tc.attr); got != tc.want {
				t.Errorf("attribute %#x is %v, want %d", tc.attr, got, tc.want)
			}
			if len(h.whites)+len(h.colors) != 1 {
				t.Errorf("told of %v and %v, want one change", h.whites, h.colors)
			}
		})
	}
}

// TestMovesWithNoEndDoNothing: MoveHue and MoveColor go on until they're stopped, which the bridge
// can't do on the light, and a Stop stops nothing.
func TestMovesWithNoEndDoNothing(t *testing.T) {
	h := newHeardColor(allColor)
	for _, c := range []struct {
		cmd    uint32
		fields []any
	}{
		{CommandMoveHue, []any{moveUp, 10, 0, 0}},
		{CommandMoveColor, []any{100, -100, 0, 0}},
		{CommandMoveSaturation, []any{0, 0, 0, 0}},
		{CommandMoveColorTemperature, []any{0, 0, 0, 0, 0, 0}},
		{CommandStopMoveStep, []any{0, 0}},
	} {
		if err := send(t, h.cluster, c.cmd, c.fields...); err != nil {
			t.Errorf("command %#x: %v", c.cmd, err)
		}
	}
	if len(h.whites)+len(h.colors) != 0 || h.mode(t) != ColorModeCT {
		t.Errorf("told of %v and %v, in mode %d", h.whites, h.colors, h.mode(t))
	}
}

func TestBadColorCommands(t *testing.T) {
	h := newHeardColor(allColor)
	for _, tc := range []struct {
		name   string
		cmd    uint32
		fields []any
		want   im.Status
	}{
		{"hue past 254", CommandMoveToHue, []any{255, 0, 0, 0, 0}, im.StatusConstraintError},
		{"a reserved direction", CommandMoveToHue, []any{10, 4, 0, 0, 0}, im.StatusConstraintError},
		{"saturation past 254", CommandMoveToHueAndSaturation, []any{0, 255, 0, 0, 0}, im.StatusConstraintError},
		{"x past what it holds", CommandMoveToColor, []any{0xFF00, 0, 0, 0, 0}, im.StatusConstraintError},
		{"no saturation", CommandMoveToHueAndSaturation, []any{10}, im.StatusInvalidCommand},
		{"a step of 0", CommandStepHue, []any{moveUp, 0, 0, 0, 0}, im.StatusInvalidCommand},
		{"a step that stops", CommandStepColorTemperature, []any{0, 10, 0, 0, 0, 0, 0}, im.StatusInvalidCommand},
		{"a move at no rate", CommandMoveSaturation, []any{moveUp, 0, 0, 0}, im.StatusInvalidCommand},
		{"a reserved move", CommandMoveHue, []any{2, 10, 0, 0}, im.StatusInvalidCommand},
		{"a step of nothing", CommandStepColor, []any{0, 0, 0, 0, 0}, im.StatusInvalidCommand},
	} {
		if err := send(t, h.cluster, tc.cmd, tc.fields...); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if len(h.whites)+len(h.colors) != 0 {
		t.Errorf("told of %v and %v", h.whites, h.colors)
	}
}

func TestColorReports(t *testing.T) {
	h := newHeardColor(allColor)
	h.SetWhite(2700)
	if h.mode(t) != ColorModeCT || attr(t, h.cluster, attrColorTemperatureMireds) != uint64(370) {
		t.Errorf("a white of 2700 K: mode %d, %v mireds", h.mode(t), attr(t, h.cluster, attrColorTemperatureMireds))
	}
	h.SetWhite(10000)
	if got := attr(t, h.cluster, attrColorTemperatureMireds); got != uint64(153) {
		t.Errorf("a white past the light's coolest shows as %v mireds, want 153", got)
	}
	h.SetColor(color.HS{Hue: 230, Saturation: 70})
	wantH, wantS := color.HS{Hue: 230, Saturation: 70}.Matter()
	if h.mode(t) != ColorModeHS || attr(t, h.cluster, attrCurrentHue) != uint64(wantH) || attr(t, h.cluster, attrCurrentSaturation) != uint64(wantS) {
		t.Errorf("a colour: mode %d, hue %v, saturation %v", h.mode(t), attr(t, h.cluster, attrCurrentHue), attr(t, h.cluster, attrCurrentSaturation))
	}
	if got := attr(t, h.cluster, attrColorTemperatureMireds); got != uint64(153) {
		t.Errorf("a colour moved the white to %v mireds", got)
	}
	if len(h.whites)+len(h.colors) != 0 {
		t.Errorf("a report told of %v and %v", h.whites, h.colors)
	}
}

// TestAReportKeepsTheControllersXY: once a controller sets xy, the light's report of that colour,
// as a hue and saturation, leaves ColorMode and xy as it wrote them, and a report of another colour
// keeps ColorMode.
func TestAReportKeepsTheControllersXY(t *testing.T) {
	h := newHeardColor(allColor)
	x, y := toXY(0.2), toXY(0.6)
	if err := send(t, h.cluster, CommandMoveToColor, x, y, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	h.SetColor(color.XY{X: 0.2, Y: 0.6}.HS())
	if h.mode(t) != ColorModeXY || attr(t, h.cluster, attrCurrentX) != uint64(x) || attr(t, h.cluster, attrCurrentY) != uint64(y) {
		t.Errorf("after the report: mode %d, xy %v, %v, want xy and %d, %d", h.mode(t), attr(t, h.cluster, attrCurrentX), attr(t, h.cluster, attrCurrentY), x, y)
	}
	other := color.HS{Hue: 300, Saturation: 80}
	h.SetColor(other)
	want := other.XY()
	if h.mode(t) != ColorModeXY || attr(t, h.cluster, attrCurrentX) != uint64(toXY(want.X)) {
		t.Errorf("after another colour: mode %d, x %v, want xy and %d", h.mode(t), attr(t, h.cluster, attrCurrentX), toXY(want.X))
	}
}

// TestALightWithNoWhiteShowsOneAsItsColour: a light without ColorCT has no physical range, so it
// starts at the spec's 4000 K, and a white it's told of is that white's colour.
func TestALightWithNoWhiteShowsOneAsItsColour(t *testing.T) {
	c := NewColor(ColorHS|ColorXY, 0, 0)
	want := color.White(4000)
	if x := attr(t, c.cluster, attrCurrentX); x != uint64(toXY(want.X)) {
		t.Errorf("starts at x %v, want 4000 K's %d", x, toXY(want.X))
	}
	c.SetWhite(2700)
	want = color.White(1e6 / 370)
	if mode, x := attr(t, c.cluster, attrColorMode), attr(t, c.cluster, attrCurrentX); mode != uint64(ColorModeHS) || x != uint64(toXY(want.X)) {
		t.Errorf("a white of 2700 K is mode %v, x %v, want hue and saturation and %d", mode, x, toXY(want.X))
	}
}

func TestAColorTemperatureLightHasOnlyItsWhite(t *testing.T) {
	h := newHeardColor(ColorCT)
	for _, id := range []uint32{attrCurrentHue, attrCurrentSaturation, attrCurrentX, attrCurrentY} {
		if has(h.cluster, id) {
			t.Errorf("serves attribute %#x", id)
		}
	}
	for _, c := range h.cluster.Commands {
		if c.ID <= CommandMoveToHueAndSaturation || c.ID == CommandMoveToColor {
			t.Errorf("takes command %#x", c.ID)
		}
	}
	if attr(t, h.cluster, 0x400A) != uint64(ColorCT) || h.cluster.FeatureMap != ColorCT {
		t.Errorf("ColorCapabilities %v, FeatureMap %#x", attr(t, h.cluster, 0x400A), h.cluster.FeatureMap)
	}
	h.SetColor(color.HS{Hue: 10, Saturation: 10})
	if h.mode(t) != ColorModeCT {
		t.Errorf("a colour on a light without one set mode %d", h.mode(t))
	}
}

// TestColorAttributesAreInOrder: a cluster finds an attribute by binary search.
func TestColorAttributesAreInOrder(t *testing.T) {
	for _, f := range []uint32{ColorCT, ColorXY | ColorCT, allColor, ColorHS} {
		cl := NewColor(f, 2000, 6500).Cluster()
		if !slices.IsSortedFunc(cl.Attributes, func(a, b im.Attribute) int { return int(a.ID) - int(b.ID) }) {
			t.Errorf("features %#x: attributes out of order", f)
		}
		if !slices.IsSortedFunc(cl.Commands, func(a, b im.Command) int { return int(a.ID) - int(b.ID) }) {
			t.Errorf("features %#x: commands out of order", f)
		}
	}
}

func TestIlluminance(t *testing.T) {
	i := NewIlluminance()
	if v := attr(t, i.Cluster(), 0x0000); v != nil {
		t.Errorf("MeasuredValue %v before a reading, want null", v)
	}
	for _, tc := range []struct {
		lux  float64
		want uint64
	}{{10, 10001}, {1, 1}, {0.5, 0}, {0, 0}, {3576000, 65534}, {1e9, 65534}} {
		i.Set(tc.lux)
		if v := attr(t, i.Cluster(), 0x0000); v != tc.want {
			t.Errorf("%v lux reads %v, want %d", tc.lux, v, tc.want)
		}
	}
	i.Clear()
	if v := attr(t, i.Cluster(), 0x0000); v != nil {
		t.Errorf("MeasuredValue %v once cleared, want null", v)
	}
}
