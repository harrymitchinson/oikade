package overkiz

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/mqtt/mqtttest"
	"oikade.dev/internal/testkit"
	"oikade.dev/sdk/plugin"
)

const (
	waitLimit = 20 * time.Second
	token     = "developer-mode-token"
	password  = "correct horse"
	kitchen   = "io.11111111"
	patio     = "io.22222222"
	kitchenAt = "io://1234-5678-9012/11111111"
)

var root = contract.NewRoot("tahoma")

// fast keeps the real timing's order, in less time.
var fast = timing{
	poll: 20 * time.Millisecond, busy: 5 * time.Millisecond, read: 20 * time.Millisecond, retry: 10 * time.Millisecond, retryMax: 40 * time.Millisecond,
	limited: 50 * time.Millisecond, refused: time.Hour,
	request: 2 * time.Second, set: 2 * time.Second, execution: time.Minute,
}

// logs is a log the tests can read.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logs) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), `"msg":"`+msg+`"`)
}

// bench is the plugin under a broker, with its topics as last published.
type bench struct {
	t      *testing.T
	hub    *fakeHub
	logs   *logs
	broker string

	mu     sync.Mutex
	topics map[string]string

	plugin *plugin.Plugin
}

// start starts the plugin on the fake hub, with the hub's token in its config.
func start(t *testing.T, hub *fakeHub, declared ...string) *bench {
	t.Helper()
	// With the newline the environment can leave after it, which is no part of it.
	return startWith(t, hub, Local{Address: hub.address(), Token: token + "\n", PIN: hubPIN, roots: hub.ca}, fast, declared...)
}

// cloudFast is fast, with a longer retryMax, as the cloud's is.
var cloudFast = func() timing { t := fast; t.retryMax = 50 * time.Millisecond; return t }()

// startCloud starts the plugin on the fake Cozytouch cloud, as Thermor's, with password as its
// Password.
func startCloud(t *testing.T, cloud *fakeHub, password string, timings timing, declared ...string) *bench {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: cloud.roots()}
	account := Cozytouch{
		Brand: Thermor, Username: "someone@example.com", Password: password,
		atlanticAPI: cloud.server.URL, endpoint: cloud.server.URL + cloudAPI, transport: transport,
	}
	return startWith(t, cloud, account, timings, declared...)
}

func startWith(t *testing.T, hub *fakeHub, account Account, timings timing, declared ...string) *bench {
	t.Helper()
	broker := mqtttest.StartBroker(t)
	b := &bench{t: t, hub: hub, logs: &logs{}, broker: broker, topics: map[string]string{}}
	listening, stopListening := context.WithCancel(t.Context())
	t.Cleanup(stopListening)
	bus, err := mqtt.Connect(listening, broker, "overkiz-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Subscribe(listening, root.Filter(), func(m mqtt.Message) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.topics[m.Topic] = string(m.Payload)
	}); err != nil {
		t.Fatal(err)
	}

	env := plugin.Environment{MQTTURL: broker, Root: root}
	devices := make([]contract.DeclaredDevice, 0, len(declared))
	for _, id := range declared {
		devices = append(devices, contract.DeclaredDevice{ID: id, Name: id, DisplayName: id})
	}
	handler := newHandler(account, devices, timings, slog.New(slog.NewJSONHandler(b.logs, nil)))
	ctx, cancel := context.WithCancel(t.Context())
	started, startCancel := context.WithTimeout(ctx, waitLimit)
	defer startCancel()
	b.plugin, err = plugin.Start(started, plugin.Options{Environment: env, OnSet: handler.Set, Logger: slog.New(slog.NewJSONHandler(b.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := handler.Serve(ctx, b.plugin); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = b.plugin.Close(context.Background()) //nolint:usetesting // t.Context() is done once cleanups run
	})
	return b
}

func (b *bench) topic(name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.topics[name]
}

// eventually waits for ok, and shows the topics if it never holds.
func (b *bench) eventually(what string, ok func() bool) {
	b.t.Helper()
	defer func() {
		if b.t.Failed() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.t.Logf("Topics: %v", b.topics)
		}
	}()
	testkit.Eventually(b.t, what, ok)
}

