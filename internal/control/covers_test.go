package control

import (
	"testing"
	"time"

	"oikade.dev/internal/capability"
)

// heater is a setpoint whose device covers 16 to 28.
func heater(t *testing.T, s Settings) *harness {
	t.Helper()
	s.Kind = Number
	h := newHarness(t, s, "10:00")
	h.a.Covers(&capability.Range{Min: 16, Max: 28})
	return h
}

// A winner past the range the device covers is decided at its nearest end, and what it wanted is
// kept. One within it is decided as it is, and a device that covers the whole range takes any.
func TestAWinnerIsHeldWithinTheRangeTheDeviceCovers(t *testing.T) {
	h := heater(t, Settings{Default: 30, External: ExternalOverride, OverrideHold: time.Hour})
	d := h.apply()
	h.want("default past the top", d, 28, LevelDefault, "", RangeMax)
	if d.Wanted != 30 || !d.Write {
		t.Errorf("wanted %v, write %v; want 30 and a write", d.Wanted, d.Write)
	}
	if d := h.a.Decide(); d.Write {
		t.Errorf("wrote %v again once the device had it", d.Value)
	}
	h.want("claim past the bottom", h.claim(Claim{Source: "Rule/frost", Level: Normal, Value: 5}), 16, Normal, "Rule/frost", RangeMin)
	h.want("claim within", h.claim(Claim{Source: "Rule/frost", Level: Normal, Value: 20}), 20, Normal, "Rule/frost", NoLimit)
	h.a.Covers(nil)
	h.want("no range", h.release("Rule/frost"), 30, LevelDefault, "", NoLimit)
}

// Under ExternalRevert, a change on a device held at the end of its range is written back to that
// end, as a revert, rather than taken as the winner moving on.
func TestARevertWritesBackTheEndOfTheRange(t *testing.T) {
	h := heater(t, Settings{Default: 30, External: ExternalRevert})
	h.want("default", h.apply(), 28, LevelDefault, "", RangeMax)
	d := h.outside("Device", 20)
	h.want("after a turn to 20", d, 28, LevelDefault, "", NoLimit)
	if d.Reverted == nil || d.Reverted.Value != 20 || d.Reverted.From != 28 {
		t.Errorf("reverted %+v, want the turn to 20 written back to 28", d.Reverted)
	}
}

// A limit holding a number at off, past the range a device covers, still writes what the device can
// be, so its report isn't an outside change.
func TestALimitsValuePastTheRangeIsHeldWithinIt(t *testing.T) {
	h := heater(t, Settings{NoDefault: true, External: ExternalOverride, OverrideHold: time.Hour, MaximumOn: time.Hour})
	h.want("claim", h.claim(Claim{Source: "Rule/warm", Level: Normal, Value: 22}), 22, Normal, "Rule/warm", NoLimit)
	h.want("past its MaximumOn", h.to("11:01"), 16, Normal, "Rule/warm", MaximumOn)
}

// A claim of a value the device can't be, as a colour is to a light with no hue, doesn't count: the
// claim below it wins, and a default it can't be is none.
func TestAClaimTheDeviceCantTakeDoesntCount(t *testing.T) {
	white, colour := capability.White(2700).Float(), capability.HS(300, 80).Float()
	h := newHarness(t, Settings{Kind: Color, Default: white, External: ExternalOverride, OverrideHold: time.Hour}, "10:00")
	h.a.Takes(func(v float64) bool { c, _ := capability.ColorOf(v); return c.White })
	h.want("default", h.apply(), white, LevelDefault, "", NoLimit)
	h.want("a colour above it", h.claim(Claim{Source: "Rule/party", Level: Safety, Value: colour}), white, LevelDefault, "", NoLimit)
	h.want("a white below that", h.claim(Claim{Source: "Rule/calm", Level: Normal, Value: capability.White(3000).Float()}),
		capability.White(3000).Float(), Normal, "Rule/calm", NoLimit)
	h.a.Takes(nil)
	h.want("once it takes colours", h.a.Decide(), colour, Safety, "Rule/party", NoLimit)

	h = newHarness(t, Settings{Kind: Color, Default: colour, External: ExternalOverride, OverrideHold: time.Hour}, "10:00")
	h.a.Takes(func(v float64) bool { c, _ := capability.ColorOf(v); return c.White })
	if d := h.apply(); !d.None || d.Write {
		t.Errorf("a default the device can't be is %+v, want none", d)
	}
}
