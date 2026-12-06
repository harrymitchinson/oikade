package plugin

import (
	"encoding/json"
	"maps"
	"testing"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
)

// A device's ranges reach the hub as it reported them, from its report and from the discovered
// list, and the discovered list gives them back as the contract has them.
func TestADevicesRangesComeThrough(t *testing.T) {
	i, bus, rec := setup(t, online())
	payload := `{"devices":[{"id":"1000aa","found":true,"capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":16,"max":28}}}],
		"discovered":[{"id":"1000aa","capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":16,"max":28.5}}}]}`
	wantDelta(t, "devices", rejectedDelta(t, i, bus, root+"/devices", payload), map[string]uint64{})
	if got, want := rec.discovered[porch].Ranges, (map[string]capability.Range{capability.Setpoint: {Min: 16, Max: 28}}); !maps.Equal(got, want) {
		t.Errorf("porch's ranges = %v, want %v", got, want)
	}
	if got := i.Announced()["1000aa"].Ranges[capability.Setpoint]; got != (capability.Range{Min: 16, Max: 28}) {
		t.Errorf("announced range = %v, want 16 to 28", got)
	}
	if len(rec.inventory) != 1 || rec.inventory[0].Ranges[capability.Setpoint] != (capability.Range{Min: 16, Max: 28.5}) {
		t.Errorf("inventory = %+v, want 1000aa with its discovered range", rec.inventory)
	}
	listed, _ := i.Discovered()
	got, err := json.Marshal(listed[0].Ranges)
	if err != nil || string(got) != `{"setpoint":{"min":16,"max":28.5}}` {
		t.Errorf("discovered ranges encode as %s, %v", got, err)
	}
}

// A range Oikade can't use is dropped and counted, and the device keeps its other ranges and
// covers that capability in full.
func TestARangeOikadeCantUseIsDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		ranges string
		reason string
	}{
		"past its capability's":            {`{"setpoint":{"min":16,"max":60}}`, ReasonInvalidValue},
		"below its capability's":           {`{"setpoint":{"min":-1,"max":28}}`, ReasonInvalidValue},
		"empty":                            {`{"setpoint":{"min":28,"max":16}}`, ReasonInvalidValue},
		"of a capability that's no number": {`{"on":{"min":0,"max":1}}`, ReasonInvalidValue},
		"of a capability it lacks":         {`{"brightness":{"min":1,"max":100}}`, ReasonUnannouncedCapability},
		"of a capability Oikade lacks":     {`{"warmth":{"min":1,"max":100}}`, ReasonUnknownCapability},
	} {
		t.Run(name, func(t *testing.T) {
			i, bus, rec := setup(t, online())
			payload := `{"devices":[{"id":"1000aa","found":true,"capabilities":["on","setpoint","temperature"],"ranges":` +
				merge(tc.ranges, `{"temperature":{"min":-20,"max":60}}`) + `}],
				"discovered":[{"id":"1000aa","capabilities":["on","setpoint","temperature"],"ranges":` + tc.ranges + `}]}`
			wantDelta(t, "devices", rejectedDelta(t, i, bus, root+"/devices", payload), map[string]uint64{tc.reason: 2})
			want := map[string]capability.Range{capability.Temperature: {Min: -20, Max: 60}}
			if got := rec.discovered[porch].Ranges; !maps.Equal(got, want) {
				t.Errorf("porch's ranges = %v, want only temperature's", got)
			}
			if listed, _ := i.Discovered(); len(listed) != 1 || listed[0].Ranges != nil {
				t.Errorf("discovered = %+v, want 1000aa with no ranges", listed)
			}
		})
	}
}

// merge is two JSON objects' members in one.
func merge(a, b string) string {
	var x, y map[string]contract.Range
	_ = json.Unmarshal([]byte(a), &x)
	_ = json.Unmarshal([]byte(b), &y)
	maps.Copy(x, y)
	out, _ := json.Marshal(x)
	return string(out)
}
