package control

import (
	"encoding/json"
	"testing"
	"time"
)

var noDefault = Settings{Kind: Bool, External: ExternalOverride, OverrideHold: time.Hour, NoDefault: true}

// An arbiter with no default and no claim writes nothing, whether or not it knows the device's
// value, and once a claim ends it leaves the device where the claim put it.
func TestNothingSetsACapabilityWithNoDefaultAndNoClaim(t *testing.T) {
	h := newHarness(t, noDefault, "10:00")
	if d := h.apply(); d.Write || !d.None {
		t.Errorf("knowing nothing: %+v", d)
	}
	h.a.Wrote(on)
	if d := h.apply(); d.Write || !d.None || d.Value != on {
		t.Errorf("knowing it's on: %+v", d)
	}
	if d := h.claim(Claim{Source: "Rule/film", Level: Normal, Value: off}); !d.Write || d.None || d.Value != off {
		t.Errorf("a claim: %+v", d)
	}
	if d := h.release("Rule/film"); d.Write || !d.None || d.Value != off {
		t.Errorf("after the claim: %+v", d)
	}
}

// With nothing setting it, a MaximumOn still stops a device that's been on too long.
func TestAMaximumOnStopsADeviceNothingSets(t *testing.T) {
	s := noDefault
	s.MaximumOn = time.Hour
	h := newHarness(t, s, "10:00")
	h.a.Wrote(on)
	if d := h.to("10:30"); d.Write {
		t.Errorf("10:30: %+v", d)
	}
	if d := h.to("11:00"); !d.Write || d.Value != off || d.Limit != MaximumOn {
		t.Errorf("11:00: %+v", d)
	}
}

// Under OverrideUntilNext, a tap made while nothing sets the capability ends when a claim starts,
// across a restart from its saved state.
func TestATapWithNoWinnerEndsWhenAClaimStarts(t *testing.T) {
	s := noDefault
	s.OverrideHold, s.OverrideUntilNext = 0, true
	h := newHarness(t, s, "10:00")
	h.a.Wrote(off)
	d := h.outside("Device", on)
	h.want("tap on", d, on, Override, "Device", NoLimit)
	if !d.Claims[0].NoBaseline {
		t.Errorf("the tap's claim is %+v, want it made with nothing setting the capability", d.Claims[0])
	}
	raw, err := json.Marshal(h.a.State())
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if h.a, err = New(s, h.clock, st); err != nil {
		t.Fatal(err)
	}
	h.want("later", h.to("18:00"), on, Override, "Device", NoLimit)
	h.want("a claim starts", h.claim(Claim{Source: "Rule/evening", Level: Normal, Value: off}), off, Normal, "Rule/evening", NoLimit)
}

// Under OverrideFor, a tap made while nothing sets the capability wins for its time, a claim that
// starts meanwhile included.
func TestATapWithNoWinnerWinsForItsTime(t *testing.T) {
	h := newHarness(t, noDefault, "10:00")
	h.a.Wrote(off)
	h.want("tap on", h.outside("Device", on), on, Override, "Device", NoLimit)
	h.to("10:30")
	h.want("a claim starts", h.claim(Claim{Source: "Rule/evening", Level: Normal, Value: off}), on, Override, "Device", NoLimit)
	h.want("its time is up", h.to("11:00"), off, Normal, "Rule/evening", NoLimit)
}

// A tap made while a claim set the capability ends, under OverrideUntilNext, when that claim ends
// and nothing sets it.
func TestATapEndsWhenNothingSetsTheCapabilityAnyMore(t *testing.T) {
	s := noDefault
	s.OverrideHold, s.OverrideUntilNext = 0, true
	h := newHarness(t, s, "10:00")
	h.claim(Claim{Source: "Rule/evening", Level: Normal, Value: on})
	h.want("tap off", h.outside("Device", off), off, Override, "Device", NoLimit)
	if d := h.release("Rule/evening"); !d.None || len(d.Claims) != 0 || d.Write {
		t.Errorf("after the claim: %+v", d)
	}
}
