package zigbee2mqtt

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/testkit"
)

// Zigbee2MQTT takes a brightness sent without a state as an on, so one written to a light that's off
// waits for it to come on (OIK-404).

const (
	lightState = "z2m/" + fixtureIEEE
	lightSet   = lightState + "/set"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
	// later is what's waiting for the clock to pass a time.
	later []timer
}

type timer struct {
	at time.Time
	f  func()
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) afterFunc(d time.Duration, f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.later = append(c.later, timer{c.now.Add(d), f})
}

// advance moves the clock on, and runs what was waiting for it.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []timer
	c.later = slices.DeleteFunc(c.later, func(t timer) bool {
		if !t.at.After(c.now) {
			due = append(due, t)
			return true
		}
		return false
	})
	c.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

func (c *clock) waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.later)
}

// light is the IKEA LED1545G12 fixture's light, as lamp.
func light(t *testing.T) (*Instance, *mqtt.Memory, *recorder, *clock) {
	t.Helper()
	f, err := readFixture(filepath.Join(fixtureDir, "ikea-led1545g12.json"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := json.Marshal([]json.RawMessage{f.Device})
	if err != nil {
		t.Fatal(err)
	}
	bus := mqtt.NewMemory()
	_ = bus.Publish(t.Context(), "z2m/bridge/devices", list, true)
	rec := newRecorder()
	clk := &clock{now: time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)}
	i := &Instance{
		Key: dev("z2m"), BaseTopic: "z2m", Bus: bus, Sink: rec, Now: clk.Now, Log: logging.Discard(),
		afterFunc: clk.afterFunc,
		// No /get goes out.
		getInterval: time.Hour,
	}
	i.SetDevices(map[string]ident.ID{fixtureIEEE: lamp})
	if err := i.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Stop)
	return i, bus, rec, clk
}

func (r *recorder) since(n int) []driver.Update {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.changes[n:])
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.changes)
}

func set(t *testing.T, i *Instance, values ...contract.SetValue) {
	t.Helper()
	if err := i.Set(t.Context(), lamp, values...); err != nil {
		t.Fatal(err)
	}
}

var (
	setOn  = contract.SetValue{Capability: capability.On, Value: true}
	setOff = contract.SetValue{Capability: capability.On, Value: false}
)

func setBrightness(v float64) contract.SetValue {
	return contract.SetValue{Capability: capability.Brightness, Value: v}
}

func report(t *testing.T, bus *mqtt.Memory, payload string) {
	t.Helper()
	_ = bus.Publish(t.Context(), lightState, []byte(payload), false)
}

func TestABrightnessWrittenToALightThatsOffIsKept(t *testing.T) {
	i, bus, rec, _ := light(t)
	report(t, bus, `{"state":"OFF","brightness":254}`)

	before := rec.count()
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a brightness written to a light that's off sent %v, which turns it on", sent)
	}
	// As the light will report it, from the 102 it's sent.
	got := rec.since(before)
	if len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 40.2 || got[0].Previous != 100.0 {
		t.Errorf("changes = %+v, want the light's brightness 40.2, from 100", got)
	}

	// What the light says meanwhile is the brightness it had, so it isn't a change.
	before = rec.count()
	report(t, bus, `{"state":"OFF","brightness":254,"linkquality":90}`)
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.LinkQuality {
		t.Errorf("a report while it's off changed %+v, want only its link quality", got)
	}
}

