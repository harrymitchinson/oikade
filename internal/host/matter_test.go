package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/clock"
	"oikade.dev/internal/control"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/matter/node"
	"oikade.dev/internal/matterbridge"
	"oikade.dev/internal/registry"
	"oikade.dev/internal/store"
)

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	data, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIdentityIsMadeOnceAndKept(t *testing.T) {
	dir := t.TempDir()
	data := openStore(t, dir)
	first, err := loadIdentity(data.Namespace(matterNamespace))
	if err != nil {
		t.Fatal(err)
	}
	if !(node.Setup{Passcode: first.Passcode, Discriminator: first.Discriminator}).Valid() ||
		len(first.UniqueID) != 32 || len(first.DAC) == 0 || len(first.Key) == 0 {
		t.Errorf("identity %+v", first)
	}
	_ = data.Close()

	data = openStore(t, dir)
	t.Cleanup(func() { _ = data.Close() })
	second, err := loadIdentity(data.Namespace(matterNamespace))
	if err != nil {
		t.Fatal(err)
	}
	if first.Passcode != second.Passcode || first.Discriminator != second.Discriminator ||
		first.UniqueID != second.UniqueID || !bytes.Equal(first.DAC, second.DAC) || !bytes.Equal(first.Key, second.Key) {
		t.Errorf("the identity changed: %+v, then %+v", first, second)
	}
}

func TestAnUnreadableIdentityIsNotReplaced(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	values := data.Namespace(matterNamespace)
	if err := values.Put(identityKey, []byte("not json")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadIdentity(values); err == nil {
		t.Error("an unreadable identity was accepted")
	}
	if raw, _, _ := values.Get(identityKey); string(raw) != "not json" {
		t.Errorf("it was replaced with %s", raw)
	}
}

func TestFabricsAreKeptInTheStore(t *testing.T) {
	dir := t.TempDir()
	data := openStore(t, dir)
	fabrics := fabricStore{data.Namespace(matterNamespace)}
	if got, err := fabrics.Load(); got != nil || err != nil {
		t.Errorf("before anything was saved: %q, %v", got, err)
	}
	if err := fabrics.Save([]byte("table")); err != nil {
		t.Fatal(err)
	}
	_ = data.Close()

	data = openStore(t, dir)
	t.Cleanup(func() { _ = data.Close() })
	if got, err := (fabricStore{data.Namespace(matterNamespace)}).Load(); string(got) != "table" || err != nil {
		t.Errorf("after reopening: %q, %v", got, err)
	}
}

type writes struct {
	calls int
	err   error
}

func (w *writes) Set(context.Context, ident.ID, ...driver.Write) error {
	w.calls++
	return w.err
}

// TestASavedSafetyClaimRefusesAControllerBeforeItsDeviceReports is a claim that's only on disk: the
// device has no arbiter yet, and a valve must not open for it.
func TestASavedSafetyClaimRefusesAControllerBeforeItsDeviceReports(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	controls := &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()}
	eng := &engine.Engine{Log: logging.Discard(), Controls: controls}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	dev := key("valve")
	saved := engine.ControlState{capability.On: control.State{
		Claims: []control.Claim{{Source: "Rule/leak-shutoff", Level: control.Safety, Value: 0}},
	}}
	if err := controls.Put(t.Context(), dev, saved); err != nil {
		t.Fatal(err)
	}

	setter := &writes{}
	var restored []any
	var events []api.Event
	w := &matterWrites{
		engine: eng, devices: devices, setter: setter,
		restore: func(_ ident.ID, _ string, otherwise any) { restored = append(restored, otherwise) },
		emit:    func(e api.Event) { events = append(events, e) },
	}
	err := w.Set(t.Context(), dev, driver.Write{Capability: capability.On, Value: true})
	if refused, ok := errors.AsType[*driver.Refused](err); !ok || refused.Holder != "flow/leak-shutoff" || refused.Level != control.NameSafety {
		t.Errorf("the write wasn't refused at Safety: %v", err)
	}
	// It's in the event log, once, saying who refused it.
	if len(events) != 1 || events[0].Type != api.EventRefused || events[0].Device != "valve" ||
		events[0].Capability != capability.On || events[0].Value != true ||
		events[0].Message != "flow/leak-shutoff holds it at Safety" {
		t.Errorf("events %+v", events)
	}
	// The device hasn't reported, so the claim is all a controller can be told.
	if setter.calls != 0 || len(restored) != 1 || restored[0] != false {
		t.Errorf("writes %d, restored %v", setter.calls, restored)
	}
	// What the claim wants anyway is no trouble.
	if err := w.Set(t.Context(), dev, driver.Write{Capability: capability.On, Value: false}); err != nil {
		t.Error(err)
	}
	if setter.calls != 1 || len(events) != 1 {
		t.Errorf("writes %d, events %d", setter.calls, len(events))
	}
	// Nor is a capability it doesn't hold.
	if err := w.Set(t.Context(), dev, driver.Write{Capability: capability.Brightness, Value: 50.0}); err != nil {
		t.Error(err)
	}
}

