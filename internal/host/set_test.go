package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/clock"
	"oikade.dev/internal/color"
	"oikade.dev/internal/control"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
)

// An oikade set that never reached the device leaves the device's next change its own: the wall
// switch flipped after it is somebody at the switch, not the command.
func TestAFailedSetLeavesTheDevicesNextChangeItsOwn(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	now := clock.NewFake(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	eng := &engine.Engine{
		Log: logging.Discard(), Clock: now,
		Controls: &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()},
	}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store, eng.Setter = devices, &writes{}
	eng.Init()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { eng.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	dev := key("fan")
	entry := control.Entry{
		Capability: capability.On, Default: []byte("false"), External: control.NameOverride, OverrideHold: "1h",
	}
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{dev: {Instance: simInstance, Control: []control.Entry{entry}}})
	devices.Discovered(dev, driver.Info{Found: true, Capabilities: []string{capability.On}})
	devices.Changed(driver.Update{Device: dev, Capability: capability.On, Value: false, Time: now.Now()})
	idle(t, eng)

	s := &apiServer{srv: &server{engine: eng, devices: devices, setter: &writes{err: errors.New("no answer")}, feed: newFeed()}}
	resp := s.set(ctx, api.Request{Type: api.TypeSet, Device: "fan", Capability: capability.On, Value: true})
	if resp.Error == "" {
		t.Fatalf("the failure was lost: %+v", resp)
	}

	devices.Changed(driver.Update{Device: dev, Capability: capability.On, Value: true, Previous: false, Time: now.Now()})
	// The arbiter wrote its Default when it started, so the change may wait for that write to settle.
	idle(t, eng)
	now.Step(capability.DefaultSettle)
	idle(t, eng)
	for _, c := range eng.ControlOf(dev) {
		for _, claim := range c.Claims {
			if claim.Winner && claim.Source != "" {
				if claim.Source != engine.SourceDevice {
					t.Fatalf("the switch's change was taken for %s's", claim.Source)
				}
				return
			}
		}
	}
	t.Fatalf("no override: %+v", eng.ControlOf(dev))
}

// idle waits for the engine to have nothing left to do until its clock moves.
func idle(t *testing.T, eng *engine.Engine) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !eng.Idle() {
		if time.Now().After(deadline) {
			t.Fatal("the engine didn't settle")
		}
		time.Sleep(time.Millisecond)
	}
}

// Every write goes into the log with whose it is: a rule's, as your process says of its own, a
// controller's, and nobody's when nothing says. Your process can't write as anyone but a rule.
func TestAWriteIsLoggedWithWhoseItIs(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	eng := &engine.Engine{
		Log:      logging.Discard(),
		Controls: &engine.Stored[engine.ControlState]{Values: data.Namespace(engine.ControlStatesNamespace), Log: logging.Discard()},
	}
	devices := hub.NewStore(logging.Discard(), eng)
	eng.Store = devices
	eng.Init()
	var events []api.Event
	recorded := recordedSetter{emit: func(e api.Event) { events = append(events, e) }, setter: &writes{}}
	srv := &server{ctx: t.Context(), setter: recorded}
	for _, source := range []string{"Rule/fan on humid", "Rule/morning", control.SourceMatter, ""} {
		m := wire.Message{Type: wire.TypeSet, Device: "fan", Writes: []wire.Write{{Capability: capability.On, Value: true, Source: source}}}
		if reply := srv.answer(m); reply.Error != "" {
			t.Fatal(reply.Error)
		}
	}
	bridge := &matterWrites{engine: eng, devices: devices, setter: recorded, restore: func(ident.ID, string, any) {}}
	if err := bridge.Set(t.Context(), key("fan"), driver.Write{Capability: capability.On, Value: false}); err != nil {
		t.Fatal(err)
	}
	if err := recorded.Set(t.Context(), key("fan"), driver.Write{Capability: capability.On, Value: true, By: control.SourceCommand}); err != nil {
		t.Fatal(err)
	}
	by := make([]string, 0, len(events))
	for _, e := range events {
		if e.Type != api.EventWrite || e.Device != "fan" || e.Capability != capability.On {
			t.Fatalf("event %+v", e)
		}
		by = append(by, e.By)
	}
	if want := []string{"case/fan/on/humid", "flow/morning", "", "", "matter", "command"}; !slices.Equal(by, want) {
		t.Fatalf("the writes are by %q, want %q", by, want)
	}
}