func (b *bench) devices() contract.Devices {
	b.t.Helper()
	var d contract.Devices
	if raw := b.topic(root.Devices()); raw != "" {
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			b.t.Fatal(err)
		}
	}
	return d
}

func (b *bench) status() contract.Status {
	b.t.Helper()
	var s contract.Status
	if raw := b.topic(root.Status()); raw != "" {
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			b.t.Fatal(err)
		}
	}
	return s
}

func (b *bench) waitAvailability(id, want string) {
	b.t.Helper()
	b.eventually(fmt.Sprintf("%s %s", id, want), func() bool { return b.topic(root.Availability(id)) == want })
}

func (b *bench) waitState(id, want string) {
	b.t.Helper()
	b.eventually(fmt.Sprintf("%s state %s", id, want), func() bool { return b.topic(root.State(id)) == want })
}

// listening waits for the plugin to fetch events, so an event the hub queues from then on is heard.
func (b *bench) listening() {
	b.t.Helper()
	fetched := b.hub.count("/events/*/fetch")
	b.eventually("a fetch of events", func() bool { return b.hub.count("/events/*/fetch") > fetched })
}

// set writes as the host does, on the set topic.
func (b *bench) set(id string, payload string) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	c, err := mqtt.Connect(ctx, b.broker, "overkiz-host")
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = c.Disconnect(context.Background()) }()
	if err := c.Publish(ctx, root.Set(id), []byte(payload), false); err != nil {
		b.t.Fatal(err)
	}
}

func TestTheHubsShuttersAreReportedByAStableID(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub, "io.99999999")
	b.waitState(kitchen, `{"position":0}`)
	b.waitState(patio, `{"position":40}`)
	b.waitAvailability(kitchen, "online")

	got := b.devices()
	want := []contract.DeviceReport{
		{ID: kitchen, Found: true, Manufacturer: "Somfy", Model: "io:RollerShutterGenericIOComponent", Capabilities: []string{"position"}},
		{ID: patio, Found: true, Model: "io:VerticalExteriorAwningIOComponent", Capabilities: []string{"position"}},
		// On record and not on the hub: not found, and kept.
		{ID: "io.99999999"},
	}
	if !reflect.DeepEqual(got.Devices, want) {
		t.Errorf("devices:\n got %+v\nwant %+v", got.Devices, want)
	}
	// The sub-device folds into its screen, and the pod and the RTS blind aren't served.
	if len(got.Discovered) != 2 || got.Discovered[0].Name != "Kitchen shutter" || got.Discovered[1].Name != "Patio screen" {
		t.Errorf("discovered: %+v", got.Discovered)
	}
	if s := b.status(); s.State != contract.Online || s.Error != "" {
		t.Errorf("status: %+v", s)
	}
	for _, widget := range []string{"Pod", "UpDownRollerShutter"} {
		if !strings.Contains(b.logs.String(), `"widget":"`+widget+`"`) {
			t.Errorf("%s not logged as skipped:\n%s", widget, b.logs.String())
		}
	}
	if strings.Contains(b.logs.String(), "LightSensor") {
		t.Errorf("a sub-device was logged as a kind of its own:\n%s", b.logs.String())
	}
}

func TestASetIsAnExecutionAndReportsFollowTheShutter(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub)
	b.waitState(kitchen, `{"position":0}`)
	b.listening()

	b.set(kitchen, `{"position":75}`)
	b.eventually("an execution", func() bool { return len(hub.executions()) == 1 })
	want := map[string]any{"label": "Oikade", "actions": []any{map[string]any{
		"deviceURL": kitchenAt, "commands": []any{map[string]any{"name": "setClosure", "parameters": []any{float64(75)}}},
	}}}
	if got := hub.executions()[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("executed %v, want %v", got, want)
	}
	// The plugin reports what the shutter says on the way, not what it was told.
	if got := b.topic(root.State(kitchen)); got != `{"position":0}` {
		t.Errorf("state after the write: %s", got)
	}
	hub.closure(kitchenAt, 30)
	b.waitState(kitchen, `{"position":30}`)
	hub.event(map[string]any{"name": eventExecutionChanged, "execId": "exec-1", "newState": execCompleted})
	hub.closure(kitchenAt, 75)
	b.waitState(kitchen, `{"position":75}`)
}

