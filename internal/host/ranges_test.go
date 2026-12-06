package host

import (
	"maps"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/driver"
	pluginDriver "oikade.dev/internal/driver/plugin"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/registry"
	"oikade.dev/internal/store"
)

// A plugin's ranges and gamuts go on record with its devices: a device it serves with what it
// reports, which wins over its discovered list's, and one it only discovers with the list's.
func TestAPluginsRangesGoOnRecord(t *testing.T) {
	data, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	reg, err := registry.Open(data.Namespace(registry.Namespace))
	if err != nil {
		t.Fatal(err)
	}
	devices := hub.NewStore(logging.Discard())
	known := newInventory(reg, data.Namespace(homeSettingsNamespace), data.Namespace(declaredNamespace), devices, nil, logging.Discard())
	key := driver.InstanceKey{Driver: driver.Plugin, Name: "heating"}
	known.attach(key)
	bus, root := mqtt.NewMemory(), contract.NewRoot("heating")
	inst := &pluginDriver.Instance{Key: key.ID, Root: root, Bus: bus, Sink: devices, Now: time.Now, Log: logging.Discard()}
	if err := inst.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(inst.Stop)
	for topic, payload := range map[string]string{
		root.Status(): `{"state":"online","contract":1}`,
		root.Devices(): `{"devices":[{"id":"study","found":true,"capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":16,"max":28}}},
				{"id":"lamp","found":true,"capabilities":["on","hue","saturation"],"gamut":` + gamutC + `}],
			"discovered":[{"id":"study","capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":5,"max":30}}},
				{"id":"hall","capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":7,"max":30}}},
				{"id":"lamp","capabilities":["on","hue","saturation"]},
				{"id":"strip","capabilities":["on","hue","saturation"],"gamut":` + gamutC + `}]}`,
	} {
		if err := bus.Publish(t.Context(), topic, []byte(payload), true); err != nil {
			t.Fatal(err)
		}
	}
	p := &plugins{log: logging.Discard(), known: known}
	p.pair(&hosted{name: "heating", key: key, root: root, driver: inst})
	for id, want := range map[string]capability.Range{"study": {Min: 16, Max: 28}, "hall": {Min: 7, Max: 30}} {
		d, ok := reg.ByID(instanceName(key), id)
		if got := (map[string]capability.Range{capability.Setpoint: want}); !ok || !maps.Equal(d.Ranges, got) {
			t.Errorf("%s on record = %+v, %v, want ranges %v", id, d, ok, got)
		}
	}
	want := color.Gamut{Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475}}
	for _, id := range []string{"lamp", "strip"} {
		if d, ok := reg.ByID(instanceName(key), id); !ok || d.Gamut != want {
			t.Errorf("%s on record = %+v, %v, want gamut %v", id, d, ok, want)
		}
	}
}

const gamutC = `{"red":{"x":0.6915,"y":0.3083},"green":{"x":0.17,"y":0.7},"blue":{"x":0.1532,"y":0.0475}}`
