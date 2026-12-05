package simhome_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/simhome"
)

const (
	on       = string(oikade.On)
	humidity = string(oikade.Humidity)
	contact  = string(oikade.Open)
)

func switchOf(device string) oikade.Bool {
	return oikade.Bool{Device: device, Capability: oikade.On}
}

func humidityOf(device string) oikade.Number {
	return oikade.Number{Device: device, Capability: oikade.Humidity}
}

func contactOf(device string) oikade.Bool {
	return oikade.Bool{Device: device, Capability: oikade.Open}
}

var monday = time.Date(2030, time.January, 7, 8, 0, 0, 0, time.UTC)

func fanAbove(threshold float64) *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(switchOf("fan")).
		Case("humid", true, humidityOf("sensor").Above(threshold)).Linger(10 * time.Minute).
		Default(false)
	return home
}

func options(t *testing.T, home *oikade.Home) simhome.Options {
	t.Helper()
	simulated, err := simhome.FromHome(home, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return simhome.Options{Home: simulated, Start: monday, Log: logging.Discard(), Devices: []simhome.Device{
		{Hardware: "sensor", Capabilities: []string{humidity}, Values: map[string]any{humidity: 40.0}},
		{Hardware: "fan", Capabilities: []string{on}, Values: map[string]any{on: false}},
	}}
}

// reading is an outside change: what a sensor did.
type reading struct {
	after time.Duration
	value float64
}

// recorded plays a home for real, as far as a simulation goes, and writes the log a host would have:
// each outside change, each write a moment after what caused it, and the device's answer after that.
func recorded(t *testing.T, home *oikade.Home, readings []reading) []api.Event {
	t.Helper()
	sim, err := simhome.New(options(t, home))
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	events := []api.Event{{
		Time: monday.Add(time.Second), Type: api.EventChange, Device: "sensor", Capability: humidity, Value: 40.0,
	}}
	seen := 0
	drain := func() {
		writes := sim.Writes()
		for _, w := range writes[seen:] {
			events = append(events,
				api.Event{Time: w.Time.Add(40 * time.Millisecond), Type: api.EventWrite, Device: w.Device, Capability: w.Capability, Value: w.Value},
				api.Event{Time: w.Time.Add(90 * time.Millisecond), Type: api.EventChange, Device: w.Device, Capability: w.Capability, Value: w.Value},
			)
		}
		seen = len(writes)
	}
	at := monday
	for _, r := range readings {
		if err := sim.Advance(monday.Add(r.after).Sub(at)); err != nil {
			t.Fatal(err)
		}
		drain()
		at = monday.Add(r.after)
		events = append(events, api.Event{Time: at, Type: api.EventChange, Device: "sensor", Capability: humidity, Value: r.value})
		if err := sim.Set("sensor", humidity, r.value); err != nil {
			t.Fatal(err)
		}
		drain()
	}
	if err := sim.Advance(monday.Add(end).Sub(at)); err != nil {
		t.Fatal(err)
	}
	drain()
	return events
}

// end is when the logs here stop.
const end = 60 * time.Hour

var damp = []reading{
	{time.Hour, 65}, {2 * time.Hour, 75}, {3 * time.Hour, 50},
	{24 * time.Hour, 80}, {26 * time.Hour, 45}, {50 * time.Hour, 72}, {51 * time.Hour, 40},
}

func head(now time.Time) simhome.ReplayHeader {
	return simhome.ReplayHeader{Log: api.EventLog{Now: now, Zone: "UTC"}, Since: monday}
}

// A replay runs the home in the host's zone, which a log names, or gives as an offset from an older
// host.
func TestReplayZoneIsTheHosts(t *testing.T) {
	for want, log := range map[string]api.EventLog{
		"Europe/Paris": {Zone: "Europe/Paris"},
		"host":         {Offset: 3600},
	} {
		raw, err := json.Marshal(simhome.ReplayHeader{Log: log})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "events.jsonl")
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		zone, err := simhome.ReplayZone(path)
		if err != nil || zone.String() != want {
			t.Errorf("got %v, %v; want %s", zone, err, want)
		}
	}
}

func TestUnchangedCodeShowsNoDifferences(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	r, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 {
		t.Fatalf("Differences from the same code: removed %v, added %v", r.Removed, r.Added)
	}
	if r.Deployed != 6 || r.Yours != 6 {
		t.Fatalf("%d writes deployed and %d replayed, want 6 of each", r.Deployed, r.Yours)
	}
	if r.Changes != len(damp) {
		t.Fatalf("%d changes went in, want %d: a device's answer to a write isn't one", r.Changes, len(damp))
	}
}

