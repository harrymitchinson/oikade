package engine

import (
	"math"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/control"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/ident"
)

// A lamp that goes from 2237 to 6536 K, showing a white.
func colourLamp(t *testing.T, def string) *rig {
	t.Helper()
	return startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"lounge-lamp": {capability.ColorTemperature: 4000.0, capability.Hue: 40.0, capability.Saturation: 20.0}},
		ranges:  map[string]map[string]capability.Range{"lounge-lamp": {capability.ColorTemperature: {Min: 2237, Max: 6536}}},
		control: map[string][]control.Entry{"lounge-lamp": {entry(capability.Color, def, control.NameOverride, "1h")}},
	})
}

// report is one report of several of a device's values, as a plugin's state message is.
func (r *rig) reportAll(dev string, values map[string]any) {
	r.t.Helper()
	changes := make([]driver.Update, 0, len(values))
	for c, v := range values {
		changes = append(changes, driver.Update{Device: ident.ID{Name: dev}, Capability: c, Value: v})
	}
	r.store.Changed(changes...)
	r.settle()
}

// A white warmer than the lamp goes is written as the warmest it goes, once, and its report of that
// is the write, not an override.
func TestAWhitePastALampsRangeIsWrittenAtItsEnd(t *testing.T) {
	r := colourLamp(t, `"White(2000)"`)
	r.expect(call{"lounge-lamp", capability.ColorTemperature, 2237.0})
	r.change("lounge-lamp", capability.ColorTemperature, 2237.0)
	r.clock.Step(time.Minute)
	r.settle()
	s := r.status("lounge-lamp", capability.Color)
	if w := winner(s); w != control.NameDefault {
		t.Errorf("winner %q after a report of 2237 K, want the default", w)
	}
	if string(s.Value) != `"White(2237)"` || s.Limit != "RangeMin" {
		t.Errorf("status = %s held by %q, want White(2237) held by RangeMin", s.Value, s.Limit)
	}
	r.expect(call{"lounge-lamp", capability.ColorTemperature, 2237.0})
}

// A colour is written as its hue and saturation in one set, and a white below it as its colour
// temperature in one set once it ends.
func TestAColourAndTheWhiteBelowItAreEachOneSet(t *testing.T) {
	r := colourLamp(t, `"White(4000)"`)
	dev := ident.ID{Name: "lounge-lamp"}
	c := control.Claim{Source: ruleSource("party"), Level: control.Normal, Value: capability.HS(300, 80).Float()}
	if _, err := r.e.Claim(t.Context(), dev, capability.Color, c); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect(call{"lounge-lamp", capability.Hue, 300.0}, call{"lounge-lamp", capability.Saturation, 80.0})
	r.setter.mu.Lock()
	n := len(r.setter.sets)
	r.setter.mu.Unlock()
	if n != 1 {
		t.Errorf("the colour went in %d sets, want one", n)
	}
	r.reportAll("lounge-lamp", map[string]any{capability.ColorTemperature: nil, capability.Hue: 300.0, capability.Saturation: 80.0})
	if _, err := r.e.ReleaseClaim(t.Context(), dev, capability.Color, c.Source); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect(call{"lounge-lamp", capability.Hue, 300.0}, call{"lounge-lamp", capability.Saturation, 80.0},
		call{"lounge-lamp", capability.ColorTemperature, 4000.0})
}

// A tap on a colour is one report of the lamp's hue and saturation, with no colour temperature: it's
// known as that colour, and is one override of the lamp's colour, not written over.
func TestATapOnAColourIsOneOverrideOfTheLampsColour(t *testing.T) {
	r := colourLamp(t, `"White(4000)"`)
	r.reportAll("lounge-lamp", map[string]any{capability.ColorTemperature: nil, capability.Hue: 230.0, capability.Saturation: 70.0})
	r.clock.Step(time.Minute)
	r.settle()
	s := r.status("lounge-lamp", capability.Color)
	if len(s.Claims) != 1 || s.Claims[0].Source != SourceDevice || string(s.Claims[0].Value) != `"HS(230, 70)"` || !s.Claims[0].Winner {
		t.Errorf("claims = %+v, want one override of HS(230, 70)", s.Claims)
	}
	if string(s.Value) != `"HS(230, 70)"` {
		t.Errorf("the lamp is %s, want HS(230, 70)", s.Value)
	}
	r.expect()
}