func TestAnOffAndABrightnessSendOnlyTheOff(t *testing.T) {
	i, bus, rec, _ := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)

	before := rec.count()
	set(t, i, setOff, setBrightness(40))
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`}) {
		t.Errorf("a set of off and a brightness sent %v, want only the off", sent)
	}
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 40.2 {
		t.Errorf("changes = %+v, want the brightness kept and reported", got)
	}
}

func TestTheNextOnSendsTheKeptBrightness(t *testing.T) {
	i, bus, _, _ := light(t)
	report(t, bus, `{"state":"OFF","brightness":254}`)

	set(t, i, setBrightness(40))
	set(t, i, setOn)
	set(t, i, setOn)
	want := []string{`{"brightness":102,"state":"ON"}`, `{"state":"ON"}`}
	if sent := bus.Sent(lightSet); !slices.Equal(sent, want) {
		t.Errorf("sent %v, want the kept brightness with the next on, once: %v", sent, want)
	}

	// An on with a brightness of its own sends that one.
	report(t, bus, `{"state":"OFF","brightness":102}`)
	set(t, i, setBrightness(40))
	set(t, i, setOn, setBrightness(60))
	if sent := bus.Sent(lightSet)[2:]; !slices.Equal(sent, []string{`{"brightness":152,"state":"ON"}`}) {
		t.Errorf("an on at 60%% sent %v", sent)
	}
}

func TestALightTurnedOnElsewhereGetsItsKeptBrightness(t *testing.T) {
	i, bus, rec, _ := light(t)
	report(t, bus, `{"state":"OFF","brightness":254}`)
	set(t, i, setBrightness(40))

	// A wall switch turns it on, at the brightness it had.
	before := rec.count()
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool {
		return slices.Equal(bus.Sent(lightSet), []string{`{"brightness":102}`})
	})
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.On || got[0].Value != true {
		t.Errorf("changes = %+v, want it on, and still at the kept brightness", got)
	}

	// Until the light reports it, it may still report the brightness it had.
	before = rec.count()
	report(t, bus, `{"state":"ON","brightness":254}`)
	if got := rec.since(before); len(got) != 0 {
		t.Errorf("a report from before the light took the kept brightness changed %+v", got)
	}
	// Its report of the kept brightness isn't a change, and once it's taken it, what it reports is
	// its own.
	report(t, bus, `{"state":"ON","brightness":102}`)
	if got := rec.since(before); len(got) != 0 {
		t.Errorf("the light's report of the kept brightness changed %+v", got)
	}
	report(t, bus, `{"state":"ON","brightness":254}`)
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 100.0 {
		t.Errorf("changes = %+v, want the light's own brightness", got)
	}
}

// A light that never takes the kept brightness says so once it's had time to.
func TestAKeptBrightnessTheLightDoesntTakeLapses(t *testing.T) {
	i, bus, rec, clk := light(t)
	report(t, bus, `{"state":"OFF","brightness":254}`)
	set(t, i, setBrightness(40))
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool { return len(bus.Sent(lightSet)) == 1 })

	clk.advance(settle)
	before := rec.count()
	report(t, bus, `{"state":"ON","brightness":254}`)
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 100.0 {
		t.Errorf("changes = %+v, want the brightness the light has", got)
	}
}

// A report from before an off reached the light isn't the light coming on: sending the kept
// brightness then would turn it back on.
func TestAnOffTheLightHasntReportedKeepsTheBrightness(t *testing.T) {
	i, bus, rec, _ := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	set(t, i, setOff, setBrightness(40))

	before := rec.count()
	report(t, bus, `{"state":"ON","brightness":254}`)
	if got := rec.since(before); len(got) != 0 {
		t.Errorf("a report from before the off changed %+v", got)
	}
	// It's off as far as Oikade wrote, if not yet as it reports.
	set(t, i, setBrightness(50))

	report(t, bus, `{"state":"OFF","brightness":254}`)
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool {
		return len(bus.Sent(lightSet)) == 2
	})
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`, `{"brightness":127}`}) {
		t.Errorf("sent %v, want the off, then the latest brightness once the light came on", sent)
	}
}

// An off the light never reports, as when Zigbee2MQTT can't reach it, doesn't keep its brightness
// for ever.
func TestAnOffTheLightNeverReportsLapses(t *testing.T) {
	i, bus, _, clk := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	set(t, i, setOff)
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`}) {
		t.Errorf("a brightness just after an off sent %v", sent)
	}

	clk.advance(settle)
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool { return len(bus.Sent(lightSet)) == 2 })
	set(t, i, setBrightness(60))
	want := []string{`{"state":"OFF"}`, `{"brightness":102}`, `{"brightness":152}`}
	if sent := bus.Sent(lightSet); !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
}

// A light heard on while an off is pending, and then quiet, still gets its brightness once the off
// has had time to be reported.
func TestAnOnHeardWhileAnOffIsPendingIsTakenWhenItLapses(t *testing.T) {
	i, bus, _, clk := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	set(t, i, setOff, setBrightness(40))

	clk.advance(3 * time.Second)
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "a wait for the off", func() bool { return clk.waiting() == 1 })
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`}) {
		t.Errorf("an on heard while an off is pending sent %v", sent)
	}
	clk.advance(settle)
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`, `{"brightness":102}`}) {
		t.Errorf("sent %v, want the brightness once the off lapsed", sent)
	}
}

// Zigbee2MQTT's report of an off may come before the publish returns.
func TestAnOffReportedAtOnceIsTaken(t *testing.T) {
	i, bus, _, _ := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	_, _ = bus.Subscribe(t.Context(), lightSet, func(m mqtt.Message) {
		if string(m.Payload) == `{"state":"OFF"}` {
			report(t, bus, `{"state":"OFF","brightness":254}`)
		}
	})
	set(t, i, setOff, setBrightness(40))

	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool { return len(bus.Sent(lightSet)) == 2 })
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`, `{"brightness":102}`}) {
		t.Errorf("sent %v, want the off, then the brightness once the light came on", sent)
	}
}