func TestAFailedWriteTakesTheControllerBack(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	eng := &engine.Engine{
		Log:      logging.Discard(),
		Controls: &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()},
	}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	restored := 0
	w := &matterWrites{
		engine: eng, devices: devices, setter: &writes{err: errors.New("no answer")},
		restore: func(ident.ID, string, any) { restored++ },
	}
	if err := w.Set(t.Context(), key("fan"), driver.Write{Capability: capability.On, Value: true}); err == nil {
		t.Error("the failure was lost")
	}
	if restored != 1 {
		t.Errorf("restored %d", restored)
	}
}

// TestAClaimOnWhatsNoLongerArbitratedRefusesNothing is a stale record: a device that says it
// doesn't arbitrate a capability has nothing to enforce a claim with, and would refuse writes for
// good.
func TestAClaimOnWhatsNoLongerArbitratedRefusesNothing(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	controls := &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()}
	eng := &engine.Engine{Log: logging.Discard(), Controls: controls}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	dev := key("valve")
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{dev: {Instance: simInstance}})
	saved := engine.ControlState{capability.On: control.State{
		Claims: []control.Claim{{Source: "Rule/gone", Level: control.Safety}},
	}}
	if err := controls.Put(t.Context(), dev, saved); err != nil {
		t.Fatal(err)
	}
	if holder, _ := heldAtSafety(eng, devices, dev, capability.On, true); holder != "" {
		t.Errorf("held by %s", holder)
	}
}

// A controller's colour reaches a lamp as one set of its hue and saturation, and the lamp's report of
// them is one override of its colour, by Matter, rather than a change on the lamp.
func TestAControllersColourIsOneSetOfItsParts(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	now := clock.NewFake(time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC))
	eng := &engine.Engine{
		Log: logging.Discard(), Clock: now,
		Controls: &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()},
	}
	devices := hub.NewStore(logging.Discard(), eng)
	arbiter := &writes{}
	eng.Store, eng.Setter = devices, arbiter
	eng.Init()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { eng.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	dev := key("lounge-lamp")
	entry := control.Entry{
		Capability: capability.Color, Default: []byte(`"White(4000)"`), External: control.NameOverride, OverrideHold: "1h",
	}
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{dev: {Instance: simInstance, Control: []control.Entry{entry}}})
	devices.Changed(
		driver.Update{Device: dev, Capability: capability.ColorTemperature, Value: 4000.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Hue, Value: 40.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Saturation, Value: 20.0, Time: now.Now()},
	)
	devices.Discovered(dev, driver.Info{Found: true, Capabilities: lampParts})
	idle(t, eng)

	lamp := &lighting{devices: devices, now: now.Now}
	w := &matterWrites{
		engine: eng, devices: devices, setter: lamp,
		restore: func(_ ident.ID, name string, _ any) { t.Errorf("%s was taken back", name) },
	}
	if err := w.Set(ctx, dev, driver.Write{Capability: capability.Color, Value: capability.HS(230, 70)}); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(lamp.sets), "[[{hue 230 Matter} {saturation 70 Matter}]]"; got != want {
		t.Errorf("the controller's colour wrote %s, want %s", got, want)
	}
	idle(t, eng)
	var winners []string
	for _, c := range eng.ControlOf(dev) {
		for _, claim := range c.Claims {
			if claim.Winner {
				winners = append(winners, c.Capability+" "+claim.Source)
			}
		}
	}
	if want := []string{capability.Color + " " + engine.SourceMatter}; !slices.Equal(winners, want) {
		t.Errorf("winners %v, want the controller's override of the colour alone", winners)
	}
	if arbiter.calls != 0 {
		t.Errorf("the arbiter wrote %d times after the controller", arbiter.calls)
	}
}