// A white on a light without colour temperature is written as that white's colour, which its report
// matches.
func TestAWhiteOnALightWithoutColourTemperatureIsItsColour(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"lounge-strip": {capability.Hue: 0.0, capability.Saturation: 0.0}},
		control: map[string][]control.Entry{"lounge-strip": {entry(capability.Color, `"White(2700)"`, control.NameOverride, "1h")}},
	})
	want := capability.ForLight([]string{capability.Hue}, capability.White(2700))
	r.expect(call{"lounge-strip", capability.Hue, want.Hue}, call{"lounge-strip", capability.Saturation, want.Saturation})
	r.reportAll("lounge-strip", map[string]any{capability.Hue: want.Hue + 0.004, capability.Saturation: want.Saturation})
	r.clock.Step(time.Minute)
	r.settle()
	if w := winner(r.status("lounge-strip", capability.Color)); w != control.NameDefault {
		t.Errorf("winner %q, want the default", w)
	}
	r.expect(call{"lounge-strip", capability.Hue, want.Hue}, call{"lounge-strip", capability.Saturation, want.Saturation})
}

// gamutC is the colours many colour bulbs show.
var gamutC = color.Gamut{
	Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475},
}

// A colour the lamp can't show is written as the nearest it shows, once. Its report of that, as it
// keeps it, is the write, whether it comes while the write settles or after, so it isn't an override
// and nothing writes again.
func TestAColourPastALampsGamutIsWrittenAsTheNearestItShows(t *testing.T) {
	for name, wait := range map[string]time.Duration{
		"while it settles": 0,
		"after it settles": capability.SettleOf(capability.Color) + time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			r := startRigWith(t, rigOptions{
				now: local("2026-10-21 20:00 BST"),
				values: map[string]map[string]any{
					"lounge-lamp": {capability.ColorTemperature: 4000.0, capability.Hue: 40.0, capability.Saturation: 20.0},
				},
				gamuts:  map[string]color.Gamut{"lounge-lamp": gamutC},
				control: map[string][]control.Entry{"lounge-lamp": {entry(capability.Color, `"HS(120, 100)"`, control.NameOverride, "1h")}},
			})
			corner := gamutC.Green.HS()
			want := capability.HS(math.Round(corner.Hue*100)/100, math.Round(corner.Saturation*100)/100)
			wrote := []call{{"lounge-lamp", capability.Hue, want.Hue}, {"lounge-lamp", capability.Saturation, want.Saturation}}
			r.expect(wrote...)
			if xy := (color.HS{Hue: want.Hue, Saturation: want.Saturation}).XY(); math.Hypot(xy.X-0.17, xy.Y-0.7) > 0.0001 {
				t.Errorf("wrote %v, at %v in xy, want gamut C's green corner", want, xy)
			}
			r.clock.Step(wait)
			r.reportAll("lounge-lamp", map[string]any{
				capability.ColorTemperature: nil, capability.Hue: corner.Hue, capability.Saturation: corner.Saturation,
			})
			r.clock.Step(time.Minute)
			r.settle()
			s := r.status("lounge-lamp", capability.Color)
			if w := winner(s); w != control.NameDefault {
				t.Errorf("winner %q after the lamp reported its corner, want the default", w)
			}
			if string(s.Value) != `"`+want.String()+`"` || s.Limit != "Gamut" || !s.LimitUntil.IsZero() {
				t.Errorf("status = %s held by %q until %v, want %v held by Gamut for good", s.Value, s.Limit, s.LimitUntil, want)
			}
			r.expect(wrote...)
		})
	}
}

// A colour the lamp shows, and any colour on a lamp whose gamut isn't known, is written as it is.
func TestAColourInsideALampsGamutIsWrittenAsItIs(t *testing.T) {
	for name, gamut := range map[string]color.Gamut{"inside": gamutC, "not known": {}} {
		t.Run(name, func(t *testing.T) {
			colour := `"HS(30, 60)"`
			if name == "not known" {
				colour = `"HS(120, 100)"`
			}
			r := startRigWith(t, rigOptions{
				now:     local("2026-10-21 20:00 BST"),
				values:  map[string]map[string]any{"lounge-lamp": {capability.ColorTemperature: 4000.0, capability.Hue: 40.0, capability.Saturation: 20.0}},
				gamuts:  map[string]color.Gamut{"lounge-lamp": gamut},
				control: map[string][]control.Entry{"lounge-lamp": {entry(capability.Color, colour, control.NameOverride, "1h")}},
			})
			c, err := capability.ParseColor(colour[1 : len(colour)-1])
			if err != nil {
				t.Fatal(err)
			}
			r.expect(call{"lounge-lamp", capability.Hue, c.Hue}, call{"lounge-lamp", capability.Saturation, c.Saturation})
			if s := r.status("lounge-lamp", capability.Color); s.Limit != "" {
				t.Errorf("limit %q, want none", s.Limit)
			}
		})
	}
}