// A light not heard from yet may be off.
func TestABrightnessForALightNotHeardFromWaitsForItsOn(t *testing.T) {
	i, bus, _, _ := light(t)
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a brightness for a light that may be off sent %v", sent)
	}
	report(t, bus, `{"state":"ON","brightness":254}`)
	testkit.Eventually(t, "the kept brightness sent", func() bool {
		return slices.Equal(bus.Sent(lightSet), []string{`{"brightness":102}`})
	})
}

func TestABrightnessForALightThatsOnIsSent(t *testing.T) {
	i, bus, _, _ := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"brightness":102}`}) {
		t.Errorf("sent %v", sent)
	}
}

// A light that's off takes no white or colour, so they wait for its on too.

const oldWhite = `{"state":"OFF","color_mode":"color_temp","color_temp":370,"color":{"x":0.4599,"y":0.4106}}`

// offColourLight is colourLight, off in a white.
func offColourLight(t *testing.T, colors ...string) (*Instance, *mqtt.Memory, *recorder, *clock) {
	t.Helper()
	i, bus, rec, clk := colourLightOnClock(t, colors...)
	report(t, bus, oldWhite)
	return i, bus, rec, clk
}

// setWhite is White(2700), which goes to a light as 370 mireds.
var setWhite = contract.SetValue{Capability: capability.ColorTemperature, Value: 2700.0}

// sentColor is the color a /set sends a light for HS(230, 70), as JSON.
func sentColor(t *testing.T, kind string) string {
	t.Helper()
	return mustJSON(t, binding{color: kind}.encodeColor(230, 70))
}

func TestAColourWrittenToALightThatsOffIsKept(t *testing.T) {
	for _, c := range []struct{ feature, kind string }{{"color_xy", colorXY}, {"color_hs", colorHS}} {
		i, bus, rec, _ := offColourLight(t, c.feature)
		n := rec.count()
		set(t, i, setColor(230, 70)...)
		if sent := bus.Sent(lightSet); len(sent) != 0 {
			t.Errorf("%s: a colour written to a light that's off sent %v", c.feature, sent)
		}
		// As the light will report it, and with no white.
		b := binding{color: c.kind}
		want, err := b.colorOf(b.encodeColor(230, 70))
		if err != nil {
			t.Fatal(err)
		}
		got := rec.changed(n)
		if white, ok := got[capability.ColorTemperature]; !ok || white != nil || got[capability.Hue] != want.Hue || got[capability.Saturation] != want.Saturation {
			t.Errorf("%s: changes = %v, want hue %v and saturation %v, and a null color-temperature", c.feature, got, want.Hue, want.Saturation)
		}

		// What the light says meanwhile is the white it had, so it isn't a change.
		n = rec.count()
		report(t, bus, oldWhite)
		if got := rec.since(n); len(got) != 0 {
			t.Errorf("%s: a report while it's off changed %+v", c.feature, got)
		}

		set(t, i, setBrightness(40))
		set(t, i, setOn)
		on := `{"brightness":102,"color":` + sentColor(t, c.kind) + `,"state":"ON"}`
		if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{on}) {
			t.Errorf("%s: sent %v, want the kept colour and brightness with the on: %s", c.feature, sent, on)
		}
	}
}

// The light comes on in the last white or colour written while it was off.
func TestTheLastWhiteOrColourWrittenWhileOffIsKept(t *testing.T) {
	i, bus, rec, _ := offColourLight(t, "color_xy")
	set(t, i, setColor(230, 70)...)
	n := rec.count()
	set(t, i, setWhite)
	if got := rec.changed(n); len(got) != 1 || got[capability.ColorTemperature] != 1e6/370.0 {
		t.Errorf("changes = %v, want the white, as the light will report its 370 mireds", got)
	}
	set(t, i, setOn)
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"color_temp":370,"state":"ON"}`}) {
		t.Errorf("a white written after a colour came on as %v, want the white alone", sent)
	}

	i, bus, _, _ = offColourLight(t, "color_xy")
	set(t, i, setWhite)
	set(t, i, setColor(230, 70)...)
	set(t, i, setOn)
	on := `{"color":` + sentColor(t, colorXY) + `,"state":"ON"}`
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{on}) {
		t.Errorf("a colour written after a white came on as %v, want the colour alone: %s", sent, on)
	}
}