// An oikade set past the range a heater covers writes the range's end, so the heater's report of it
// is the command's override rather than a change on the device, nothing writes again, and the set's
// outcome names the end that held it.
func TestASetPastTheDevicesRangeWritesItsEnd(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	now := clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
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

	dev := key("heater")
	covers := capability.Range{Min: 16, Max: 28}
	entry := control.Entry{
		Capability: capability.Setpoint, Default: []byte("20"), External: control.NameOverride, OverrideHold: "1h",
	}
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{dev: {Instance: simInstance, Control: []control.Entry{entry}}})
	devices.Discovered(dev, driver.Info{
		Found: true, Capabilities: []string{capability.Setpoint}, Ranges: map[string]capability.Range{capability.Setpoint: covers},
	})
	devices.Changed(driver.Update{Device: dev, Capability: capability.Setpoint, Value: 20.0, Time: now.Now()})
	idle(t, eng)

	heater := &fitting{devices: devices, covers: covers, now: now.Now}
	s := &apiServer{srv: &server{engine: eng, devices: devices, setter: heater, feed: newFeed()}}
	resp := s.set(ctx, api.Request{Type: api.TypeSet, Device: "heater", Capability: capability.Setpoint, Value: 30.0})
	if resp.Error != "" || resp.Outcome == nil {
		t.Fatalf("the set failed: %+v", resp)
	}
	if !slices.Equal(heater.wrote, []any{28.0}) {
		t.Errorf("the set wrote %v, want 28", heater.wrote)
	}
	if o := resp.Outcome; o.Value != 28.0 || o.Limit != control.RangeMax.String() {
		t.Errorf("the outcome is %v held by %q, want 28 held by RangeMax", o.Value, o.Limit)
	}
	idle(t, eng)
	var by string
	for _, c := range eng.ControlOf(dev) {
		for _, claim := range c.Claims {
			if claim.Winner {
				by = claim.Source
			}
		}
	}
	if by != engine.SourceCommand {
		t.Errorf("the heater's 28 is %q's, want the command's: %+v", by, eng.ControlOf(dev))
	}
	if arbiter.calls != 0 {
		t.Errorf("the arbiter wrote %d times after the set", arbiter.calls)
	}

	// Nothing decides the radiator, so only the set's outcome can say what held it.
	valve := key("radiator")
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{
		dev: {Instance: simInstance, Control: []control.Entry{entry}}, valve: {Instance: simInstance},
	})
	devices.Discovered(valve, driver.Info{
		Found: true, Capabilities: []string{capability.Setpoint}, Ranges: map[string]capability.Range{capability.Setpoint: covers},
	})
	devices.Changed(driver.Update{Device: valve, Capability: capability.Setpoint, Value: 20.0, Time: now.Now()})
	idle(t, eng)
	radiator := &fitting{devices: devices, covers: covers, now: now.Now}
	s.srv.setter = radiator
	resp = s.set(ctx, api.Request{Type: api.TypeSet, Device: "radiator", Capability: capability.Setpoint, Value: 10.0})
	if !slices.Equal(radiator.wrote, []any{16.0}) {
		t.Errorf("the set wrote %v, want 16", radiator.wrote)
	}
	if o := resp.Outcome; resp.Error != "" || o == nil || o.Value != 16.0 || o.Limit != control.RangeMin.String() || o.Level != "" {
		t.Errorf("the set of 10 answered %+v, want 16 held by RangeMin and nothing deciding it", resp.Outcome)
	}
}

// fitting is a device that brings what it's written within the range it covers, and reports that.
type fitting struct {
	devices *hub.Store
	covers  capability.Range
	now     func() time.Time
	wrote   []any
}

func (f *fitting) Set(_ context.Context, dev ident.ID, writes ...driver.Write) error {
	for _, w := range writes {
		f.wrote = append(f.wrote, w.Value)
		f.devices.Changed(driver.Update{
			Device: dev, Capability: w.Capability, Value: f.covers.Fit(capability.Float(w.Value)), Previous: 20.0, Time: f.now(),
		})
	}
	return nil
}

