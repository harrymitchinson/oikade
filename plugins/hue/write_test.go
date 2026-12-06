package hue

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
)

const (
	hallLightID   = "d3afe652-b85c-4d64-ad5d-f8fd5469b415"
	deskLampID    = "027ae662-aaac-4595-acc6-03bb15e293cf"
	heaterID      = "c3d2e1f0-1111-4a4a-8b8b-0c0c0c0c0c03"
	lightBarID    = "e5e5e5e5-6666-4a4a-9b9b-111111111103"
	landingSpotID = "f7f7f7f7-7777-4b4b-8c8c-121212121203"
)

func (b *bench) set(id, name string, value any) error {
	b.t.Helper()
	return b.handler.Set(b.t.Context(), nil, contract.SetCommand{ID: id, Values: []contract.SetValue{{Capability: name, Value: value}}})
}

func bodies(puts []put) []string {
	out := make([]string, 0, len(puts))
	for _, p := range puts {
		out = append(out, p.light+" "+p.body)
	}
	return out
}

func TestAWriteSendsTheChangeAndItsEventLands(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	if err := b.set(hallLight, contract.On, true); err != nil {
		t.Fatal(err)
	}
	b.waitState(hallLight, `{"on":true}`)
	if err := b.set(deskLamp, contract.Brightness, 42.0); err != nil {
		t.Fatal(err)
	}
	b.waitState(deskLamp, `{"brightness":42,"on":true}`)
	want := []string{hallLightID + ` {"on":{"on":true}}`, deskLampID + ` {"dimming":{"brightness":42}}`}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

// A set of on and brightness is one light command, so the light comes on at its brightness.
func TestASetOfSeveralIsOnePut(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	if err := b.set(deskLamp, contract.On, false); err != nil {
		t.Fatal(err)
	}
	b.waitState(deskLamp, `{"brightness":100,"on":false}`)
	both := contract.SetCommand{ID: deskLamp, Values: []contract.SetValue{
		{Capability: contract.Brightness, Value: 40.0}, {Capability: contract.On, Value: true},
	}}
	if err := b.handler.Set(t.Context(), nil, both); err != nil {
		t.Fatal(err)
	}
	b.waitState(deskLamp, `{"brightness":40,"on":true}`)
	want := []string{deskLampID + ` {"on":{"on":false}}`, deskLampID + ` {"dimming":{"brightness":40},"on":{"on":true}}`}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

// A brightness written to a light that's off leaves it off: it's what the light comes on at.
func TestABrightnessAloneDoesntTurnALightOn(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	if err := b.set(deskLamp, contract.On, false); err != nil {
		t.Fatal(err)
	}
	b.waitState(deskLamp, `{"brightness":100,"on":false}`)
	if err := b.set(deskLamp, contract.Brightness, 30.0); err != nil {
		t.Fatal(err)
	}
	b.waitState(deskLamp, `{"brightness":30,"on":false}`)
	want := []string{deskLampID + ` {"on":{"on":false}}`, deskLampID + ` {"dimming":{"brightness":30}}`}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

func TestWritesArePaced(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.pace = 100 * time.Millisecond
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	errs := make(chan error, 3)
	for _, id := range []string{hallLight, deskLamp, heaterPlug} {
		go func() { errs <- b.set(id, contract.On, false) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	puts := f.written()
	if len(puts) != 3 {
		t.Fatalf("wrote %q, want 3 writes", bodies(puts))
	}
	for i := 1; i < len(puts); i++ {
		// Slack for when each write reaches the fake, after the plugin's clock paced it.
		if gap := puts[i].at.Sub(puts[i-1].at); gap < slow.pace/2 {
			t.Errorf("write %d came %s after the one before, want %s at least", i, gap, slow.pace)
		}
	}
}

func TestANewerWriteReplacesOneStillWaiting(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.pace, slow.set = 300*time.Millisecond, 20*time.Millisecond
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	// The first goes at once. The rest wait for the pace, and Set returns before they go.
	for _, v := range []float64{10, 20, 30} {
		if err := b.set(deskLamp, contract.Brightness, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.set(hallLight, contract.On, true); err != nil {
		t.Fatal(err)
	}
	b.waitState(hallLight, `{"on":true}`)
	b.waitState(deskLamp, `{"brightness":30,"on":true}`)
	want := []string{deskLampID + ` {"dimming":{"brightness":10}}`, deskLampID + ` {"dimming":{"brightness":30}}`, hallLightID + ` {"on":{"on":true}}`}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

func TestAWriteTheBridgeRefusesSaysWhy(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	f.refuseWrites("device (light) has communication issues, command (on) may not have effect")
	err := b.set(hallLight, contract.On, true)
	if err == nil || !strings.Contains(err.Error(), "the bridge answered 404 Not Found: device (light) has communication issues") {
		t.Errorf("got %v, want the bridge's refusal", err)
	}
	// Set says so, and the SDK logs it.
	if n := b.logs.count("Could not write to Hue light"); n != 0 {
		t.Errorf("logged %d refused writes, want none: %s", n, b.logs)
	}
}

func TestAWriteRefusedAfterItsSetReturnedIsLogged(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.pace, slow.set = 200*time.Millisecond, 10*time.Millisecond
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	f.refuseWrites("device (light) has communication issues, command (on) may not have effect")
	_ = b.set(hallLight, contract.On, true)
	if err := b.set(deskLamp, contract.On, false); err != nil {
		t.Fatalf("got %v, want nil while it waits its turn", err)
	}
	b.eventually("the refusal logged", func() bool { return b.logs.count("Could not write to Hue light") == 1 })
}

func TestAWriteTheBridgeDoesntAnswerEndsTheSession(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.write = 100 * time.Millisecond
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	b.waitAvailability(hallLight, "online")
	f.hangWrites()
	if err := b.set(hallLight, contract.On, true); err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("got %v, want it timed out", err)
	}
	b.waitAvailability(hallLight, "offline")
	b.waitProblem("could not reach the Hue bridge " + bridgeOne + ": the bridge didn't answer a write")
}

// Writes waiting for one light go as one command, each capability at its newest value.
func TestNewerWritesJoinTheOneWaiting(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.pace, slow.set = 300*time.Millisecond, 10*time.Millisecond
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	// The first goes at once, and the rest wait their turn.
	for _, w := range []struct {
		capability string
		value      any
	}{{contract.Brightness, 10.0}, {contract.On, true}, {contract.Brightness, 30.0}, {contract.On, false}} {
		if err := b.set(deskLamp, w.capability, w.value); err != nil {
			t.Fatal(err)
		}
	}
	b.waitState(deskLamp, `{"brightness":30,"on":false}`)
	want := []string{deskLampID + ` {"dimming":{"brightness":10}}`, deskLampID + ` {"dimming":{"brightness":30},"on":{"on":false}}`}
	b.eventually("the writes", func() bool { return strings.Join(bodies(f.written()), "\n") == strings.Join(want, "\n") })
}

func TestAWriteFailsAtOnceWithoutTheBridge(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	f.setRefuse(503)
	f.endStream()
	b.waitAvailability(hallLight, "offline")
	began := time.Now()
	if err := b.set(hallLight, contract.On, true); err == nil || !strings.Contains(err.Error(), "can't reach the Hue bridge "+bridgeOne) {
		t.Errorf("got %v, want can't reach", err)
	}
	if d := time.Since(began); d > time.Second {
		t.Errorf("took %s to fail", d)
	}
	if n := len(f.written()); n != 0 {
		t.Errorf("wrote %d times", n)
	}
}

func TestAWriteThePluginCantSendIsRefused(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	for _, c := range []struct {
		id, capability string
		value          any
		want           string
	}{
		{deskLamp, contract.Brightness, 150.0, "can't set brightness to 150 on " + deskLamp + ": it's from 0 to 100"},
		{deskLamp, contract.Brightness, -1.0, "it's from 0 to 100"},
		{hallSensor, contract.Occupied, true, hallSensor + " has no light to set"},
		{"0x00178801ffffffff", contract.On, true, "no Hue device 0x00178801ffffffff"},
		{hallLight, contract.On, 1.0, "can't set on to 1 on " + hallLight},
		{hallLight, contract.Brightness, true, "can't set brightness to true on " + hallLight},
		{hallLight, contract.Temperature, 21.0, "can't set temperature to 21 on " + hallLight},
		{landingSpot, contract.Hue, 120.0, "can't set hue to 120 on " + landingSpot + ": it has no hue"},
		{lightBar, contract.ColorTemperature, 500.0, "can't set color-temperature to 500 on " + lightBar + ": it's from 1000 to 20000"},
		{lightBar, contract.Hue, 120.0, "can't set a hue or a saturation alone on " + lightBar},
		{lightBar, contract.Saturation, 50.0, "can't set a hue or a saturation alone on " + lightBar},
	} {
		if err := b.set(c.id, c.capability, c.value); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("set %s %s %v: got %v, want %q", c.id, c.capability, c.value, err, c.want)
		}
	}
	// One value it can't send refuses the whole set.
	half := contract.SetCommand{ID: deskLamp, Values: []contract.SetValue{
		{Capability: contract.Brightness, Value: 150.0}, {Capability: contract.On, Value: true},
	}}
	if err := b.handler.Set(t.Context(), nil, half); err == nil {
		t.Error("a set with a brightness of 150 was taken")
	}
	both := contract.SetCommand{ID: lightBar, Values: []contract.SetValue{
		{Capability: contract.ColorTemperature, Value: 2700.0}, {Capability: contract.Hue, Value: 120.0}, {Capability: contract.Saturation, Value: 50.0},
	}}
	if err := b.handler.Set(t.Context(), nil, both); err == nil || !strings.Contains(err.Error(), "can't set a white and a colour at once on "+lightBar) {
		t.Errorf("a set of a white and a colour: got %v", err)
	}
	if n := len(f.written()); n != 0 {
		t.Errorf("wrote %d times", n)
	}
}

func TestAWriteWaitingWhenTheSessionEndsIsDropped(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	slow := fast
	slow.pace, slow.set = time.Hour, 5*time.Second
	b := start(t, f, options{timing: slow})
	b.waitOnline()
	if err := b.set(hallLight, contract.On, true); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan error, 1)
	go func() {
		waiting <- b.handler.Set(t.Context(), nil, contract.SetCommand{ID: deskLamp, Values: []contract.SetValue{{Capability: contract.On, Value: false}}})
	}()
	b.eventually("the write waiting", func() bool {
		b.handler.mu.Lock()
		w := b.handler.writer
		b.handler.mu.Unlock()
		if w == nil {
			return false
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.waiting) == 1
	})
	f.setRefuse(503)
	f.endStream()
	if err := <-waiting; err == nil || !strings.Contains(err.Error(), "lost the Hue bridge before the write went") {
		t.Errorf("got %v, want it lost", err)
	}
	// Set said so, so only the SDK logs it.
	if n := b.logs.count("Dropped Hue write"); n != 0 {
		t.Errorf("logged %d dropped writes, want none: %s", n, b.logs)
	}
}

// A colour and an on are one light command, so the light comes on in the colour.
func TestAColourIsSentAsItsXYWithTheOn(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	if err := b.set(lightBar, contract.On, false); err != nil {
		t.Fatal(err)
	}
	b.eventually("the light bar off", func() bool { return b.stateOf(lightBar)[contract.On] == false })
	colour := contract.SetCommand{ID: lightBar, Values: []contract.SetValue{
		{Capability: contract.Hue, Value: 120.0}, {Capability: contract.Saturation, Value: 50.0}, {Capability: contract.On, Value: true},
	}}
	if err := b.handler.Set(t.Context(), nil, colour); err != nil {
		t.Fatal(err)
	}
	xy := color.HS{Hue: 120, Saturation: 50}.XY()
	want := []string{
		lightBarID + ` {"on":{"on":false}}`,
		lightBarID + fmt.Sprintf(` {"color":{"xy":{"x":%v,"y":%v}},"on":{"on":true}}`, decimals4(xy.X), decimals4(xy.Y)),
	}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
	// Its report is the colour, near enough that it's the one written.
	b.eventually("the light bar on in the colour", func() bool {
		s := b.stateOf(lightBar)
		h, _ := s[contract.Hue].(float64)
		sat, _ := s[contract.Saturation].(float64)
		return s[contract.On] == true && s[contract.ColorTemperature] == nil &&
			capability.NearColor(capability.HS(h, sat), capability.HS(120, 50))
	})
}

func TestAWhiteIsSentAsWholeMireds(t *testing.T) {
	f := newFakeBridge(t, bridgeOne)
	b := start(t, f, options{})
	b.waitOnline()
	if err := b.set(landingSpot, contract.ColorTemperature, 2700.0); err != nil {
		t.Fatal(err)
	}
	// From a colour to a white.
	if err := b.set(lightBar, contract.ColorTemperature, 4000.0); err != nil {
		t.Fatal(err)
	}
	b.eventually("the light bar at 4000 K", func() bool { return b.stateOf(lightBar)[contract.ColorTemperature] == 4000.0 })
	// 2700 K is 370.37 mireds, and the light's report of 370 is near enough to be the white written.
	reported, _ := b.stateOf(landingSpot)[contract.ColorTemperature].(float64)
	if !capability.Near(contract.ColorTemperature, reported, 2700) {
		t.Errorf("landing spot at %v K, want near 2700", reported)
	}
	want := []string{landingSpotID + ` {"color_temperature":{"mirek":370}}`, lightBarID + ` {"color_temperature":{"mirek":250}}`}
	if got := bodies(f.written()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

// A white and a colour waiting for one light don't join: the newer is how the light ends.
func TestANewerColourTakesTheWaitingWhitesPlace(t *testing.T) {
	w := newWriter(fast, func(error) {}, slog.New(slog.DiscardHandler))
	add := func(values map[string]any) {
		t.Helper()
		if err := w.add(&write{light: lightBarID, values: values, done: make(chan error, 1)}); err != nil {
			t.Fatal(err)
		}
	}
	add(map[string]any{contract.ColorTemperature: 4000.0, contract.Brightness: 40.0})
	add(map[string]any{contract.Hue: 120.0, contract.Saturation: 50.0})
	if got := w.waiting[0].body(); got["color_temperature"] != nil || got["color"] == nil || got["dimming"] == nil {
		t.Errorf("body %v, want the colour and the brightness", got)
	}
	add(map[string]any{contract.ColorTemperature: 2700.0})
	if got := w.waiting[0].body(); got["color"] != nil || got["color_temperature"] == nil || got["dimming"] == nil {
		t.Errorf("body %v, want the white and the brightness", got)
	}
	if len(w.waiting) != 1 {
		t.Errorf("%d writes waiting, want one", len(w.waiting))
	}
}

// A device with a light and a sensor, as a light that senses motion may be, sends only the light's.
func TestAReadOnlyCapabilityIsntSent(t *testing.T) {
	err := sendable("0x1", []string{contract.Illuminance, contract.On}, contract.SetValue{Capability: contract.Illuminance, Value: 10.0})
	if want := "can't set illuminance to 10 on 0x1: it's read only"; err == nil || err.Error() != want {
		t.Errorf("got %v, want %q", err, want)
	}
}