func TestTheLightsReportOfAKeptColourIsntAChange(t *testing.T) {
	i, bus, rec, _ := offColourLight(t, "color_xy")
	set(t, i, setColor(230, 70)...)
	set(t, i, setOn)
	// Zigbee2MQTT reports the colour it sent the light.
	n := rec.count()
	report(t, bus, `{"state":"ON","color_mode":"xy","color":`+sentColor(t, colorXY)+`}`)
	if got := rec.changed(n); len(got) != 1 || got[capability.On] != true {
		t.Errorf("the light's report of the kept colour changed %v, want only its on", got)
	}
}

func TestALightTurnedOnElsewhereGetsItsKeptColour(t *testing.T) {
	i, bus, rec, _ := offColourLight(t, "color_xy")
	set(t, i, setColor(230, 70)...)
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a colour written to a light that's off sent %v", sent)
	}

	// A wall switch turns it on, in the white it had.
	n := rec.count()
	report(t, bus, `{"state":"ON","color_mode":"color_temp","color_temp":370,"color":{"x":0.4599,"y":0.4106}}`)
	want := `{"color":` + sentColor(t, colorXY) + `}`
	testkit.Eventually(t, "the kept colour sent", func() bool {
		return slices.Equal(bus.Sent(lightSet), []string{want})
	})
	if got := rec.changed(n); len(got) != 1 || got[capability.On] != true {
		t.Errorf("changes = %v, want it on, and still in the kept colour", got)
	}
}

// A light that never takes the kept colour, as one Zigbee2MQTT can't reach, says so once it's had
// time to.
func TestAKeptColourTheLightDoesntTakeLapses(t *testing.T) {
	i, bus, rec, clk := offColourLight(t, "color_xy")
	set(t, i, setColor(230, 70)...)
	set(t, i, setOn)

	clk.advance(settle)
	n := rec.count()
	report(t, bus, `{"state":"ON","color_mode":"color_temp","color_temp":370,"color":{"x":0.4599,"y":0.4106}}`)
	if got := rec.changed(n)[capability.ColorTemperature]; got != 1e6/370.0 {
		t.Errorf("color-temperature is %v, want the white the light shows", got)
	}
}

// A light with only a white keeps it too.
func TestAWhiteWrittenToALightThatsOffIsKept(t *testing.T) {
	i, bus, _, _ := light(t)
	report(t, bus, `{"state":"OFF","color_temp":250}`)
	set(t, i, setWhite)
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a white written to a light that's off sent %v", sent)
	}
	set(t, i, setOn)
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"color_temp":370,"state":"ON"}`}) {
		t.Errorf("sent %v, want the kept white with the on", sent)
	}
}

// A colour light that gives no mode has no white Oikade can read, so a white kept for it is the
// light's only until it's sent.
func TestAWhiteKeptForALightThatGivesNoModeEndsOnceSent(t *testing.T) {
	i, bus, rec, _ := colourLightOnClock(t, "color_xy")
	report(t, bus, `{"state":"OFF","color":{"x":0.4599,"y":0.4106}}`)
	set(t, i, setWhite)
	set(t, i, setOn)
	n := rec.count()
	report(t, bus, `{"state":"ON","color_temp":370,"color":{"x":0.4599,"y":0.4106}}`)
	if white, ok := rec.changed(n)[capability.ColorTemperature]; !ok || white != nil {
		t.Errorf("color-temperature is %v (reported %t), want null", white, ok)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.kept) != 0 {
		t.Errorf("kept %v after the light came on", i.kept)
	}
}
