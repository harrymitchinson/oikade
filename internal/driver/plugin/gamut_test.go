package plugin

import (
	"encoding/json"
	"testing"

	"oikade.dev/internal/color"
)

const gamutC = `{"red":{"x":0.6915,"y":0.3083},"green":{"x":0.17,"y":0.7},"blue":{"x":0.1532,"y":0.0475}}`

var wantGamutC = color.Gamut{Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475}}

// A light's gamut reaches the hub as it reported it, from its report and from the discovered list,
// and the discovered list gives it back as the contract has it.
func TestALightsGamutComesThrough(t *testing.T) {
	i, bus, rec := setup(t, online())
	payload := `{"devices":[{"id":"1000aa","found":true,"capabilities":["on","hue","saturation"],"gamut":` + gamutC + `}],
		"discovered":[{"id":"1000aa","capabilities":["on","hue","saturation"],"gamut":` + gamutC + `}]}`
	wantDelta(t, "devices", rejectedDelta(t, i, bus, root+"/devices", payload), map[string]uint64{})
	if got := rec.discovered[porch].Gamut; got != wantGamutC {
		t.Errorf("porch's gamut = %v, want gamut C", got)
	}
	if got := i.Announced()["1000aa"].Gamut; got != wantGamutC {
		t.Errorf("announced gamut = %v, want gamut C", got)
	}
	if len(rec.inventory) != 1 || rec.inventory[0].Gamut != wantGamutC {
		t.Errorf("inventory = %+v, want 1000aa with gamut C", rec.inventory)
	}
	listed, _ := i.Discovered()
	got, err := json.Marshal(listed[0].Gamut)
	if err != nil || string(got) != gamutC {
		t.Errorf("discovered gamut encodes as %s, %v", got, err)
	}
}

// A gamut Oikade can't use is dropped and counted, and the device keeps the rest of its report, so
// its colours aren't fitted.
func TestAGamutOikadeCantUseIsDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		capabilities, gamut, reason string
	}{
		"on a device without hue": {`["on","color-temperature"]`, gamutC, ReasonUnannouncedCapability},
		"with a point past 1": {
			`["on","hue","saturation"]`,
			`{"red":{"x":0.6915,"y":0.3083},"green":{"x":0.17,"y":1.2},"blue":{"x":0.1532,"y":0.0475}}`, ReasonInvalidValue,
		},
		"with a point below 0": {
			`["on","hue","saturation"]`,
			`{"red":{"x":0.6915,"y":0.3083},"green":{"x":0.17,"y":0.7},"blue":{"x":-0.1,"y":0.0475}}`, ReasonInvalidValue,
		},
		"that's no triangle": {
			`["on","hue","saturation"]`, `{"red":{"x":0.2,"y":0.2},"green":{"x":0.4,"y":0.4},"blue":{"x":0.6,"y":0.6}}`, ReasonInvalidValue,
		},
	} {
		t.Run(name, func(t *testing.T) {
			i, bus, rec := setup(t, online())
			payload := `{"devices":[{"id":"1000aa","found":true,"capabilities":` + tc.capabilities + `,"gamut":` + tc.gamut + `}],
				"discovered":[{"id":"1000aa","capabilities":` + tc.capabilities + `,"gamut":` + tc.gamut + `}]}`
			wantDelta(t, "devices", rejectedDelta(t, i, bus, root+"/devices", payload), map[string]uint64{tc.reason: 2})
			if d := rec.discovered[porch]; !d.Found || !d.Gamut.IsZero() {
				t.Errorf("porch = %+v, want it found with no gamut", d)
			}
			if listed, _ := i.Discovered(); len(listed) != 1 || listed[0].Gamut != nil {
				t.Errorf("discovered = %+v, want 1000aa with no gamut", listed)
			}
		})
	}
}