// The log has a controller's write and oikade set's, each saying whose it is. Neither is your
// automations', so a replay doesn't count them, and the change each made goes in as one from outside
// rather than as a device answering a write.
func TestAPersonsWritesArentYourAutomations(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	for i := range log {
		if log[i].Type == api.EventWrite {
			log[i].By = "case/fan/on/humid"
		}
	}
	tap, command := monday.Add(4*time.Hour), monday.Add(5*time.Hour)
	log = append(log,
		api.Event{Time: tap, Type: api.EventWrite, Device: "lamp", Capability: on, Value: true, By: "matter"},
		api.Event{Time: tap.Add(50 * time.Millisecond), Type: api.EventChange, Device: "lamp", Capability: on, Value: true},
		api.Event{Time: command, Type: api.EventWrite, Device: "lamp", Capability: on, Value: false, By: "command"},
		api.Event{Time: command.Add(50 * time.Millisecond), Type: api.EventChange, Device: "lamp", Capability: on, Value: false},
	)
	slices.SortStableFunc(log, func(a, b api.Event) int { return a.Time.Compare(b.Time) })
	opts := options(t, fanAbove(70))
	opts.Devices = append(opts.Devices, simhome.Device{Hardware: "lamp", Capabilities: []string{on}, Values: map[string]any{on: false}})
	r, err := simhome.Replay(opts, head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 {
		t.Fatalf("Differences from a person's writes: removed %v, added %v", r.Removed, r.Added)
	}
	if r.Deployed != 6 || r.Yours != 6 {
		t.Fatalf("%d writes deployed and %d replayed, want the rule's 6 of each", r.Deployed, r.Yours)
	}
	if r.Changes != len(damp)+2 {
		t.Fatalf("%d changes went in, want %d: what a person's write changed is an outside change", r.Changes, len(damp)+2)
	}
}

// A person's write straight after a rule's, to the same capability, isn't the device answering the
// rule: what it changed goes in, though it's a level within the time an answer takes.
func TestAPersonsWriteAfterARulesIsntItsAnswer(t *testing.T) {
	const position = string(oikade.Position)
	blind := oikade.Number{Device: "blind", Capability: oikade.Position}
	home := oikade.NewHome(oikade.Options{})
	home.Flow("shade", func(r *oikade.FlowRun) { r.Set(blind.To(50)) }).When(contactOf("door"))
	opts := options(t, home)
	opts.Devices = append(opts.Devices,
		simhome.Device{Hardware: "door", Capabilities: []string{contact}, Values: map[string]any{contact: false}},
		simhome.Device{Hardware: "blind", Capabilities: []string{position}, Values: map[string]any{position: 0.0}},
	)
	at := monday.Add(time.Hour)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "door", Capability: contact, Value: false},
		{Time: monday, Type: api.EventChange, Device: "blind", Capability: position, Value: 0.0},
		{Time: at, Type: api.EventChange, Device: "door", Capability: contact, Value: true},
		{Time: at, Type: api.EventWrite, Device: "blind", Capability: position, Value: 50.0, By: "flow/shade"},
		{Time: at.Add(time.Second), Type: api.EventChange, Device: "blind", Capability: position, Value: 50.0},
		{Time: at.Add(3 * time.Second), Type: api.EventWrite, Device: "blind", Capability: position, Value: 30.0, By: "matter"},
		{Time: at.Add(4 * time.Second), Type: api.EventChange, Device: "blind", Capability: position, Value: 30.0},
	}
	r, err := simhome.Replay(opts, head(monday.Add(2*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 1 {
		t.Fatalf("removed %v, added %v, %d deployed", r.Removed, r.Added, r.Deployed)
	}
	if r.Changes != 2 {
		t.Fatalf("%d changes went in, want the door's and the blind's from the controller", r.Changes)
	}
}

// What the log records for a device's history isn't anything your automations did or saw, and a fan
// that's away for a minute while nothing is written to it changes nothing, so a replay of a log with
// all of it reports what it would without.
func TestALogWithADevicesHistoryReplaysTheSame(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	want, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	at := monday.Add(4 * time.Hour)
	history := []api.Event{
		{Type: api.EventAvailability, Device: "fan", Ref: "device/fan", Message: api.AvailabilityOffline, Result: "no LAN key"},
		{Type: api.EventAvailability, Device: "fan", Ref: "device/fan", Message: api.AvailabilityOnline},
		{Type: api.EventPlugin, Ref: "plugin/overkiz", Message: "login refused"},
		{Type: api.EventPlugin, Ref: "plugin/overkiz"},
		{Type: api.EventMatter, Ref: "matter", Message: api.MatterWindowOpened},
		{Type: api.EventMatter, Ref: "matter", Message: api.MatterControllerPaired, Value: 1.0},
		{Type: api.EventMatter, Ref: "matter", Message: api.MatterWindowClosed},
		{Type: api.EventMatter, Ref: "matter", Message: api.MatterControllerLeft, Value: 1.0},
		{Type: api.EventForget, Device: "shed-lamp", Ref: "device/shed-lamp"},
	}
	for i := range history {
		history[i].Time = at.Add(time.Duration(i) * time.Minute)
	}
	with := slices.Concat(log, history)
	slices.SortStableFunc(with, func(a, b api.Event) int { return a.Time.Compare(b.Time) })
	got, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(end)), with)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the report is %+v, want %+v as without them", got, want)
	}
	if got.Deployed != 6 || got.Changes != len(damp) {
		t.Fatalf("%d writes and %d changes compared, want 6 and %d", got.Deployed, got.Changes, len(damp))
	}
}