func TestTheHubGoingAwayLeavesEveryDeviceOfflineUntilItsBack(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub)
	b.waitAvailability(kitchen, "online")

	hub.set(func(h *fakeHub) { h.down = true })
	b.waitAvailability(kitchen, "offline")
	b.waitAvailability(patio, "offline")
	b.eventually("the plugin's problem", func() bool { return strings.Contains(b.status().Error, "could not reach") })
	if s := b.status(); s.State != contract.Online {
		t.Errorf("the plugin went %s with its hub", s.State)
	}
	// Its devices stay on record, and it says it can't see the hub's list rather than that it's empty.
	if d := b.devices(); len(d.Devices) != 2 || !d.Devices[0].Found || d.Discovered != nil {
		t.Errorf("devices while the hub is down: %+v", d)
	}
	b.set(patio, `{"position":10}`)

	hub.set(func(h *fakeHub) { h.down = false })
	b.waitAvailability(kitchen, "online")
	b.eventually("the problem to clear", func() bool { return b.status().Error == "" })
	if n := len(hub.executions()); n != 0 {
		t.Errorf("a write while the hub was down was sent later: %d executions", n)
	}
}

// A refused token is tried again only after refused, an hour, since trying it over and over could
// lock the account.
func TestARefusedTokenIsTriedAgainHourly(t *testing.T) {
	hub := newFakeHub(t)
	w := newWaits()
	timings := fast
	timings.backoff = w.backoff
	b := startWith(t, hub, Local{Address: hub.address(), Token: "not-the-token", PIN: hubPIN, roots: hub.ca}, timings, kitchen)
	if d := w.next(t); d != time.Hour {
		t.Fatalf("waited %s after a refused token, want refused's hour", d)
	}
	b.eventually("the refusal", func() bool {
		e := b.status().Error
		return strings.HasPrefix(e, "the TaHoma hub at "+hub.address()+" refused the login: check overkiz.Local's Token (") &&
			strings.HasSuffix(e, ")")
	})
	if d := b.devices(); len(d.Devices) != 1 || d.Devices[0].Found {
		t.Errorf("devices before a login: %+v", d)
	}
	if strings.Contains(b.status().Error+b.logs.String(), "not-the-token") {
		t.Errorf("the token is in the status or the log:\n%s", b.logs.String())
	}
	tries := hub.count("/setup/devices")
	if tries != 1 {
		t.Errorf("tried a refused token %d times before waiting, want once", tries)
	}
	w.pass <- struct{}{}
	if d := w.next(t); d != time.Hour {
		t.Fatalf("waited %s after the token was refused again, want refused's hour", d)
	}
	if n := hub.count("/setup/devices"); n != tries+1 {
		t.Errorf("tried a refused token %d times after the hour, want once", n-tries)
	}
}

func TestAForgottenListenerIsRegisteredAgain(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub)
	b.waitState(kitchen, `{"position":0}`)
	b.listening()
	reads := hub.count("/setup/devices")

	hub.forget()
	// A change made while no listener heard it is read with the setup.
	hub.set(func(h *fakeHub) { h.setup[1]["states"].([]any)[1].(map[string]any)["value"] = 55 })
	b.waitState(kitchen, `{"position":55}`)
	if hub.count("/events/register") < 2 || hub.count("/setup/devices") <= reads {
		t.Errorf("registered %d times and read the setup %d times", hub.count("/events/register"), hub.count("/setup/devices"))
	}
	hub.closure(kitchenAt, 60)
	b.waitState(kitchen, `{"position":60}`)
}