// An oikade set of a lamp's colour writes its hue and saturation as one set, the lamp's report of
// them is the command's override of its colour rather than a change on the lamp, and the outcome
// names the colour. A white warmer than the lamp goes is written as the warmest it goes, and says
// so. A part on its own is refused, naming the colour.
func TestASetOfALampsColourIsOneSetOfItsParts(t *testing.T) {
	data := openStore(t, t.TempDir())
	t.Cleanup(func() { _ = data.Close() })
	now := clock.NewFake(time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))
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
	// Its values before it's discovered, so the engine never writes its default to a lamp it can't read.
	devices.Changed(
		driver.Update{Device: dev, Capability: capability.ColorTemperature, Value: 4000.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Hue, Value: 40.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Saturation, Value: 20.0, Time: now.Now()},
	)
	devices.Discovered(dev, driver.Info{
		Found: true, Capabilities: lampParts,
		Ranges: map[string]capability.Range{capability.ColorTemperature: {Min: 2237, Max: 6536}},
	})
	idle(t, eng)
	byCommand := func() {
		t.Helper()
		idle(t, eng)
		var by string
		for _, c := range eng.ControlOf(dev) {
			for _, claim := range c.Claims {
				if claim.Winner {
					by = claim.Source
				}
			}
		}
		if by != engine.SourceCommand {
			t.Errorf("the lamp's colour is %q's, want the command's: %+v", by, eng.ControlOf(dev))
		}
		if arbiter.calls != 0 {
			t.Errorf("the arbiter wrote %d times after the set", arbiter.calls)
		}
	}

	lamp := &lighting{devices: devices, now: now.Now}
	s := &apiServer{srv: &server{engine: eng, devices: devices, setter: lamp, feed: newFeed()}}
	resp := s.set(ctx, api.Request{Type: api.TypeSet, Device: "lounge-lamp", Capability: capability.Color, Value: "HS(230, 70)"})
	if resp.Error != "" || resp.Outcome == nil {
		t.Fatalf("the set failed: %+v", resp)
	}
	if got, want := fmt.Sprint(lamp.sets), "[[{hue 230 Command} {saturation 70 Command}]]"; got != want {
		t.Errorf("the set wrote %s, want %s", got, want)
	}
	if o := resp.Outcome; o.Value != capability.HS(230, 70) || o.Limit != "" {
		t.Errorf("the outcome is %v held by %q, want HS(230, 70)", o.Value, o.Limit)
	}
	byCommand()

	resp = s.set(ctx, api.Request{Type: api.TypeSet, Device: "lounge-lamp", Capability: capability.Color, Value: "White(2000)"})
	if got, want := fmt.Sprint(lamp.sets[1:]), "[[{color-temperature 2237 Command}]]"; got != want {
		t.Errorf("the set of White(2000) wrote %s, want %s", got, want)
	}
	if o := resp.Outcome; resp.Error != "" || o == nil || o.Value != capability.White(2237) || o.Limit != control.RangeMin.String() {
		t.Errorf("the set of White(2000) answered %+v, %q, want White(2237) held by RangeMin", resp.Outcome, resp.Error)
	}
	byCommand()

	resp = s.set(ctx, api.Request{Type: api.TypeSet, Device: "lounge-lamp", Capability: capability.Color, Value: "HS(230, 70)"})
	byCommand()
	for _, tc := range []struct {
		capability string
		value      float64
		want       string
	}{
		{capability.Hue, 200, "oikade set device/lounge-lamp/color 'HS(200, 70)'"},
		{capability.Saturation, 40, "oikade set device/lounge-lamp/color 'HS(230, 40)'"},
		{capability.ColorTemperature, 2700, "oikade set device/lounge-lamp/color 'White(2700)'"},
	} {
		resp = s.set(ctx, api.Request{Type: api.TypeSet, Device: "lounge-lamp", Capability: tc.capability, Value: tc.value})
		if !strings.Contains(resp.Error, "is part of its color") || !strings.HasSuffix(resp.Error, tc.want) {
			t.Errorf("a set of %s answered %q, want a refusal ending %s", tc.capability, resp.Error, tc.want)
		}
	}
	if len(lamp.sets) != 3 {
		t.Errorf("the refused sets wrote %v", lamp.sets[3:])
	}
}

