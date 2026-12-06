package host

import (
	"maps"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/driver"
	pluginDriver "oikade.dev/internal/driver/plugin"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/registry"
	"oikade.dev/internal/store"
)

// A plugin's ranges go on record with its devices: a device it serves with the range it reports,
// which wins over its discovered list's, and one it only discovers with the list's.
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
		root.Devices(): `{"devices":[{"id":"study","found":true,"capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":16,"max":28}}}],
			"discovered":[{"id":"study","capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":5,"max":30}}},
				{"id":"hall","capabilities":["on","setpoint"],"ranges":{"setpoint":{"min":7,"max":30}}}]}`,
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
}