// waits stands in for the plugin's backoff: it records each wait the plugin asks for, and lets one
// pass only when the test says so.
type waits struct {
	asked chan time.Duration
	pass  chan struct{}
}

func newWaits() *waits { return &waits{asked: make(chan time.Duration, 16), pass: make(chan struct{})} }

func (w *waits) backoff(ctx context.Context, d time.Duration) {
	w.asked <- d
	select {
	case <-ctx.Done():
	case <-w.pass:
	}
}

// next is the next wait the plugin asks for.
func (w *waits) next(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-w.asked:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("the plugin never backed off")
		return 0
	}
}

// A hub that says there are too many requests is left alone for the limit's wait.
func TestTooManyRequestsBacksOff(t *testing.T) {
	hub := newFakeHub(t)
	w := newWaits()
	timings := fast
	timings.limited, timings.backoff = time.Minute, w.backoff
	b := startWith(t, hub, Local{Address: hub.address(), Token: token, PIN: hubPIN, roots: hub.ca}, timings)
	b.waitAvailability(kitchen, "online")
	hub.set(func(h *fakeHub) { h.limited = true })
	if d := w.next(t); d != time.Minute {
		t.Fatalf("waited %s, want the limit's minute", d)
	}
	b.eventually("the limit", func() bool { return strings.Contains(b.status().Error, "too many requests: trying again in 1m0s") })
	b.waitAvailability(kitchen, "offline")
	asked := hub.total()
	time.Sleep(10 * fast.poll)
	if n := hub.total() - asked; n != 0 {
		t.Errorf("asked the hub %d times while it said to wait", n)
	}
	hub.set(func(h *fakeHub) { h.limited = false })
	w.pass <- struct{}{}
	b.waitAvailability(kitchen, "online")
}

func TestAnAddedDeviceIsReadWithTheSetup(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub)
	b.waitState(kitchen, `{"position":0}`)
	b.listening()
	hub.set(func(h *fakeHub) {
		h.setup = append(h.setup, map[string]any{
			"deviceURL": "io://1234-5678-9012/33333333", "label": "Office shutter", "widget": "PositionableRollerShutter",
			"controllableName": "io:RollerShutterGenericIOComponent", "available": true, "enabled": true,
			"states": []any{map[string]any{"name": "core:ClosureState", "type": 1, "value": 100}},
		})
	})
	hub.event(map[string]any{"name": eventCreated, "deviceURL": "io://1234-5678-9012/33333333"})
	b.waitState("io.33333333", `{"position":100}`)
	if n := b.logs.count("Skipped Overkiz device of a kind the plugin doesn't serve"); n != 2 {
		t.Errorf("logged %d skipped kinds after reading the setup again, want the 2 from the first", n)
	}

	hub.event(map[string]any{"name": eventUnavailable, "deviceURL": kitchenAt})
	b.waitAvailability(kitchen, "offline")
	hub.event(map[string]any{"name": eventAvailable, "deviceURL": kitchenAt})
	b.waitAvailability(kitchen, "online")
}

func TestAShutterThatCantSayWhereItIsLeavesTheRestWorking(t *testing.T) {
	hub := newFakeHub(t)
	// Uncalibrated: no closure the plugin can read.
	hub.set(func(h *fakeHub) {
		h.setup[1]["states"] = []any{map[string]any{"name": "core:ClosureState", "type": 1, "value": -1}}
	})
	b := start(t, hub)
	b.waitState(patio, `{"position":40}`)
	b.waitAvailability(kitchen, "online")
	if got := b.topic(root.State(kitchen)); got != `{}` {
		t.Errorf("state of a shutter with no position: %s", got)
	}
	if s := b.status(); s.Error != "" {
		t.Errorf("status: %+v", s)
	}
	b.listening()
	hub.closure(kitchenAt, 20)
	b.waitState(kitchen, `{"position":20}`)
}