// An oikade set of a colour past a lamp's gamut writes the nearest colour it shows, so the lamp's
// report of it is the command's override, nothing writes again, and the outcome says so.
func TestASetOfAColourPastALampsGamutWritesTheNearestItShows(t *testing.T) {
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

	dev := key("den-lamp")
	entry := control.Entry{
		Capability: capability.Color, Default: []byte(`"White(4000)"`), External: control.NameOverride, OverrideHold: "1h",
	}
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{dev: {Instance: simInstance, Control: []control.Entry{entry}}})
	devices.Changed(
		driver.Update{Device: dev, Capability: capability.ColorTemperature, Value: 4000.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Hue, Value: 40.0, Time: now.Now()},
		driver.Update{Device: dev, Capability: capability.Saturation, Value: 20.0, Time: now.Now()},
	)
	gamut := color.Gamut{Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475}}
	devices.Discovered(dev, driver.Info{Found: true, Capabilities: lampParts, Gamut: gamut})
	idle(t, eng)

	lamp := &lighting{devices: devices, now: now.Now}
	s := &apiServer{srv: &server{engine: eng, devices: devices, setter: lamp, feed: newFeed()}}
	resp := s.set(ctx, api.Request{Type: api.TypeSet, Device: "den-lamp", Capability: capability.Color, Value: "HS(120, 100)"})
	want, _ := capability.InGamut(gamut, capability.HS(120, 100))
	if got := fmt.Sprint(lamp.sets); got != fmt.Sprintf("[[{hue %v Command} {saturation %v Command}]]", want.Hue, want.Saturation) {
		t.Errorf("the set wrote %s, want %v", got, want)
	}
	if o := resp.Outcome; resp.Error != "" || o == nil || o.Value != want || o.Limit != control.Gamut.String() {
		t.Errorf("the set of HS(120, 100) answered %+v, %q, want %v held by Gamut", resp.Outcome, resp.Error, want)
	}
	idle(t, eng)
	var by string
	for _, c := range eng.ControlOf(dev) {
		for _, claim := range c.Claims {
			if claim.Winner {
				by = claim.Source
			}
		}
	}
	if by != engine.SourceCommand {
		t.Errorf("the lamp's colour is %q's, want the command's: %+v", by, eng.ControlOf(dev))
	}
	if arbiter.calls != 0 {
		t.Errorf("the arbiter wrote %d times after the set", arbiter.calls)
	}
}

// A colour a light can't show, or a part of one on a device with no colour, says what it has.
func TestASetOfAColourTheDeviceCantShowSaysWhatItHas(t *testing.T) {
	devices := hub.NewStore(logging.Discard())
	white, plug := key("hall-lamp"), key("kettle")
	devices.SetDevices(simInstance, map[ident.ID]hub.Meta{white: {Instance: simInstance}, plug: {Instance: simInstance}})
	devices.Discovered(white, driver.Info{Found: true, Capabilities: []string{capability.ColorTemperature}})
	devices.Discovered(plug, driver.Info{Found: true, Capabilities: []string{capability.On}})
	lamp := &lighting{devices: devices, now: time.Now}
	s := &apiServer{srv: &server{engine: &engine.Engine{}, devices: devices, setter: lamp, feed: newFeed()}}
	for _, tc := range []struct {
		device, capability string
		value              any
		want               string
	}{
		{"hall-lamp", capability.Color, "HS(230, 70)", "device/hall-lamp has no hue, so it shows no HS(230, 70): it takes a white, such as 'White(2700)'"},
		{"kettle", capability.Color, "White(2700)", "device/kettle has no color: oikade status kettle lists what it has"},
		{"kettle", capability.Hue, 200.0, "device/kettle has no hue: oikade status kettle lists what it has"},
	} {
		resp := s.set(t.Context(), api.Request{Type: api.TypeSet, Device: tc.device, Capability: tc.capability, Value: tc.value})
		if resp.Error != tc.want {
			t.Errorf("a set of %s/%s answered %q, want %q", tc.device, tc.capability, resp.Error, tc.want)
		}
	}
	if len(lamp.sets) != 0 {
		t.Errorf("the refused sets wrote %v", lamp.sets)
	}
}

var lampParts = []string{capability.ColorTemperature, capability.Hue, capability.Saturation}

// lighting is a lamp that takes a set as one change and reports it as one, with no colour
// temperature while it shows a colour, as a real one does.
type lighting struct {
	devices *hub.Store
	now     func() time.Time
	sets    [][]driver.Write
}

func (l *lighting) Set(_ context.Context, dev ident.ID, writes ...driver.Write) error {
	l.sets = append(l.sets, writes)
	values := map[string]any{}
	for _, w := range writes {
		values[w.Capability] = w.Value
	}
	report, err := capability.LightReport(lampParts, values)
	if err != nil {
		return err
	}
	changes := make([]driver.Update, 0, len(report))
	for c, v := range report {
		changes = append(changes, driver.Update{Device: dev, Capability: c, Value: v, Time: l.now()})
	}
	l.devices.Changed(changes...)
	return nil
}
