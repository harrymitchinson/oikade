package host

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"

	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/mqtt/mqtttest"
	"oikade.dev/plugins/zigbee2mqtt"
)

const (
	zigbeeBase = zigbee2mqtt.DefaultBaseTopic
	// zigbeeBrokerEnv is the broker the fixture home's zigbee2mqtt.Config names: each test's own.
	zigbeeBrokerEnv = "OIKADE_TEST_ZIGBEE_BROKER"
	deskPlug        = "0x00124b0000000004"
	plugKey         = "zigbee/" + deskPlug
)

// fakeZigbee2MQTT does what a real one does on the broker: it retains its device list and, with
// device_options.retain, its state. It answers a /set by publishing the device's new state, and a
// /get by publishing its state.
type fakeZigbee2MQTT struct {
	bus *mqtt.Client

	mu     sync.Mutex
	writes []string
	gets   int
}

func startFakeZigbee2MQTT(t *testing.T, url string) *fakeZigbee2MQTT {
	t.Helper()
	return startFakeZigbee2MQTTRetaining(t, url, true)
}

func startFakeZigbee2MQTTRetaining(t *testing.T, url string, retain bool) *fakeZigbee2MQTT {
	t.Helper()
	// The connection lasts as long as this context.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	bus, err := mqtt.Connect(ctx, url, "fake-zigbee2mqtt")
	if err != nil {
		t.Fatal(err)
	}
	z := &fakeZigbee2MQTT{bus: bus}
	state := `{"state":"OFF"}`
	devices, err := os.ReadFile(filepath.Join("..", "..", "plugins", "zigbee2mqtt", "testdata", "bridge-devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = bus.Subscribe(ctx, zigbeeBase+"/"+deskPlug+"/set", func(m mqtt.Message) {
		z.mu.Lock()
		z.writes = append(z.writes, string(m.Payload))
		state = string(m.Payload)
		z.mu.Unlock()
		if err := bus.Publish(ctx, zigbeeBase+"/desk-plug", m.Payload, retain); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bus.Subscribe(ctx, zigbeeBase+"/"+deskPlug+"/get", func(mqtt.Message) {
		z.mu.Lock()
		z.gets++
		reply := state
		z.mu.Unlock()
		if err := bus.Publish(ctx, zigbeeBase+"/desk-plug", []byte(reply), retain); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	z.publish(t, "bridge/state", `{"state":"online"}`)
	if retain {
		z.publish(t, "desk-plug", state)
	}
	z.publish(t, "bridge/devices", string(devices))
	return z
}

func (z *fakeZigbee2MQTT) publish(t *testing.T, topic, payload string) {
	t.Helper()
	if err := z.bus.Publish(t.Context(), zigbeeBase+"/"+topic, []byte(payload), true); err != nil {
		t.Fatal(err)
	}
}

func TestZigbeeDevicesPairAndCanBeSetThroughAZigbee2MQTTYouRun(t *testing.T) {
	t.Parallel()
	url := mqtttest.StartBroker(t)
	z := startFakeZigbee2MQTT(t, url)
	r := prepare(t)
	r.env = append(r.env, zigbeeBrokerEnv+"="+url)
	r.launchWithout("--home", variant(t, "zigbee"), "--simulate", devicesFile(t))
	r.waitFor(func(l line) bool { return l.is(attached) })

	// Paired in Zigbee2MQTT, and usable with nothing else done.
	r.untilValue(plugKey, false)
	d := deviceOf(t, r.devices(), plugKey)
	if d.ID != deskPlug || d.Driver != "plugin/zigbee" || d.Endpoint == 0 {
		t.Fatalf("got %+v", d)
	}
	r.stdout(nil, "set", "hardware/"+plugKey+"/on", "on")
	r.untilValue(plugKey, true)
	z.mu.Lock()
	writes := append([]string(nil), z.writes...)
	z.mu.Unlock()
	if len(writes) != 1 || writes[0] != `{"state":"ON"}` {
		t.Fatalf("Zigbee2MQTT got %v", writes)
	}

	// With Zigbee2MQTT gone its devices read offline, and your automations carry on.
	z.publish(t, "bridge/state", `{"state":"offline"}`)
	r.until("the plug to go offline", func() bool {
		online := plugOnline(r)
		return online != nil && !*online
	})
	r.sync()
	r.change("bathroom-sensor", "humidity", 80)
	r.wrote("fan", true)

	z.publish(t, "bridge/state", `{"state":"online"}`)
	r.until("the plug to come back", func() bool {
		online := plugOnline(r)
		return online != nil && *online
	})
	r.stdout(nil, "set", "hardware/"+plugKey+"/on", "off")
	r.untilValue(plugKey, false)
}

// A Zigbee2MQTT that retains nothing still has the state of a device that can answer, straight after
// the plugin starts.
func TestAZigbeeDeviceThatRetainsNothingIsAskedForItsState(t *testing.T) {
	t.Parallel()
	url := mqtttest.StartBroker(t)
	z := startFakeZigbee2MQTTRetaining(t, url, false)
	r := prepare(t)
	r.env = append(r.env, zigbeeBrokerEnv+"="+url)
	r.launchWithout("--home", variant(t, "zigbee"), "--simulate", devicesFile(t))
	r.waitFor(func(l line) bool { return l.is(attached) })
	r.untilValue(plugKey, false)
	z.mu.Lock()
	gets := z.gets
	z.mu.Unlock()
	if gets != 1 {
		t.Fatalf("Zigbee2MQTT got %d /get requests, want 1", gets)
	}
}

func plugOnline(r *rig) *bool {
	for _, d := range r.status().Devices {
		if d.Hardware == plugKey {
			return d.Online
		}
	}
	return nil
}

// A process that dies leaves every device offline, and Zigbee2MQTT has no reason to say otherwise.
func TestZigbeeDevicesComeBackAfterThePluginDies(t *testing.T) {
	t.Parallel()
	url := mqtttest.StartBroker(t)
	startFakeZigbee2MQTT(t, url)
	r := prepare(t)
	r.env = append(r.env, zigbeeBrokerEnv+"="+url)
	r.launchWithout("--home", variant(t, "zigbee"), "--simulate", devicesFile(t))
	r.waitFor(func(l line) bool { return l.is(attached) })
	r.untilValue(plugKey, false)
	r.until("the plug to be online", func() bool {
		online := plugOnline(r)
		return online != nil && *online
	})

	connected := r.count(pluginConnected)
	if err := syscall.Kill(r.pluginPID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	r.until("the plugin to come back", func() bool { return r.count(pluginConnected) > connected })
	r.until("the plug to be online again", func() bool {
		online := plugOnline(r)
		return online != nil && *online
	})
	r.stdout(nil, "set", "hardware/"+plugKey+"/on", "on")
	r.untilValue(plugKey, true)
}

func TestAZigbeePluginWithNoBrokerSaysSo(t *testing.T) {
	t.Parallel()
	r := prepare(t)
	r.launchWithout("--home", variant(t, "zigbee"), "--simulate", devicesFile(t))
	r.waitFor(func(l line) bool { return l.is(attached) })
	r.until("the plugin to give up", func() bool { return r.count(pluginRestarted, "plugin", "zigbee") > 0 })
}

// pluginPID is the running plugin process, from the host's log, of the plugin the fields name if
// they do.
func (r *rig) pluginPID(fields ...any) int {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range slices.Backward(r.lines) {
		if pid, ok := l["pid"].(float64); ok && l.is(pluginStarted, fields...) {
			return int(pid)
		}
	}
	r.t.Fatal("no plugin process in the log")
	return 0
}