func TestAChangedThresholdShowsExactlyTheWritesThatMoved(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	r, err := simhome.Replay(options(t, fanAbove(60)), head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	// The reading of 65 now turns the fan on an hour sooner. Nothing else moves.
	if len(r.Removed) != 1 || !r.Removed[0].Time.Round(time.Second).Equal(monday.Add(2*time.Hour)) || r.Removed[0].Value != true {
		t.Fatalf("Removed = %v", r.Removed)
	}
	if len(r.Added) != 1 || !r.Added[0].Time.Equal(monday.Add(time.Hour)) || r.Added[0].Value != true {
		t.Fatalf("Added = %v", r.Added)
	}
}

func TestCodeThatStopsWritingLeavesTheDeviceAlone(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	r, err := simhome.Replay(options(t, oikade.NewHome(oikade.Options{})), head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed) != 6 || len(r.Added) != 0 {
		t.Fatalf("removed %v, added %v", r.Removed, r.Added)
	}
}

func TestOnlyWritesSinceAreCompared(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	h := head(monday.Add(end))
	h.Since = monday.Add(12 * time.Hour)
	r, err := simhome.Replay(options(t, fanAbove(60)), h, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 4 {
		t.Fatalf("removed %v, added %v, %d deployed", r.Removed, r.Added, r.Deployed)
	}
}

func TestABaselineGivesValuesThatNeverChanged(t *testing.T) {
	h := head(monday.Add(time.Hour))
	h.Log.Baseline = map[string]map[string]any{"sensor": {humidity: 90.0}, "fan": {on: true}}
	log := []api.Event{{Time: monday.Add(time.Minute), Type: api.EventChange, Device: "other", Capability: on, Value: true}}
	r, err := simhome.Replay(options(t, fanAbove(70)), h, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Added)+len(r.Removed) != 0 {
		t.Fatalf("A hold already holding should have nothing new to write: added %v, removed %v", r.Added, r.Removed)
	}
}

// A flow's outside call could do anything, so a replay must not make it. A device write it would
// have made through one is what the check is for.
func TestReplayMakesNoOutsideCalls(t *testing.T) {
	calls := 0
	home := oikade.NewHome(oikade.Options{})
	home.Flow("alarm", func(r *oikade.FlowRun) {
		if _, err := r.Do("notify", func(context.Context) (bool, error) { calls++; return true, nil }); err != nil {
			r.Fail(err)
		}
		r.Set(switchOf("fan").To(true))
	}).When(contactOf("door"))
	opts := options(t, home)
	opts.Devices = append(opts.Devices, simhome.Device{Hardware: "door", Capabilities: []string{contact}, Values: map[string]any{contact: false}})
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "door", Capability: contact, Value: false},
		{Time: monday.Add(time.Minute), Type: api.EventChange, Device: "door", Capability: contact, Value: true},
	}
	r, err := simhome.Replay(opts, head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("The flow's outside call ran %d times", calls)
	}
	if r.Skipped["alarm/notify"] != 1 {
		t.Fatalf("Skipped = %v", r.Skipped)
	}
	if len(r.Added) != 1 {
		t.Fatalf("Added = %v: the flow should have carried on past the call", r.Added)
	}
}