func TestADeviceListedAsNumberOneKeepsItsSubDevices(t *testing.T) {
	hub := newFakeHub(t)
	hub.set(func(h *fakeHub) { h.setup[3]["deviceURL"] = "io://1234-5678-9012/22222222#1" })
	b := start(t, hub)
	b.waitState(patio, `{"position":40}`)
	b.listening()
	// Its events name it with the #1.
	hub.closure("io://1234-5678-9012/22222222#1", 70)
	b.waitState(patio, `{"position":70}`)
	if strings.Contains(b.logs.String(), "LightSensor") {
		t.Errorf("its sub-device was logged as a kind of its own:\n%s", b.logs.String())
	}
}

func TestAFailedExecutionReadsTheDeviceAgain(t *testing.T) {
	hub := newFakeHub(t)
	b := start(t, hub)
	b.waitState(kitchen, `{"position":0}`)
	b.listening()
	reads := hub.count("/setup/devices")
	b.set(kitchen, `{"position":100}`)
	b.eventually("an execution", func() bool { return len(hub.executions()) == 1 })
	// It stopped part way, and the hub never said so in an event.
	hub.set(func(h *fakeHub) { h.setup[1]["states"].([]any)[1].(map[string]any)["value"] = 35 })
	hub.event(map[string]any{"name": eventExecutionChanged, "execId": "exec-1", "newState": execFailed, "failureType": "WHILEEXEC_BLOCKED_BY_HAZARD"})
	b.waitState(kitchen, `{"position":35}`)
	if hub.count("/setup/devices") <= reads {
		t.Error("the setup wasn't read again")
	}
	// A value it can't send is refused, and nothing is sent.
	b.set(kitchen, `{"position":true}`)
	time.Sleep(20 * fast.poll)
	if n := len(hub.executions()); n != 1 {
		t.Errorf("%d executions after a write of true, want 1", n)
	}
}

const (
	radiator   = "io.9876543"
	radiatorAt = "io://0812-1234-5678/9876543#1"
)

func TestAThermorAccountLogsInAndServesItsRadiator(t *testing.T) {
	cloud := newFakeCloud(t)
	b := startCloud(t, cloud, password, cloudFast)
	b.waitState(radiator, `{"on":true,"setpoint":21,"temperature":18.5}`)
	b.waitAvailability(radiator, "online")
	want := []contract.DeviceReport{{
		ID: radiator, Found: true, Manufacturer: "Thermor", Model: "io:AtlanticElectricalTowelDryerIOComponent",
		Capabilities: []string{"on", "setpoint", "temperature"},
	}}
	if got := b.devices().Devices; !reflect.DeepEqual(got, want) {
		t.Errorf("devices:\n got %+v\nwant %+v", got, want)
	}
	// The consumption sensor at #2 folds in, and isn't a kind of its own.
	if strings.Contains(b.logs.String(), "CumulativeElectricPowerConsumptionSensor") {
		t.Errorf("a sub-device was logged as a kind of its own:\n%s", b.logs.String())
	}

	b.listening()
	b.set(radiator, `{"setpoint":19.5}`)
	b.eventually("an execution", func() bool { return len(cloud.executions()) == 1 })
	if got := fmt.Sprint(cloud.executions()[0]["actions"]); !strings.Contains(got, "setTargetTemperature") ||
		!strings.Contains(got, radiatorAt) || !strings.Contains(got, "19.5") {
		t.Errorf("executed %s", got)
	}
	// In its own schedule, the setpoint is the one it aims for, and a write is an override.
	cloud.event(map[string]any{"name": eventStateChanged, "deviceURL": radiatorAt, "deviceStates": []map[string]any{
		{"name": "core:OperatingModeState", "type": 3, "value": "internal"},
	}})
	b.waitState(radiator, `{"on":true,"setpoint":19,"temperature":18.5}`)
	b.set(radiator, `{"setpoint":22}`)
	b.eventually("an override", func() bool {
		e := cloud.executions()
		return len(e) == 2 && strings.Contains(fmt.Sprint(e[1]["actions"]), "setDerogatedTargetTemperature")
	})
	b.set(radiator, `{"on":false}`)
	b.eventually("standby", func() bool {
		e := cloud.executions()
		return len(e) == 3 && strings.Contains(fmt.Sprint(e[2]["actions"]), "setTowelDryerOperatingMode parameters:[standby]")
	})
	// The temperature is the sensor's, at #7.
	cloud.event(map[string]any{"name": eventStateChanged, "deviceURL": "io://0812-1234-5678/9876543#7", "deviceStates": []map[string]any{
		{"name": "core:TemperatureState", "type": 2, "value": 20.25},
	}})
	b.waitState(radiator, `{"on":true,"setpoint":19,"temperature":20.25}`)

	// On at a setpoint, from standby, is one execution: the setpoint, then on.
	cloud.event(map[string]any{"name": eventStateChanged, "deviceURL": radiatorAt, "deviceStates": []map[string]any{
		{"name": "core:OperatingModeState", "type": 3, "value": "standby"},
	}})
	b.eventually("standby", func() bool { return strings.Contains(b.topic(root.State(radiator)), `"on":false`) })
	b.set(radiator, `{"on":true,"setpoint":20}`)
	b.eventually("one execution", func() bool { return len(cloud.executions()) == 4 })
	got := fmt.Sprint(cloud.executions()[3]["actions"])
	target, on := strings.Index(got, "setTargetTemperature parameters:[20]"), strings.Index(got, "setTowelDryerOperatingMode parameters:[external]")
	if target < 0 || on < target {
		t.Errorf("executed %s, want the setpoint and then on", got)
	}
}

