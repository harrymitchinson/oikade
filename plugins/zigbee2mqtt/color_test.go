package zigbee2mqtt

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
)

// colourLight is a light of these color features (`"color_xy"` and `"color_hs"`), with a brightness
// and a colour temperature of 153 to 500 mireds, as lamp. It's on.
func colourLight(t *testing.T, colors ...string) (*Instance, *mqtt.Memory, *recorder) {
	t.Helper()
	i, bus, rec, _ := colourLightOnClock(t, colors...)
	return i, bus, rec
}

func colourLightOnClock(t *testing.T, colors ...string) (*Instance, *mqtt.Memory, *recorder, *clock) {
	t.Helper()
	features := make([]map[string]any, 0, 3+len(colors))
	features = append(features,
		map[string]any{"type": "binary", "name": "state", "property": "state", "value_on": "ON", "value_off": "OFF", "access": 7},
		map[string]any{"type": "numeric", "name": "brightness", "property": "brightness", "value_max": 254, "access": 7},
		map[string]any{"type": "numeric", "name": "color_temp", "property": "color_temp", "value_min": 153, "value_max": 500, "access": 7},
	)
	for _, c := range colors {
		features = append(features, map[string]any{"type": "composite", "name": c, "property": "color", "access": 7})
	}
	list, err := json.Marshal([]any{map[string]any{
		"ieee_address": fixtureIEEE, "friendly_name": fixtureIEEE, "type": "Router",
		"definition": map[string]any{"vendor": "Acme", "model": "C1", "exposes": []any{map[string]any{"type": "light", "features": features}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	bus := mqtt.NewMemory()
	_ = bus.Publish(t.Context(), "z2m/bridge/devices", list, true)
	rec := newRecorder()
	clk := &clock{now: time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)}
	i := &Instance{
		Key: dev("z2m"), BaseTopic: "z2m", Bus: bus, Sink: rec,
		Now: clk.Now, afterFunc: clk.afterFunc, Log: logging.Discard(),
		// No /get goes out.
		getInterval: time.Hour,
	}
	i.SetDevices(map[string]ident.ID{fixtureIEEE: lamp})
	if err := i.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Stop)
	report(t, bus, `{"state":"ON"}`)
	return i, bus, rec, clk
}

// changed is what the updates since n changed, by capability.
func (r *recorder) changed(n int) map[string]any {
	out := map[string]any{}
	for _, u := range r.since(n) {
		out[u.Capability] = u.Value
	}
	return out
}

func TestALightShowingAColourHasNoWhite(t *testing.T) {
	_, bus, rec := colourLight(t, "color_xy", "color_hs")
	if got := rec.discovered[lamp].DeviceType; got != contract.ExtendedColorLight {
		t.Fatalf("the light is %q, want ExtendedColorLight", got)
	}
	n := rec.count()
	report(t, bus, `{"color_mode":"color_temp","color_temp":370,"color":{"x":0.4599,"y":0.4106}}`)
	if got := rec.changed(n)[capability.ColorTemperature]; got != 1e6/370.0 {
		t.Errorf("in color_temp mode, color-temperature is %v, want %v", got, 1e6/370.0)
	}

	// Zigbee2MQTT works a color_temp out from the colour, which isn't the light's white.
	n = rec.count()
	report(t, bus, `{"color_mode":"xy","color_temp":500,"color":{"x":0.1532,"y":0.0475,"hue":240,"saturation":100}}`)
	got := rec.changed(n)
	want := color.XY{X: 0.1532, Y: 0.0475}.HS()
	if v, ok := got[capability.ColorTemperature]; !ok || v != nil {
		t.Errorf("in xy mode, color-temperature is %v (reported %t), want null", v, ok)
	}
	if h, s := got[capability.Hue], got[capability.Saturation]; h != roundTo(want.Hue, 2) || s != roundTo(want.Saturation, 2) {
		t.Errorf("in xy mode, hue and saturation are %v and %v, want those of its xy, %.2f and %.2f", h, s, want.Hue, want.Saturation)
	}

	// Still showing a colour, it has no white to report, and nothing changes.
	n = rec.count()
	report(t, bus, `{"color_mode":"hs","color":{"x":0.1532,"y":0.0475}}`)
	if got := rec.since(n); len(got) != 0 {
		t.Errorf("a repeat of the colour changed %+v", got)
	}

	n = rec.count()
	report(t, bus, `{"color_mode":"color_temp","color_temp":250}`)
	if got := rec.changed(n)[capability.ColorTemperature]; got != 4000.0 {
		t.Errorf("back in color_temp mode, color-temperature is %v, want 4000", got)
	}
}

// A colour light's color_temp with no color_mode may be one Zigbee2MQTT worked out from its colour,
// so it isn't taken. A light without a colour has only its white, and its color_temp is.
func TestAWhiteWithNoModeIsTakenOnlyFromAWhiteLight(t *testing.T) {
	_, bus, rec := colourLight(t, "color_xy")
	n := rec.count()
	report(t, bus, `{"color_temp":500,"color":{"x":0.1532,"y":0.0475}}`)
	if v, ok := rec.changed(n)[capability.ColorTemperature]; ok {
		t.Errorf("a colour light's color_temp with no mode was taken, as %v", v)
	}
	_, bus, rec = colourLight(t)
	n = rec.count()
	report(t, bus, `{"color_temp":500}`)
	if v := rec.changed(n)[capability.ColorTemperature]; v != 2000.0 {
		t.Errorf("a white light's color_temp with no mode is %v, want 2000", v)
	}
}

// A light first heard showing a colour has no white, which isn't a change, nor asked for.
func TestAWhiteNeverShownIsNotReported(t *testing.T) {
	i, bus, rec := colourLight(t, "color_xy")
	n := rec.count()
	report(t, bus, `{"color_mode":"xy","color_temp":500,"color":{"x":0.1532,"y":0.0475}}`)
	if _, ok := rec.changed(n)[capability.ColorTemperature]; ok {
		t.Errorf("a white the light hasn't shown was reported: %+v", rec.since(n))
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.knownLocked(fixtureIEEE, capability.ColorTemperature) {
		t.Error("a white the light doesn't have would be asked for")
	}
}

func setColor(h, s float64) []contract.SetValue {
	return []contract.SetValue{{Capability: capability.Hue, Value: h}, {Capability: capability.Saturation, Value: s}}
}

func TestAColourIsOneSet(t *testing.T) {
	xy := color.HS{Hue: 230, Saturation: 70}.XY()
	for _, c := range []struct {
		name   string
		colors []string
		values []contract.SetValue
		want   map[string]any
	}{
		{"a white", []string{"color_xy"}, []contract.SetValue{{Capability: capability.ColorTemperature, Value: 2700.0}},
			map[string]any{"color_temp": 370.0}},
		{"a colour, as xy", []string{"color_xy", "color_hs"}, setColor(230, 70),
			map[string]any{"color": map[string]any{"x": roundTo(xy.X, 4), "y": roundTo(xy.Y, 4)}}},
		{"a colour, to a light without xy", []string{"color_hs"}, setColor(230, 70),
			map[string]any{"color": map[string]any{"hue": 230.0, "saturation": 70.0}}},
		{"a colour, with an on", []string{"color_hs"}, append(setColor(230, 70), setOn),
			map[string]any{"color": map[string]any{"hue": 230.0, "saturation": 70.0}, "state": "ON"}},
	} {
		i, bus, _ := colourLight(t, c.colors...)
		if err := i.Set(t.Context(), lamp, c.values...); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		sent := bus.Sent(lightSet)
		if len(sent) != 1 {
			t.Fatalf("%s: sent %v, want one /set", c.name, sent)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(sent[0]), &got); err != nil {
			t.Fatal(err)
		}
		if g, w := mustJSON(t, got), mustJSON(t, c.want); g != w {
			t.Errorf("%s: sent %s, want %s", c.name, g, w)
		}
	}

	i, bus, _ := colourLight(t, "color_xy")
	for name, values := range map[string][]contract.SetValue{
		"a hue alone":          {{Capability: capability.Hue, Value: 230.0}},
		"a saturation alone":   {{Capability: capability.Saturation, Value: 70.0}},
		"a white and a colour": append(setColor(230, 70), contract.SetValue{Capability: capability.ColorTemperature, Value: 2700.0}),
		"a hue twice":          append(setColor(230, 70), contract.SetValue{Capability: capability.Hue, Value: 10.0}),
	} {
		if err := i.Set(t.Context(), lamp, values...); err == nil {
			t.Errorf("Set took %s", name)
		}
	}
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a refused set sent %v", sent)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// What a light is sent comes back, in Zigbee2MQTT's report of it, as what was written, so the engine
// doesn't read it as somebody's change.
func TestAColourWrittenIsReadBackAsIt(t *testing.T) {
	for _, colors := range [][]string{{"color_xy", "color_hs"}, {"color_hs"}} {
		for _, want := range []capability.LightColor{capability.HS(230, 70), capability.HS(12.34, 98.76), capability.HS(0, 3), capability.White(2237), capability.White(6500)} {
			i, bus, rec := colourLight(t, colors...)
			values := []contract.SetValue{{Capability: capability.ColorTemperature, Value: want.Kelvin}}
			mode := modeWhite
			if !want.White {
				values, mode = setColor(want.Hue, want.Saturation), colorXY
			}
			if err := i.Set(t.Context(), lamp, values...); err != nil {
				t.Fatal(err)
			}
			// Zigbee2MQTT reports the colour it sent the light.
			var sent map[string]any
			if err := json.Unmarshal([]byte(bus.Sent(lightSet)[0]), &sent); err != nil {
				t.Fatal(err)
			}
			sent["color_mode"] = mode
			echo, _ := json.Marshal(sent)
			n := rec.count()
			report(t, bus, string(echo))
			got, ok := capability.Shown(rec.changed(n))
			if !ok || !capability.NearColor(got, want) {
				t.Errorf("%v: %s came back as %v, %t", colors, want, got, ok)
			}
		}
	}
}

func TestOnlyLuxIsIlluminance(t *testing.T) {
	raw := expose{Type: exposeNumeric, Name: "illuminance", Property: "illuminance"}
	lux := expose{Type: exposeNumeric, Name: "illuminance", Property: "illuminance", Unit: "lx"}
	lux1 := expose{Type: exposeNumeric, Name: "illuminance_lux", Property: "illuminance_lux", Unit: "lx"}
	for name, c := range map[string]struct {
		exposes []expose
		want    string
	}{
		"Zigbee2MQTT 2's":      {[]expose{lux}, "illuminance"},
		"Zigbee2MQTT 1's":      {[]expose{raw, lux1}, "illuminance_lux"},
		"a raw reading, alone": {[]expose{raw}, ""},
	} {
		var got string
		for _, b := range bindings(c.exposes) {
			if b.capability == capability.Illuminance {
				got = b.property
			}
		}
		if got != c.want {
			t.Errorf("%s: illuminance is bound to %q, want %q", name, got, c.want)
		}
	}
}

// A colour temperature that isn't one, such as Zigbee2MQTT's 0 for a light that hasn't said, is
// dropped.
func TestAWhiteOfNoMiredsIsDropped(t *testing.T) {
	b := binding{capability: capability.ColorTemperature, mireds: true}
	for _, raw := range []any{0.0, -1.0, "warm", nil} {
		if v, err := b.decode(raw); err == nil {
			t.Errorf("%v decoded as %v", raw, v)
		}
	}
	if v, err := b.decode(250.0); err != nil || math.Abs(v.(float64)-4000) > 1e-9 {
		t.Errorf("250 mireds decoded as %v, %v, want 4000 K", v, err)
	}
}