func TestAFlowTakesTheAnswerItGotLastTime(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Flow("weather", func(r *oikade.FlowRun) {
		rain, err := r.Do("forecast", func(context.Context) (bool, error) {
			return false, errors.New("a replay must not make this call")
		})
		if err != nil {
			r.Fail(err)
		}
		r.Set(switchOf("fan").To(rain))
	}).When(humidityOf("sensor"))
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "sensor", Capability: humidity, Value: 40.0},
		{Time: monday.Add(time.Minute), Type: api.EventChange, Device: "sensor", Capability: humidity, Value: 50.0},
		{Time: monday.Add(time.Minute), Type: api.EventCall, Rule: "weather", Message: "forecast", Value: true},
		{Time: monday.Add(time.Minute), Type: api.EventWrite, Device: "fan", Capability: on, Value: true},
	}
	r, err := simhome.Replay(options(t, home), head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Skipped)+len(r.Added)+len(r.Removed) != 0 {
		t.Fatalf("skipped %v, added %v, removed %v", r.Skipped, r.Added, r.Removed)
	}
}

func TestNotesSayWhatElseCouldExplainADifference(t *testing.T) {
	log := []api.Event{
		{Time: monday.Add(-time.Minute), Type: api.EventChange, Device: "sensor", Capability: humidity, Value: 41.0},
		{Time: monday.Add(time.Hour), Type: api.EventProcess, Message: "disconnected"},
		{Time: monday.Add(time.Hour + 2*time.Second), Type: api.EventProcess, Message: "connected"},
		{Time: monday.Add(2 * time.Hour), Type: api.EventProcess, Message: "disconnected"},
		{Time: monday.Add(3 * time.Hour), Type: api.EventProcess, Message: "connected"},
		{Time: monday.Add(4 * time.Hour), Type: api.EventDeploy, Message: "abc"},
		{Time: monday.Add(5 * time.Hour), Type: api.EventPause, Rule: "fan", Message: "paused"},
	}
	r, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(6*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Notes) != 3 {
		t.Fatalf("Notes = %q, want the long outage, the deploy and the pause", r.Notes)
	}
}

func TestSomeoneChangingADeviceJustAfterAWriteIsAChange(t *testing.T) {
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "fan", Capability: on, Value: false},
		{Time: monday.Add(time.Hour), Type: api.EventWrite, Device: "fan", Capability: on, Value: true},
		{Time: monday.Add(time.Hour + time.Second), Type: api.EventChange, Device: "fan", Capability: on, Value: true},
		{Time: monday.Add(time.Hour + 8*time.Second), Type: api.EventChange, Device: "fan", Capability: on, Value: false},
	}
	r, err := simhome.Replay(options(t, oikade.NewHome(oikade.Options{})), head(monday.Add(2*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if r.Changes != 1 {
		t.Fatalf("%d changes went in, want the person's one", r.Changes)
	}
}

func TestADevicePairedLaterHasNoValueUntilItReports(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(switchOf("fan")).Case("humid", true, humidityOf("late").Above(70)).Default(false)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "fan", Capability: on, Value: false},
		{Time: monday.Add(5 * time.Hour), Type: api.EventChange, Device: "late", Capability: humidity, Value: 90.0},
	}
	r, err := simhome.Replay(options(t, home), head(monday.Add(6*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Added) != 1 || !r.Added[0].Time.Equal(monday.Add(5*time.Hour)) {
		t.Fatalf("Added = %v, want one write when the device first reported", r.Added)
	}
}

func TestWhatLandedAfterTheFetchBeganIsLeftOut(t *testing.T) {
	now := monday.Add(time.Hour)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "fan", Capability: on, Value: false},
		{Time: now.Add(3 * time.Second), Type: api.EventWrite, Device: "fan", Capability: on, Value: true},
	}
	r, err := simhome.Replay(options(t, oikade.NewHome(oikade.Options{})), head(now), log)
	if err != nil {
		t.Fatal(err)
	}
	if r.Deployed != 0 || len(r.Removed) != 0 {
		t.Fatalf("%d deployed, removed %v", r.Deployed, r.Removed)
	}
}

