package color

import (
	"math"
	"testing"
)

// gamutC is the gamut of most of this house's colour bulbs.
var gamutC = Gamut{Red: XY{0.6915, 0.3083}, Green: XY{0.17, 0.7}, Blue: XY{0.1532, 0.0475}}

// xyPlaces is how far apart two points may be and still read the same to four decimals.
const xyPlaces = 0.00005

func near(a, b XY, within float64) bool {
	return math.Abs(a.X-b.X) <= within && math.Abs(a.Y-b.Y) <= within
}

func TestXYThroughHSAndBack(t *testing.T) {
	points := []XY{
		{0.3127, 0.3290}, // D65
		{0.4599, 0.4106}, // a warm white
		{0.5, 0.4},
		{0.2, 0.2},
		{0.4, 0.2},
		{0.25, 0.5},
		{0.6, 0.33},
		{0.17, 0.6},
		{0.16, 0.06},
		gamutC.Green,
		{0.2151, 0.7106}, // gamut A's green
		{0.138, 0.08},    // and blue
		{0.409, 0.518},   // gamut B's green
	}
	for h := 0.0; h < 360; h += 7.5 {
		for s := 0.0; s <= 100; s += 12.5 {
			points = append(points, HS{h, s}.XY())
		}
	}
	for _, p := range points {
		if got := p.HS().XY(); !near(got, p, xyPlaces) {
			t.Errorf("%v came back as %v, by way of %v", p, got, p.HS())
		}
	}
}

func TestHSThroughXYAndBack(t *testing.T) {
	for _, c := range []HS{{0, 100}, {30, 80}, {120, 100}, {230, 70}, {300, 80}, {359, 1}} {
		got := c.XY().HS()
		if math.Abs(got.Hue-c.Hue) > 0.01 || math.Abs(got.Saturation-c.Saturation) > 0.01 {
			t.Errorf("%v came back as %v", c, got)
		}
	}
	if got := (HS{360, 50}).XY(); !near(got, HS{0, 50}.XY(), 1e-12) {
		t.Errorf("360° is %v, not 0°'s %v", got, HS{0, 50}.XY())
	}
}

func TestNoSaturationIsWhite(t *testing.T) {
	w := HS{123, 0}.XY()
	if got := w.HS(); got.Saturation > 0.01 {
		t.Errorf("a colour with no saturation, %v, came back as %v", w, got)
	}
}

// TestAColourPastTheRGBIsTheNearestItMakes: a point the RGB can't make has the hue and saturation of
// the nearest it can. Gamut C's red and blue lie on the spectrum's straight edge, which no RGB of
// real primaries reaches, so they come back just inside it.
func TestAColourPastTheRGBIsTheNearestItMakes(t *testing.T) {
	if got := (XY{0.1, 0.82}).HS(); math.Abs(got.Hue-120) > 0.01 || got.Saturation < 99.99 {
		t.Errorf("(0.1, 0.82), past the RGB's green, is %v, want its green", got)
	}
	for _, p := range []XY{gamutC.Red, gamutC.Blue} {
		if got := p.HS().XY(); !near(got, p, 0.0015) || !near(got, rgbGamut.Fit(p), 1e-9) {
			t.Errorf("%v came back as %v, not the nearest the RGB makes, %v", p, got, rgbGamut.Fit(p))
		}
	}
}

func TestFitToAGamut(t *testing.T) {
	for name, tc := range map[string]struct{ in, want XY }{
		"inside stays":              {XY{0.3, 0.3}, XY{0.3, 0.3}},
		"a corner stays":            {gamutC.Green, gamutC.Green},
		"the light bar's green":     {XY{0.1, 0.82}, XY{0.17, 0.7}},
		"past red to its corner":    {XY{0.75, 0.25}, gamutC.Red},
		"past blue to its corner":   {XY{0.15, 0.0}, gamutC.Blue},
		"past an edge onto it":      {XY{0.5, 0.5}, nearestOnSegment(gamutC.Red, gamutC.Green, XY{0.5, 0.5})},
		"past green-blue onto it":   {XY{0.1, 0.4}, nearestOnSegment(gamutC.Green, gamutC.Blue, XY{0.1, 0.4})},
		"wide RGB's green to green": {HS{120, 100}.XY(), gamutC.Green},
	} {
		t.Run(name, func(t *testing.T) {
			got := gamutC.Fit(tc.in)
			if !near(got, tc.want, 1e-9) {
				t.Errorf("Fit(%v) = %v, want %v", tc.in, got, tc.want)
			}
			if !gamutC.Contains(got) && !near(got, tc.want, 1e-9) {
				t.Errorf("Fit(%v) = %v, outside the gamut", tc.in, got)
			}
		})
	}
	// A point fitted onto an edge is the nearest on it: no other point on the gamut's edges is
	// nearer.
	in := XY{0.5, 0.5}
	got := gamutC.Fit(in)
	for i := 0; i <= 1000; i++ {
		f := float64(i) / 1000
		for _, e := range [][2]XY{{gamutC.Red, gamutC.Green}, {gamutC.Green, gamutC.Blue}, {gamutC.Blue, gamutC.Red}} {
			p := XY{e[0].X + f*(e[1].X-e[0].X), e[0].Y + f*(e[1].Y-e[0].Y)}
			if math.Hypot(p.X-in.X, p.Y-in.Y) < math.Hypot(got.X-in.X, got.Y-in.Y)-1e-12 {
				t.Fatalf("%v is nearer %v than its fit %v", p, in, got)
			}
		}
	}
}