// A refused password is the account's problem, and each cloud waits refused, an hour, before
// trying it again, since too many failed logins could lock the account.
func TestARefusedPasswordIsTheAccountsProblemForAnHour(t *testing.T) {
	cloud := newFakeCloud(t)
	w := newWaits()
	timings := cloudFast
	timings.backoff = w.backoff
	b := startCloud(t, cloud, "wrong", timings, radiator)
	for _, part := range []string{"one cloud", "the other"} {
		if d := w.next(t); d != time.Hour {
			t.Fatalf("%s waited %s after a refused password, want refused's hour", part, d)
		}
	}
	b.eventually("the refusal", func() bool {
		e := b.status().Error
		return strings.HasPrefix(e, "Thermor's Cozytouch cloud refused the login: check overkiz.Cozytouch's Password (") &&
			strings.Contains(e, "Bad credentials")
	})
	if d := b.devices(); len(d.Devices) != 1 || d.Devices[0].Found {
		t.Errorf("devices with a refused password: %+v", d)
	}
	if strings.Contains(b.status().Error+b.logs.String(), "wrong") {
		t.Errorf("the password is in the status or the log:\n%s", b.logs.String())
	}
	if n := cloud.count("/token"); n != 1 {
		t.Errorf("tried a refused password %d times, want once", n)
	}
}

func TestTheCloudDownLeavesTheRadiatorOfflineAndSaysWhy(t *testing.T) {
	cloud := newFakeCloud(t)
	b := startCloud(t, cloud, password, cloudFast)
	b.waitAvailability(radiator, "online")
	cloud.set(func(h *fakeHub) { h.down = true })
	b.waitAvailability(radiator, "offline")
	b.eventually("the problem", func() bool { return strings.Contains(b.status().Error, "could not reach Thermor's Cozytouch cloud") })
	// A write while it's down fails at once, without asking the cloud.
	b.set(radiator, `{"on":false}`)
	time.Sleep(10 * cloudFast.poll)
	if n := len(cloud.executions()); n != 0 {
		t.Errorf("%d executions while the cloud was down", n)
	}
	cloud.set(func(h *fakeHub) { h.down = false })
	b.waitAvailability(radiator, "online")
	b.eventually("the problem to clear", func() bool { return b.status().Error == "" })
}

