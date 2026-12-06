package zigbee2mqtt

import (
	"encoding/json"
	"testing"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/devicetype"
)

// on is bound once, to the first property, so a second can't flip it.
func TestALightAndASwitchAtTheRootBindOnOnce(t *testing.T) {
	state := func(property string) expose {
		return expose{Name: "state", Type: exposeBinary, Property: property, ValueOn: "ON", ValueOff: "OFF"}
	}
	got := bindings([]expose{
		{Type: "light", Features: []expose{state("state")}},
		{Type: "switch", Features: []expose{state("state_backlight")}},
	})
	if len(got) != 1 || got[0].capability != capability.On || got[0].property != "state" {
		t.Fatalf("got %+v, want on bound to state alone", got)
	}
}

func TestALightSaysWhatItIs(t *testing.T) {
	state := expose{Name: "state", Type: exposeBinary, Property: "state", ValueOn: "ON", ValueOff: "OFF"}
	brightness := expose{Name: "brightness", Type: exposeNumeric, Property: "brightness"}
	white := expose{Name: "color_temp", Type: exposeNumeric, Property: "color_temp"}
	xy := expose{Name: "color_xy", Type: exposeComposite, Property: "color"}
	hs := expose{Name: "color_hs", Type: exposeComposite, Property: "color"}
	for name, tc := range map[string]struct {
		exposes []expose
		want    devicetype.Type
	}{
		"a dimmable light":  {[]expose{{Type: "light", Features: []expose{state, brightness}}}, devicetype.DimmableLight},
		"a white light":     {[]expose{{Type: "light", Features: []expose{state, brightness, white}}}, devicetype.ColorTemperatureLight},
		"a colour light":    {[]expose{{Type: "light", Features: []expose{state, brightness, white, xy, hs}}}, devicetype.ExtendedColorLight},
		"one without xy":    {[]expose{{Type: "light", Features: []expose{state, brightness, white, hs}}}, devicetype.ExtendedColorLight},
		"one with no white": {[]expose{{Type: "light", Features: []expose{state, brightness, hs}}}, devicetype.DimmableLight},
		"one with no level": {[]expose{{Type: "light", Features: []expose{state, white, xy}}}, devicetype.OnOffLight},
		"an on/off light":   {[]expose{{Type: "light", Features: []expose{state}}}, devicetype.OnOffLight},
		"a switch":          {[]expose{{Type: "switch", Features: []expose{state}}}, ""},
		"a switch, first":   {[]expose{{Type: "switch", Features: []expose{state}}, {Type: "light", Features: []expose{state}}}, ""},
		"a light, first":    {[]expose{{Type: "light", Features: []expose{state}}, {Type: "switch", Features: []expose{state}}}, devicetype.OnOffLight},
		"a gang of a light": {[]expose{{Type: "light", Endpoint: "l1", Features: []expose{state}}}, ""},
		"a sensor":          {[]expose{{Type: exposeNumeric, Name: "temperature"}}, ""},
	} {
		if got := deviceType(tc.exposes); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A software_build_id that isn't a string costs nothing but itself: the list still parses.
func TestAFirmwareThatIsntAStringLeavesTheListWhole(t *testing.T) {
	var list []bridgeDevice
	raw := `[{"ieee_address":"0x1","software_build_id":7,"definition":{"vendor":"IKEA","model":"E1603"}},
		{"ieee_address":"0x2","software_build_id":"2.3.087"}]`
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list) != 2 {
		t.Fatalf("got %d devices, %v", len(list), err)
	}
	if fw, ok := list[1].SoftwareBuildID.(string); !ok || fw != "2.3.087" {
		t.Errorf("the second device's firmware is %v", list[1].SoftwareBuildID)
	}
}