func TestAStoppingHostWritesNothing(t *testing.T) {
	setter := &writes{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := &matterWrites{setter: setter}
	if err := w.Set(ctx, key("fan"), driver.Write{Capability: capability.On, Value: true}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if setter.calls != 0 {
		t.Error("it wrote")
	}
}

// TestOnlyHardwareThatMapsIsOnTheBridge says what's left off, and that a device whose driver is
// away stays on, unreachable.
func TestOnlyHardwareThatMapsIsOnTheBridge(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	reg, err := registry.Open(data.Namespace(registry.Namespace))
	if err != nil {
		t.Fatal(err)
	}
	eng := &engine.Engine{
		Log:      logging.Discard(),
		Controls: &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()},
	}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	known := newInventory(reg, data.Namespace(homeSettingsNamespace), data.Namespace(declaredNamespace), devices, eng, logging.Discard())
	known.attach(simInstance)
	for _, d := range []driver.AppDevice{
		{ID: "lamp", Name: "Lampe de lecture", Capabilities: []string{capability.On}},
		{ID: "gone", Name: "gone", Capabilities: []string{capability.On}},
		{ID: "meter", Name: "meter", Capabilities: []string{capability.Battery}},
	} {
		if _, err := known.paired(simInstance, d, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := reg.Report(registry.Report{
		ID: "away", Driver: "other/plugin", Capabilities: []string{capability.On},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove("simulator/gone"); err != nil {
		t.Fatal(err)
	}
	devices.Discovered(key("simulator/lamp"), driver.Info{Found: true})

	m := &matterBridge{log: logging.Discard(), devices: devices, known: known, id: identity{UniqueID: "BRIDGE"}}
	want := m.want()
	if len(want) != 2 {
		t.Fatalf("on the bridge: %+v", want)
	}
	lamp, _ := reg.ByKey("simulator/lamp")
	away, _ := reg.ByKey("plugin/away")
	if d := want[lamp.Endpoint]; d.Key != key("simulator/lamp") || d.Absent || d.Unique == "" {
		t.Errorf("lamp: %+v", d)
	}
	if d := want[away.Endpoint]; d.Key != key("plugin/away") || !d.Absent {
		t.Errorf("away: %+v", d)
	}
	if want[lamp.Endpoint].Unique == want[away.Endpoint].Unique {
		t.Error("two devices share a unique ID")
	}
	// The bridge's own ID is part of it, or two bridges would give the same endpoint the same ID.
	if got, wantID := want[lamp.Endpoint].Unique, matterbridge.UniqueID("BRIDGE/"+strconv.Itoa(int(lamp.Endpoint))); got != wantID {
		t.Errorf("lamp's unique ID = %q, want %q", got, wantID)
	}
	// Matter shows its app's name, or the label your code gives it.
	if d := want[lamp.Endpoint]; d.Name != "Lampe de lecture" || d.Label != "" {
		t.Errorf("the lamp is %q, labelled %q, on the bridge", d.Name, d.Label)
	}
	if d := want[away.Endpoint]; d.Name != "away" {
		t.Errorf("a device its app gives no name is %q on the bridge, want its ID", d.Name)
	}
	if _, err := reg.Declare([]registry.Declaration{{Hardware: "simulator/lamp", Label: "Reading lamp"}}); err != nil {
		t.Fatal(err)
	}
	if d := m.want()[lamp.Endpoint]; d.Label != "Reading lamp" || d.Name != "Lampe de lecture" {
		t.Errorf("a labelled lamp is %q, labelled %q, on the bridge", d.Name, d.Label)
	}
}

func TestAHiddenPluginsDevicesAreOffTheBridge(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	reg, err := registry.Open(data.Namespace(registry.Namespace))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []registry.Report{
		{ID: "s1", Driver: "plugin/tahoma", Name: "bedroom-shutter", Capabilities: []string{capability.On}},
		{ID: "s2", Driver: "plugin/tahoma", Name: "garage-door", Capabilities: []string{capability.On}},
		{ID: "p1", Driver: "plugin/lan", Name: "desk-plug", Capabilities: []string{capability.On}},
	} {
		if _, _, err := reg.Report(r); err != nil {
			t.Fatal(err)
		}
	}
	options, err := loadOptions(data.Namespace(optionsNamespace))
	if err != nil {
		t.Fatal(err)
	}
	devices := hub.NewStore(logging.Discard())
	known := newInventory(reg, data.Namespace(homeSettingsNamespace), data.Namespace(declaredNamespace), devices, &engine.Engine{}, logging.Discard())
	m := &matterBridge{log: logging.Discard(), devices: devices, known: known, options: options, id: identity{UniqueID: "B"}}
	names := func() []string {
		want := m.want()
		out := make([]string, 0, len(want))
		for _, d := range want {
			out = append(out, d.Name)
		}
		slices.Sort(out)
		return out
	}
	if got := names(); len(got) != 3 {
		t.Fatalf("before any home hides them: %v", got)
	}
	if err := options.takeHidden([]wire.HiddenPlugin{{Plugin: "tahoma", Shown: []string{"tahoma/s2"}}}); err != nil {
		t.Fatal(err)
	}
	if got, want := names(), []string{"desk-plug", "garage-door"}; !slices.Equal(got, want) {
		t.Errorf("on the bridge: %v, want %v", got, want)
	}
	// It keeps its endpoint, so shown again it's the same device.
	before, _ := reg.ByKey("tahoma/s1")
	if err := options.takeHidden(nil); err != nil {
		t.Fatal(err)
	}
	after, _ := reg.ByKey("tahoma/s1")
	if d := m.want()[before.Endpoint]; d.Name != "bedroom-shutter" || after.Endpoint != before.Endpoint {
		t.Errorf("shown again on endpoint %d: %+v", before.Endpoint, d)
	}
}

// api.Bridgeable is what oikade list devices and a deploy say is on the bridge, so it must be what
// the bridge maps.
func TestBridgeableIsWhatTheBridgeMaps(t *testing.T) {
	for _, c := range capability.Names() {
		d := registry.Device{ID: "x", Capabilities: []string{c}}
		if got, want := api.Bridgeable(d), matterbridge.Supported(d.Capabilities); got != want {
			t.Errorf("%s: bridgeable is %v, and the bridge maps it: %v", c, got, want)
		}
	}
	if api.Bridgeable(registry.Device{Capabilities: []string{capability.On}}) {
		t.Error("a reserved device is bridgeable")
	}
}

func TestABridgeTriesAgainUntilItsPortIsFree(t *testing.T) {
	taken, err := net.ListenPacket("udp", "[::]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	dir := tempDir(t)
	h := &Host{DataDir: dir, Log: logging.Discard(), Matter: &Matter{
		Port: uint16(taken.LocalAddr().(*net.UDPAddr).Port), Retry: 20 * time.Millisecond,
	}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	matter := func() *api.Matter {
		resp, err := api.Call(ctx, api.Local{DataDir: dir}, api.Request{Type: api.TypeMatter})
		if err != nil {
			return &api.Matter{}
		}
		return resp.Matter
	}
	wait := func(what string, cond func(*api.Matter) bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !cond(matter()) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, matter())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wait("it to say why it's down", func(m *api.Matter) bool { return strings.Contains(m.Problem, "in use") })
	if err := taken.Close(); err != nil {
		t.Fatal(err)
	}
	wait("it to take the port", func(m *api.Matter) bool { return m.Serving && m.Problem == "" })
}

func TestClaimsThatCantBeReadRefuseEveryWrite(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	values := data.Namespace(engine.ControlStatesNamespace)
	eng := &engine.Engine{Log: logging.Discard(), Controls: &engine.Stored[engine.ControlState]{Values: values, Log: logging.Discard()}}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	inner := &writes{}
	setter := claimedSetter{engine: eng, setter: inner}
	if err := setter.Set(t.Context(), key("fan"), driver.Write{Capability: capability.On, Value: true}); err != nil || inner.calls != 1 {
		t.Fatalf("a device with no record: %v, %d writes", err, inner.calls)
	}
	if err := values.Put(key("fan").String(), []byte("not json")); err != nil {
		t.Fatal(err)
	}
	if err := setter.Set(t.Context(), key("fan"), driver.Write{Capability: capability.On, Value: true}); err == nil || inner.calls != 1 {
		t.Errorf("an unreadable record: %v, %d writes", err, inner.calls)
	}
	if holder, _ := heldAtSafety(eng, devices, key("fan"), capability.On, true); holder != engine.UnreadableClaims {
		t.Errorf("held by %q", holder)
	}
	if err := eng.ForgetDevice(t.Context(), key("fan")); err != nil {
		t.Fatal(err)
	}
	if holder, _ := heldAtSafety(eng, devices, key("fan"), capability.On, true); holder != "" {
		t.Errorf("cleared, and still held by %q", holder)
	}
}
