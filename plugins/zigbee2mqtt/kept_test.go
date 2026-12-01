package zigbee2mqtt

import (
	"encoding/json"
	"path/filepath"
	"slices"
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

// light is the IKEA LED1545G12 fixture's light, as lamp.
func light(t *testing.T) (*Instance, *mqtt.Memory, *recorder) {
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
	now := time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)
	i := &Instance{
		Key: dev("z2m"), BaseTopic: "z2m", Bus: bus, Sink: rec,
		Now: func() time.Time { return now }, Log: logging.Discard(),
		// No /get goes out.
		getInterval: time.Hour,
	}
	i.SetDevices(map[string]ident.ID{fixtureIEEE: lamp})
	if err := i.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Stop)
	return i, bus, rec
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
	i, bus, rec := light(t)
	report(t, bus, `{"state":"OFF","brightness":254}`)

	before := rec.count()
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); len(sent) != 0 {
		t.Errorf("a brightness written to a light that's off sent %v, which turns it on", sent)
	}
	got := rec.since(before)
	if len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 40.0 || got[0].Previous != 100.0 {
		t.Errorf("changes = %+v, want the light's brightness 40, from 100", got)
	}
	if _, ok := rec.seen[lamp]; !ok {
		t.Error("the kept brightness wasn't reported")
	}

	// What the light says meanwhile is the brightness it had, so it isn't a change.
	before = rec.count()
	report(t, bus, `{"state":"OFF","brightness":254,"linkquality":90}`)
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.LinkQuality {
		t.Errorf("a report while it's off changed %+v, want only its link quality", got)
	}
}

func TestAnOffAndABrightnessSendOnlyTheOff(t *testing.T) {
	i, bus, rec := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)

	before := rec.count()
	set(t, i, setOff, setBrightness(40))
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"state":"OFF"}`}) {
		t.Errorf("a set of off and a brightness sent %v, want only the off", sent)
	}
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 40.0 {
		t.Errorf("changes = %+v, want the brightness kept and reported", got)
	}
}

func TestTheNextOnSendsTheKeptBrightness(t *testing.T) {
	i, bus, _ := light(t)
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
	i, bus, rec := light(t)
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

	// Once it's sent, what the light reports is its own.
	before = rec.count()
	report(t, bus, `{"state":"ON","brightness":102}`)
	if got := rec.since(before); len(got) != 1 || got[0].Capability != capability.Brightness || got[0].Value != 40.2 {
		t.Errorf("changes = %+v, want the light's own brightness", got)
	}
}

// A report from before an off reached the light isn't the light coming on: sending the kept
// brightness then would turn it back on.
func TestAnOffTheLightHasntReportedKeepsTheBrightness(t *testing.T) {
	i, bus, rec := light(t)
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

// A light not heard from yet may be off.
func TestABrightnessForALightNotHeardFromWaitsForItsOn(t *testing.T) {
	i, bus, _ := light(t)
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
	i, bus, _ := light(t)
	report(t, bus, `{"state":"ON","brightness":254}`)
	set(t, i, setBrightness(40))
	if sent := bus.Sent(lightSet); !slices.Equal(sent, []string{`{"brightness":102}`}) {
		t.Errorf("sent %v", sent)
	}
}