// A colour that goes on as a hue and saturation fits to the part of the gamut the RGB makes, so it
// comes back through a hue and saturation where it was fitted: gamut C's red corner lies past the
// RGB's, and its green corner inside it.
func TestFitAColourThatGoesOnAsAHueAndSaturation(t *testing.T) {
	if rgbGamut.Contains(gamutC.Red) {
		t.Fatal("gamut C's red is inside the RGB's, so this test shows nothing")
	}
	if got := gamutC.FitHS(HS{120, 100}.XY()); !near(got, gamutC.Green, 1e-9) {
		t.Errorf("the wide RGB's green fits to %v, want gamut C's green corner", got)
	}
	for hue := 0.0; hue < 360; hue += 2.5 {
		for _, s := range []float64{100, 80} {
			got := gamutC.FitHS(HS{hue, s}.XY())
			if !gamutC.Contains(got) && !near(got, gamutC.Fit(got), 1e-9) {
				t.Errorf("HS(%g, %g) fits to %v, outside the gamut", hue, s, got)
			}
			if back := got.HS().XY(); !near(back, got, xyPlaces) {
				t.Errorf("HS(%g, %g) fits to %v, which comes back through a hue and saturation as %v", hue, s, got, back)
			}
		}
	}
	// A gamut the RGB doesn't reach has no colour a hue and saturation can say.
	far := Gamut{Red: XY{0.9, 0.05}, Green: XY{0.95, 0.04}, Blue: XY{0.92, 0.01}}
	if got := far.FitHS(XY{0.3, 0.3}); got != (XY{0.3, 0.3}) {
		t.Errorf("a gamut the RGB doesn't reach fits (0.3, 0.3) to %v, want it as it is", got)
	}
}

func TestContains(t *testing.T) {
	for _, tc := range []struct {
		p    XY
		want bool
	}{
		{XY{0.3, 0.3}, true},
		{gamutC.Red, true},
		{XY{0.1, 0.82}, false},
		{XY{0.8, 0.1}, false},
	} {
		if got := gamutC.Contains(tc.p); got != tc.want {
			t.Errorf("Contains(%v) = %v, want %v", tc.p, got, tc.want)
		}
	}
}

func TestMireds(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{{2000, 500}, {500, 2000}, {6500, 153.846}, {153, 6535.948}} {
		if got := Mireds(tc.in); math.Abs(got-tc.want) > 0.001 {
			t.Errorf("Mireds(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestWhite checks the Planckian locus against CIE 15's values for blackbodies.
func TestWhite(t *testing.T) {
	for _, tc := range []struct {
		kelvin float64
		want   XY
	}{
		{2000, XY{0.5267, 0.4133}},
		{2700, XY{0.4599, 0.4106}},
		{4000, XY{0.3805, 0.3768}},
		{6500, XY{0.3135, 0.3237}},
	} {
		if got := White(tc.kelvin); !near(got, tc.want, 0.001) {
			t.Errorf("White(%v) = %v, want %v", tc.kelvin, got, tc.want)
		}
	}
	if White(1000) != White(1667) || White(30000) != White(25000) {
		t.Error("a temperature past the approximation isn't taken as its end")
	}
}

func TestMatterScale(t *testing.T) {
	for _, tc := range []struct {
		in        HS
		hue, sat  uint8
		backAgain HS
	}{
		{HS{0, 0}, 0, 0, HS{0, 0}},
		{HS{180, 50}, 127, 127, HS{180, 50}},
		{HS{360, 100}, 0, 254, HS{0, 100}},
		{HS{-90, 150}, 191, 254, HS{270.71, 100}},
	} {
		h, s := tc.in.Matter()
		if h != tc.hue || s != tc.sat {
			t.Errorf("%v on Matter's scale is %d, %d, want %d, %d", tc.in, h, s, tc.hue, tc.sat)
		}
		if got := FromMatter(h, s); math.Abs(got.Hue-tc.backAgain.Hue) > 0.01 || math.Abs(got.Saturation-tc.backAgain.Saturation) > 0.01 {
			t.Errorf("%d, %d from Matter's scale is %v, want %v", h, s, got, tc.backAgain)
		}
	}
	if got := FromMatter(255, 255); got != (HS{360, 100}) {
		t.Errorf("past Matter's scale is %v, want its top", got)
	}
}