func TestTwoFlowsCanUseOneCallName(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	flowOf := func(name, device string, out string) {
		home.Flow(name, func(r *oikade.FlowRun) {
			got, err := r.Do("fetch", func(context.Context) (string, error) { return "", nil })
			if err != nil {
				r.Fail(err)
			}
			r.Set(switchOf(out).To(got == name))
		}).When(contactOf(device))
	}
	flowOf("a", "door-a", "fan")
	flowOf("b", "door-b", "fan-b")
	opts := options(t, home)
	at := monday.Add(time.Minute)
	event := func(device string, when time.Time, v bool) api.Event {
		return api.Event{Time: when, Type: api.EventChange, Device: device, Capability: contact, Value: v}
	}
	log := []api.Event{
		event("door-a", monday, false), event("door-b", monday, false),
		{Time: monday, Type: api.EventChange, Device: "fan-b", Capability: on, Value: false},
		{Time: monday, Type: api.EventChange, Device: "fan", Capability: on, Value: false},
		event("door-b", at, true),
		{Time: at, Type: api.EventCall, Rule: "b", Message: "fetch", Value: "b"},
		{Time: at, Type: api.EventWrite, Device: "fan-b", Capability: on, Value: true},
		event("door-a", at.Add(time.Minute), true),
		{Time: at.Add(time.Minute), Type: api.EventCall, Rule: "a", Message: "fetch", Value: "a"},
		{Time: at.Add(time.Minute), Type: api.EventWrite, Device: "fan", Capability: on, Value: true},
	}
	r, err := simhome.Replay(opts, head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Added)+len(r.Removed) != 0 {
		t.Fatalf("added %v, removed %v", r.Added, r.Removed)
	}
}

func TestAnOutageThatHasntEndedGetsANote(t *testing.T) {
	log := []api.Event{
		{Time: monday, Type: api.EventProcess, Message: "disconnected"},
		{Time: monday.Add(time.Second), Type: api.EventChange, Device: "fan", Capability: on, Value: false},
	}
	r, err := simhome.Replay(options(t, oikade.NewHome(oikade.Options{})), head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "down since") }) {
		t.Fatalf("Notes = %q", r.Notes)
	}
}

// A controller's write that a claim refused isn't one of your automations' writes, so it never
// counts against them.
func TestRefusedWritesAreNoDifference(t *testing.T) {
	log := recorded(t, fanAbove(70), damp)
	for _, at := range []time.Duration{90 * time.Minute, 25 * time.Hour} {
		log = append(log, api.Event{
			Time: monday.Add(at), Type: api.EventRefused, Device: "fan", Capability: on, Value: false,
			Message: "Rule/hall-too-humid holds it at Safety",
		})
	}
	slices.SortStableFunc(log, func(a, b api.Event) int { return a.Time.Compare(b.Time) })
	r, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(end)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 6 || r.Changes != len(damp) {
		t.Fatalf("removed %v, added %v, %d deployed, %d changes", r.Removed, r.Added, r.Deployed, r.Changes)
	}
}

