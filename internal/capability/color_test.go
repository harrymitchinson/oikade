package capability

import (
	"encoding/json"
	"math"
	"slices"
	"testing"

	"oikade.dev/internal/color"
)

func TestAColourIsOneNumberAndBack(t *testing.T) {
	for _, c := range []LightColor{White(1000), White(2237.14), White(20000), HS(0, 0), HS(230, 70), HS(359.99, 100), HS(12.34, 56.78)} {
		got, ok := ColorOf(c.Float())
		if !ok || got.String() != c.String() {
			t.Errorf("%v came back as %v, %v", c, got, ok)
		}
	}
	if got, _ := ColorOf(HS(360, 50).Float()); got != HS(0, 50) {
		t.Errorf("HS(360, 50) came back as %v, want HS(0, 50)", got)
	}
	for _, f := range []float64{0, 999, 20001, -0.5, -1.5, -(1 + 36001*hsBase)} {
		if c, ok := ColorOf(f); ok {
			t.Errorf("%v is %v, want no colour", f, c)
		}
	}
}

func TestAColourReadsAsAHomeWritesIt(t *testing.T) {
	for in, want := range map[string]LightColor{
		"White(2700)": White(2700), " HS( 230 , 70 ) ": HS(230, 70), "HS(0, 0)": HS(0, 0),
	} {
		got, err := ParseColor(in)
		if err != nil || got != want {
			t.Errorf("ParseColor(%q) is %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "2700", "White(0)", "White(30000)", "HS(400, 50)", "HS(30)", "Red()", "white(2700)"} {
		if c, err := ParseColor(in); err == nil {
			t.Errorf("ParseColor(%q) is %v, want an error", in, c)
		}
	}
	raw, _ := json.Marshal(HS(230.456, 70))
	if string(raw) != `"HS(230.46, 70)"` {
		t.Errorf("JSON is %s", raw)
	}
	if v, err := ParseJSON(Color, []byte(`"White(2700)"`)); err != nil || v != White(2700) {
		t.Errorf("ParseJSON is %v, %v", v, err)
	}
	if _, err := Validate(Color, 2700.0); err == nil {
		t.Error("a colour took a number")
	}
}

func TestAColourReportedIsTheOneWritten(t *testing.T) {
	// A platform that keeps mireds: 447 is 2237 K.
	if !NearColor(White(color.Mireds(447)), White(2237)) || NearColor(White(2237), White(2250)) {
		t.Error("whites aren't compared in mireds")
	}
	if NearColor(White(2700), HS(30, 50)) {
		t.Error("a white is a colour")
	}
	// A colour comes back through xy at four decimals, and a claim's hundredths.
	for h := 0.0; h < 360; h += 7.3 {
		for _, s := range []float64{5, 40, 70, 100} {
			wrote := HS(h, s)
			xy := color.HS{Hue: h, Saturation: s}.XY()
			back := color.XY{X: math.Round(xy.X*1e4) / 1e4, Y: math.Round(xy.Y*1e4) / 1e4}.HS()
			reported, _ := ColorOf(HS(back.Hue, back.Saturation).Float())
			if !NearColor(reported, wrote) {
				t.Errorf("%v came back as %v, which isn't it", wrote, reported)
			}
		}
	}
	if NearColor(HS(230, 70), HS(232, 70)) || NearColor(HS(230, 70), HS(230, 72)) {
		t.Error("a tap of two degrees or two percent is no change")
	}
	if !Near(Color, HS(230, 70).Float(), HS(230.01, 70).Float()) || Near(Color, White(2700).Float(), HS(30, 50).Float()) {
		t.Error("Near doesn't compare colours")
	}
	if !Near(ColorTemperature, 6536, 6520) || Near(ColorTemperature, 2700, 2750) {
		t.Error("Near doesn't compare colour temperatures in mireds")
	}
}

func TestAColourShownIsAWhiteWhileItHasOne(t *testing.T) {
	if c, ok := Shown(map[string]any{ColorTemperature: 2700.0, Hue: 30.0, Saturation: 50.0}); !ok || c != White(2700) {
		t.Errorf("shown is %v, %v", c, ok)
	}
	if c, ok := Shown(map[string]any{Hue: 230.0, Saturation: 70.0}); !ok || c != HS(230, 70) {
		t.Errorf("shown is %v, %v", c, ok)
	}
	if c, ok := Shown(map[string]any{Hue: 230.0}); ok {
		t.Errorf("half a colour is %v", c)
	}
}

func TestAColourIsWrittenAsWhatTheLightHas(t *testing.T) {
	full := []string{On, ColorTemperature, Hue, Saturation}
	hueOnly := []string{On, Hue, Saturation}
	white := []string{On, ColorTemperature}
	if got := Parts(full, White(2700)); !slices.Equal(got, []Part{{ColorTemperature, 2700}}) {
		t.Errorf("a white is %v", got)
	}
	if got := Parts(full, HS(230, 70)); !slices.Equal(got, []Part{{Hue, 230}, {Saturation, 70}}) {
		t.Errorf("a colour is %v", got)
	}
	got := Parts(hueOnly, White(2700))
	if len(got) != 2 || got[0].Capability != Hue || !NearColor(HS(got[0].Value, got[1].Value), ForLight(hueOnly, White(2700))) {
		t.Errorf("a white on a light without colour temperature is %v", got)
	}
	if hs := ForLight(hueOnly, White(2700)); hs.White || hs.Hue < 20 || hs.Hue > 40 {
		t.Errorf("2700 K is %v, want an orange", hs)
	}
	for _, c := range []struct {
		caps []string
		v    any
		want bool
	}{
		{full, HS(1, 1), true}, {full, White(2700), true}, {white, HS(1, 1), false}, {white, White(2700), true},
		{hueOnly, White(2700), true}, {[]string{On}, nil, false}, {white, nil, true},
	} {
		if got := Takes(c.caps, Color, c.v); got != c.want {
			t.Errorf("%v takes %v: %v, want %v", c.caps, c.v, got, c.want)
		}
	}
	if !Reportable(Hue) || Reportable(Color) || PartOf(Saturation) != Color || PartOf(On) != "" {
		t.Error("color is reportable, or its parts aren't its")
	}
}

// A platform that keeps hue and saturation whole reports a colour written to hundredths as the
// nearest whole ones, which is still the write.
func TestAColourKeptWholeIsTheOneWritten(t *testing.T) {
	if !NearColor(HS(31, 52), HS(30.67, 52.31)) || !NearColor(HS(0, 80), HS(359.6, 80)) {
		t.Error("whole degrees and percent aren't the write")
	}
}

func TestALightReportsAColourAsItsParts(t *testing.T) {
	full := []string{ColorTemperature, Hue, Saturation}
	got, err := LightReport(full, map[string]any{Color: HS(230, 70), On: true})
	if err != nil || len(got) != 4 || got[ColorTemperature] != nil || got[Hue] != 230.0 || got[On] != true {
		t.Errorf("a colour reports %v, %v", got, err)
	}
	if _, present := got[ColorTemperature]; !present {
		t.Error("a colour leaves the colour temperature as it was")
	}
	got, _ = LightReport(full, map[string]any{Color: "White(2700)"})
	if len(got) != 1 || got[ColorTemperature] != 2700.0 {
		t.Errorf("a white reports %v", got)
	}
	if got, _ := LightReport([]string{Hue, Saturation}, map[string]any{Hue: 10.0}); len(got) != 1 {
		t.Errorf("a light with no colour temperature reports %v", got)
	}
	if _, err := LightReport(full, map[string]any{Color: "Red"}); err == nil {
		t.Error("a light reported a colour that isn't one")
	}
}

var gamutC = color.Gamut{
	Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475},
}

// A colour past a light's gamut is the nearest it shows, and that colour, as a claim holds it, is
// one the light shows, so it isn't fitted again.
func TestAColourPastAGamutIsTheNearestInsideIt(t *testing.T) {
	got, outside := InGamut(gamutC, HS(120, 100))
	if xy := (color.HS{Hue: got.Hue, Saturation: got.Saturation}).XY(); !outside || math.Hypot(xy.X-0.17, xy.Y-0.7) > 0.0001 {
		t.Errorf("HS(120, 100) fits to %v, at %v in xy, %v, want gamut C's green corner", got, xy, outside)
	}
	for hue := 0.0; hue < 360; hue += 7.5 {
		for _, saturation := range []float64{100, 90, 60} {
			fitted, _ := InGamut(gamutC, HS(hue, saturation))
			held, _ := ColorOf(fitted.Float())
			if again, outside := InGamut(gamutC, held); outside {
				t.Errorf("HS(%g, %g) fits to %v, and again to %v", hue, saturation, held, again)
			}
		}
	}
}

// A colour inside the gamut, a white, and any colour on a light whose gamut isn't known are as they
// are.
func TestAColourALightShowsIsAsItIs(t *testing.T) {
	for _, tc := range []struct {
		gamut color.Gamut
		c     LightColor
	}{{gamutC, HS(30, 60)}, {gamutC, White(2000)}, {color.Gamut{}, HS(120, 100)}} {
		if got, outside := InGamut(tc.gamut, tc.c); outside || got != tc.c {
			t.Errorf("%v in %v is %v, %v, want it as it is", tc.c, tc.gamut, got, outside)
		}
	}
}

func TestAGamutIsThreePointsFrom0To1ThatMakeATriangle(t *testing.T) {
	if err := CheckGamut(gamutC); err != nil {
		t.Errorf("gamut C: %v", err)
	}
	for want, g := range map[string]color.Gamut{
		"a gamut whose green, (0.17, 1.2), lies outside 0 to 1": {Red: gamutC.Red, Green: color.XY{X: 0.17, Y: 1.2}, Blue: gamutC.Blue},
		"a gamut whose blue, (-0.1, 0.05), lies outside 0 to 1": {Red: gamutC.Red, Green: gamutC.Green, Blue: color.XY{X: -0.1, Y: 0.05}},
		"a gamut whose red, (NaN, 0.3), lies outside 0 to 1":    {Red: color.XY{X: math.NaN(), Y: 0.3}, Green: gamutC.Green, Blue: gamutC.Blue},
		"a gamut whose points make no triangle":                 {Red: color.XY{X: 0.2, Y: 0.2}, Green: color.XY{X: 0.4, Y: 0.4}, Blue: color.XY{X: 0.6, Y: 0.6}},
	} {
		if err := CheckGamut(g); err == nil || err.Error() != want {
			t.Errorf("CheckGamut(%v) = %v, want %q", g, err, want)
		}
	}
	if err := CheckGamut(color.Gamut{}); err == nil {
		t.Error("the zero gamut passed")
	}
}