func TestAnEndedSessionLogsInAgainWithTheRadiatorOnline(t *testing.T) {
	cloud := newFakeCloud(t)
	// Sessions last longer than retryMax here, so an ended one logs in again at once.
	timings := cloudFast
	timings.retryMax = 0
	b := startCloud(t, cloud, password, timings)
	b.waitAvailability(radiator, "online")
	b.listening()
	logins := cloud.count("/login")
	cloud.expire()
	b.eventually("a new login", func() bool { return cloud.count("/login") > logins })
	b.listening()
	if got := b.topic(root.Availability(radiator)); got != "online" {
		t.Errorf("availability across a new login: %s", got)
	}
	if s := b.status(); s.Error != "" {
		t.Errorf("status across a new login: %+v", s)
	}
}

// A cloud that ends each session as it begins is asked to log in again after a wait that doubles,
// up to retryMax, and once for each wait.
func TestASessionEndedAsItBeginsBacksOff(t *testing.T) {
	cloud := newFakeCloud(t)
	w := newWaits()
	timings := cloudFast
	timings.retry, timings.retryMax, timings.backoff = time.Second, 4*time.Second, w.backoff
	b := startCloud(t, cloud, password, timings)
	b.waitAvailability(radiator, "online")
	b.listening()
	cloud.set(func(h *fakeHub) { h.endAtFetch = true })
	for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
		if d := w.next(t); d != want {
			t.Fatalf("wait %d is %s, want %s", i, d, want)
		}
		if i == 0 {
			b.eventually("the problem", func() bool {
				return strings.Contains(b.status().Error, "keeps ending the plugin's session: trying again in 1s")
			})
		}
		logins := cloud.count("/login")
		time.Sleep(10 * timings.poll)
		if n := cloud.count("/login") - logins; n != 0 {
			t.Fatalf("logged in %d times during wait %d", n, i)
		}
		if i == 3 {
			cloud.set(func(h *fakeHub) { h.endAtFetch = false })
		}
		w.pass <- struct{}{}
	}
	b.waitAvailability(radiator, "online")
}

func TestAnAccountNeedsItsCredentialAndWhereItIs(t *testing.T) {
	brands := "it's overkiz.Atlantic, overkiz.Thermor or overkiz.Sauter"
	for _, tc := range []struct {
		account Account
		want    string
	}{
		{Cozytouch{Username: "someone@example.com", Password: password}, `has Brand "": ` + brands},
		{Cozytouch{Brand: "Atlantique", Username: "someone@example.com", Password: password}, `has Brand "Atlantique": ` + brands},
		{Cozytouch{Brand: Thermor, Password: password}, "overkiz.Cozytouch has no Username"},
		{Cozytouch{Brand: Thermor, Username: "someone@example.com"}, "overkiz.Cozytouch has no Password"},
		{Local{Token: token}, "overkiz.Local has no Address"},
		{Local{Address: "192.168.1.40:8443", PIN: hubPIN}, "overkiz.Local has no Token"},
		{Local{Address: "192.168.1.40:8443", PIN: hubPIN, Token: " \n"}, "overkiz.Local has no Token"},
		{Cozytouch{Brand: Thermor, Username: "someone@example.com", Password: "\t"}, "overkiz.Cozytouch has no Password"},
	} {
		if _, err := New(tc.account)(plugin.Environment{}, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: got %v, want %q", tc.account, err, tc.want)
		}
	}
}

func TestAnotherRefusalFromAtlanticIsntTriedAgainSoon(t *testing.T) {
	cloud := newFakeCloud(t)
	cloud.set(func(h *fakeHub) { h.clientRefused = true })
	b := startCloud(t, cloud, password, cloudFast)
	b.eventually("the refusal", func() bool { return strings.Contains(b.status().Error, "Atlantic refused the login: invalid_client") })
	tries := cloud.count("/token")
	time.Sleep(10 * cloudFast.retry)
	if n := cloud.count("/token"); n != tries {
		t.Errorf("tried %d more times", n-tries)
	}
}
