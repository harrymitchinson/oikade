package engine

import (
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/ident"
)

// A radiator whose thermostat goes from 16 to 28 °C.
func rangedRadiator(t *testing.T, def string) *rig {
	t.Helper()
	return startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"study-radiator": {capability.Setpoint: 18.0}},
		ranges:  map[string]map[string]capability.Range{"study-radiator": {capability.Setpoint: {Min: 16, Max: 28}}},
		control: map[string][]control.Entry{"study-radiator": {entry(capability.Setpoint, def, control.NameOverride, "1h")}},
	})
}

// A decision the device can't reach is written as near as it goes. Its report of that is the
// write, whether it comes while the write settles or after, so it isn't an override and nothing
// writes again.
func TestAWinnerPastADevicesRangeIsWrittenAtItsEnd(t *testing.T) {
	for name, wait := range map[string]time.Duration{
		"while it settles": 0,
		"after it settles": capability.SettleOf(capability.Setpoint) + time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			r := rangedRadiator(t, "30")
			r.expect(call{"study-radiator", capability.Setpoint, 28.0})
			r.clock.Step(wait)
			r.change("study-radiator", capability.Setpoint, 28.0)
			r.clock.Step(capability.SettleOf(capability.Setpoint) + time.Minute)
			r.settle()
			s := r.status("study-radiator", capability.Setpoint)
			if w := winner(s); w != control.NameDefault {
				t.Errorf("winner %q after a report of 28, want the default", w)
			}
			if string(s.Value) != "28" || s.Limit != "RangeMax" || !s.LimitUntil.IsZero() {
				t.Errorf("status = %s held by %q until %v, want 28 held by RangeMax for good", s.Value, s.Limit, s.LimitUntil)
			}
			r.expect(call{"study-radiator", capability.Setpoint, 28.0})
		})
	}
}

// A claim below the range is written at its bottom, and once it ends, the default within the range
// is written as it is.
func TestAClaimBelowADevicesRangeIsWrittenAtItsBottom(t *testing.T) {
	r := rangedRadiator(t, "20")
	r.expect(call{"study-radiator", capability.Setpoint, 20.0})
	r.change("study-radiator", capability.Setpoint, 20.0)
	dev := ident.ID{Name: "study-radiator"}
	c := control.Claim{Source: ruleSource("frost"), Level: control.Normal, Value: 5}
	if _, err := r.e.Claim(t.Context(), dev, capability.Setpoint, c); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect(call{"study-radiator", capability.Setpoint, 20.0}, call{"study-radiator", capability.Setpoint, 16.0})
	if s := r.status("study-radiator", capability.Setpoint); s.Limit != "RangeMin" {
		t.Errorf("limit %q, want RangeMin", s.Limit)
	}
	r.change("study-radiator", capability.Setpoint, 16.0)
	if _, err := r.e.ReleaseClaim(t.Context(), dev, capability.Setpoint, c.Source); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.expect(call{"study-radiator", capability.Setpoint, 20.0}, call{"study-radiator", capability.Setpoint, 16.0},
		call{"study-radiator", capability.Setpoint, 20.0})
	if s := r.status("study-radiator", capability.Setpoint); s.Limit != "" {
		t.Errorf("limit %q once the claim ended, want none", s.Limit)
	}
}