// A log that begins with the host starting has the deployed version's first writes in it: your code
// starts when the deployed version did, and its first writes are compared with those.
func TestWritesOnStartingAreComparedWhenTheLogHasTheStart(t *testing.T) {
	connected := monday.Add(3 * time.Second)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "sensor", Capability: humidity, Value: 40.0},
		{Time: monday, Type: api.EventChange, Device: "fan", Capability: on, Value: true},
		{Time: connected, Type: api.EventProcess, Message: "connected"},
		{Time: connected.Add(40 * time.Millisecond), Type: api.EventWrite, Device: "fan", Capability: on, Value: false},
		{Time: connected.Add(90 * time.Millisecond), Type: api.EventChange, Device: "fan", Capability: on, Value: false},
	}
	r, err := simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 1 || r.Yours != 1 {
		t.Errorf("got removed %v, added %v, %d deployed and %d yours, want the one write on starting in both",
			r.Removed, r.Added, r.Deployed, r.Yours)
	}

	// The host can stamp the deployed version's first write a moment before it says it connected,
	// though it's after in the log.
	same := slices.Clone(log)
	same[3].Time = connected.Add(-time.Millisecond)
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), same)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 1 || r.Yours != 1 {
		t.Errorf("with the write as it connected, got removed %v, added %v, %d deployed and %d yours",
			r.Removed, r.Added, r.Deployed, r.Yours)
	}

	// A write well before the connect is an earlier process's: the log began with one running.
	earlier := slices.Insert(slices.Clone(log), 2, api.Event{Time: monday, Type: api.EventWrite, Device: "fan", Capability: on, Value: true})
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), earlier)
	if err != nil {
		t.Fatal(err)
	}
	if r.From.Equal(connected) || r.Yours != 0 {
		t.Errorf("replayed from %s with %d writes of yours, want your code started before the log, its writes on "+
			"starting not counted, as a write came well before the connect", r.From, r.Yours)
	}

	// What a device said before the connect is how it was when the process connected: someone
	// switching the fan on first leaves it on, and the code's write on starting is the same.
	toggled := slices.Insert(slices.Clone(log), 2,
		api.Event{Time: monday.Add(time.Second), Type: api.EventChange, Device: "fan", Capability: on, Value: false},
		api.Event{Time: monday.Add(2 * time.Second), Type: api.EventChange, Device: "fan", Capability: on, Value: true})
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), toggled)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Yours != 1 {
		t.Errorf("with the fan toggled before the connect, got removed %v, added %v and %d yours", r.Removed, r.Added, r.Yours)
	}

	// A device's first report after the connect is a change the running process saw.
	late := append(slices.Clone(log),
		api.Event{Time: connected.Add(40 * time.Second), Type: api.EventChange, Device: "late-sensor", Capability: humidity, Value: 80.0})
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), late)
	if err != nil {
		t.Fatal(err)
	}
	if r.Changes != 1 {
		t.Errorf("got %d changes, want the late sensor's report after the connect", r.Changes)
	}

	// Your code changed what it writes on starting.
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), slices.Delete(slices.Clone(log), 3, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Added) != 1 || len(r.Removed) != 0 {
		t.Errorf("got removed %v, added %v, want your write on starting added", r.Removed, r.Added)
	}

	// A log that begins with the deployed version already running has none of its first writes, so
	// yours aren't counted either.
	r, err = simhome.Replay(options(t, fanAbove(70)), head(monday.Add(time.Hour)), log[:2])
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Yours != 0 {
		t.Errorf("got removed %v, added %v and %d yours, want nothing from before the log", r.Removed, r.Added, r.Yours)
	}
}

// awayOptions is a home whose towel rail drops to 7 while the signal anyone-home, over the hall and
// bathroom sensors, is false. signal adds Linger or MaxAge.
func awayOptions(t *testing.T, signal func(oikade.Signal) oikade.Signal) simhome.Options {
	t.Helper()
	home := oikade.NewHome(oikade.Options{})
	presence := home.Group("presence", sensor{oikade.Hardware{Key: "hall-sensor"}, hallSensor},
		sensor{oikade.Hardware{Key: "bathroom-sensor"}, bathroomSensor})
	anyoneHome := signal(home.Signal("anyone-home", presence.Occupied.Any()))
	home.Decide(towelRail).Case("away", 7, oikade.Not(anyoneHome)).Default(19)
	simulated, err := simhome.FromHome(home, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return simhome.Options{Home: simulated, Start: monday, Log: logging.Discard(), Devices: []simhome.Device{
		{Hardware: "hall-sensor", Capabilities: []string{occupied}},
		{Hardware: "bathroom-sensor", Capabilities: []string{occupied}},
		{Hardware: "towel-rail", Capabilities: []string{setpoint}},
	}}
}

func lingering(s oikade.Signal) oikade.Signal { return s.Linger(2 * time.Hour) }

// A sensor that went offline while it saw someone stopped counting in the real home, so the signal's
// Linger ran out and the towel rail dropped. A replay has it offline too, and does the same.
func TestASensorOfflineInTheLogLeavesASignal(t *testing.T) {
	gone := monday.Add(time.Hour)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "hall-sensor", Capability: occupied, Value: true},
		{Time: monday, Type: api.EventChange, Device: "bathroom-sensor", Capability: occupied, Value: false},
		{Time: monday, Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 19.0},
		{Time: gone, Type: api.EventAvailability, Device: "hall-sensor", Message: api.AvailabilityOffline, Result: "no route"},
		{Time: gone.Add(2 * time.Hour), Type: api.EventWrite, Device: "towel-rail", Capability: setpoint, Value: 7.0, By: "case/towel-rail/setpoint/away"},
		{Time: gone.Add(2*time.Hour + time.Second), Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 7.0},
	}
	r, err := simhome.Replay(awayOptions(t, lingering), head(monday.Add(6*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 1 || r.Yours != 1 {
		t.Fatalf("removed %v, added %v, %d deployed and %d yours, want the towel rail dropping as the Linger ran out",
			r.Removed, r.Added, r.Deployed, r.Yours)
	}

	// Back online, it counts again, and the towel rail goes back up.
	back := gone.Add(3 * time.Hour)
	withBack := slices.Concat(log, []api.Event{
		{Time: back, Type: api.EventAvailability, Device: "hall-sensor", Message: api.AvailabilityOnline},
		{Time: back.Add(time.Minute), Type: api.EventWrite, Device: "towel-rail", Capability: setpoint, Value: 19.0},
		{Time: back.Add(time.Minute + time.Second), Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 19.0},
	})
	r, err = simhome.Replay(awayOptions(t, lingering), head(monday.Add(6*time.Hour)), withBack)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Removed)+len(r.Added) != 0 || r.Deployed != 2 {
		t.Fatalf("with the sensor back, removed %v, added %v and %d deployed", r.Removed, r.Added, r.Deployed)
	}
}

// A sensor that went offline before the deployed version connected was already left out when it
// started, so what it wrote on starting is what a signal without the sensor says.
func TestASensorOfflineBeforeTheStartIsLeftOutFromIt(t *testing.T) {
	connected := monday.Add(30 * time.Second)
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "hall-sensor", Capability: occupied, Value: true},
		{Time: monday, Type: api.EventChange, Device: "bathroom-sensor", Capability: occupied, Value: false},
		{Time: monday, Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 19.0},
		{Time: monday.Add(10 * time.Second), Type: api.EventAvailability, Device: "hall-sensor", Message: api.AvailabilityOffline},
		{Time: connected, Type: api.EventProcess, Message: "connected"},
		{Time: connected.Add(40 * time.Millisecond), Type: api.EventWrite, Device: "towel-rail", Capability: setpoint, Value: 7.0},
		{Time: connected.Add(90 * time.Millisecond), Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 7.0},
	}
	r, err := simhome.Replay(awayOptions(t, lingering), head(connected.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if !r.From.Equal(connected) || len(r.Removed)+len(r.Added) != 0 || r.Deployed != 1 || r.Yours != 1 {
		t.Fatalf("from %s, removed %v, added %v, %d deployed and %d yours, want the towel rail dropped on starting",
			r.From, r.Removed, r.Added, r.Deployed, r.Yours)
	}
}

// A sensor that's online counts as reporting however short a signal's MaxAge, so the signal never
// leaves it out between two of the replay's sweeps.
func TestAShortMaxAgeLeavesOutNoSensorThatsOnline(t *testing.T) {
	log := []api.Event{
		{Time: monday, Type: api.EventChange, Device: "hall-sensor", Capability: occupied, Value: true},
		{Time: monday, Type: api.EventChange, Device: "bathroom-sensor", Capability: occupied, Value: false},
		{Time: monday, Type: api.EventChange, Device: "towel-rail", Capability: setpoint, Value: 19.0},
	}
	short := func(s oikade.Signal) oikade.Signal { return s.MaxAge(5 * time.Minute) }
	r, err := simhome.Replay(awayOptions(t, short), head(monday.Add(3*time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if r.Yours != 0 {
		t.Fatalf("your code wrote %v, want nothing while the hall sensor sees someone", r.Added)
	}
}

// A replay can't see a device go quiet, so a signal's MaxAge only ever leaves out one the log has
// offline, and the report says so.
func TestASignalsMaxAgeGetsANote(t *testing.T) {
	log := []api.Event{{Time: monday, Type: api.EventChange, Device: "hall-sensor", Capability: occupied, Value: true}}
	r, err := simhome.Replay(awayOptions(t, func(s oikade.Signal) oikade.Signal { return s.MaxAge(time.Hour) }), head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.HasPrefix(n, "signal/anyone-home has a MaxAge") }) {
		t.Fatalf("Notes = %q", r.Notes)
	}
	r, err = simhome.Replay(awayOptions(t, lingering), head(monday.Add(time.Hour)), log)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Notes) != 0 {
		t.Fatalf("Notes = %q, want none without a MaxAge", r.Notes)
	}
}
