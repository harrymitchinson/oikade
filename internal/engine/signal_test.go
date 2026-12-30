package engine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/clock"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/testkit"
)

// A signal's change fires only the triggers that name it, to the value they ask for, and never a
// device's.
func TestASignalsChangeMatchesOnlyItsTriggers(t *testing.T) {
	c, err := NewTrigger(goKey("flow"), Trigger{Changes: []Change{
		{Signal: "anyone-home", To: false}, {Signal: "upstairs"}, {Device: "hall-sensor", Capability: capability.Occupied},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		signal string
		value  bool
		want   bool
	}{
		"to the value asked for":       {"anyone-home", false, true},
		"to another":                   {"anyone-home", true, false},
		"to any value":                 {"upstairs", true, true},
		"a signal no trigger names":    {"downstairs", true, false},
		"a device's name, as a signal": {"hall-sensor", true, false},
	} {
		if got := c.matchesSignal(tc.signal, tc.value); got != tc.want {
			t.Errorf("%s: matchesSignal = %v, want %v", name, got, tc.want)
		}
	}
	if c.matches("anyone-home", "", nil, "", true) {
		t.Error("a device's change matched a signal's trigger")
	}
}

func TestASignalsChangeIsChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		change Change
		want   string
	}{
		"with a device":     {Change{Signal: "anyone-home", Device: "hall-sensor"}, "names no device, room or capability"},
		"with a capability": {Change{Signal: "anyone-home", Capability: capability.Occupied}, "names no device"},
		"to a number":       {Change{Signal: "anyone-home", To: 1.0}, "a signal is true or false"},
	} {
		_, err := NewTrigger(goKey("flow"), Trigger{Changes: []Change{tc.change}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error with %q", name, err, tc.want)
		}
	}
}

// A signal's view leaves out the offline devices and those older than its MaxAge, names only those
// that had values to leave out, and says when the next of the rest gets too old.
func TestASignalsViewLeavesOutDeadDevices(t *testing.T) {
	now := time.Date(2030, time.January, 7, 8, 0, 0, 0, time.UTC)
	occupied := map[string]any{capability.Occupied: true}
	h := &home{
		devices: map[string]map[string]any{
			"hall": occupied, "landing": occupied, "attic": occupied, "cellar": {}, "study": occupied,
		},
		liveness: map[string]hub.Liveness{
			"hall":    {LastSeen: now.Add(-time.Hour)},
			"landing": {LastSeen: now.Add(-3 * time.Hour)},
			"attic":   {Offline: true, LastSeen: now},
			"cellar":  {Offline: true},
			"study":   {LastSeen: now.Add(-2 * time.Hour)},
		},
	}
	view, left, aged := h.forSignal(3*time.Hour, now)
	if !slices.Equal(left, []string{"attic", "landing"}) {
		t.Errorf("left = %v, want attic and landing", left)
	}
	if !aged.Equal(now.Add(time.Hour)) {
		t.Errorf("aged = %v, want the study's, an hour from now", aged)
	}
	for _, name := range []string{"attic", "cellar", "landing"} {
		if values, ok := view.devices[name]; !ok || len(values) > 0 {
			t.Errorf("the view has %s as %v, ok %v, want it there with no values", name, values, ok)
		}
	}
	if len(h.devices) != 5 {
		t.Errorf("the home itself lost devices: %v", h.devices)
	}

	// Without one, only the offline are, the attic and the cellar, which had nothing to leave out.
	if view, left, aged := h.forSignal(0, now); !slices.Equal(left, []string{"attic"}) || !aged.IsZero() ||
		len(view.devices["attic"]) > 0 || len(view.devices["hall"]) == 0 {
		t.Errorf("with no MaxAge: left = %v, aged = %v, devices %v, want the attic and cellar left out", left, aged,
			view.devices)
	}
}

// A signal names only the dead devices its conditions read, even one a look didn't get to, and never
// a dead device elsewhere in the home.
func TestASignalLeavesOutOnlyTheDeadDevicesItReads(t *testing.T) {
	now := time.Date(2030, time.January, 7, 8, 0, 0, 0, time.UTC)
	sensors := []string{"hall-sensor", "landing-sensor"}
	// As Any does, with a way to stop at the first sensor that sees someone.
	early := false
	anyMotion := func(vars Vars) (bool, error) {
		devices := vars["devices"].(map[string]map[string]any)
		for _, name := range sensors {
			vars[VarDeviceReads].(map[DeviceRead]bool)[DeviceRead{Device: name, Capability: capability.Occupied}] = true
			if on, _ := devices[name][capability.Occupied].(bool); on && early {
				return true, nil
			}
		}
		return false, nil
	}
	logs := testkit.Logs(t)
	said := map[string][]string{}
	e := &Engine{
		Clock: clock.NewFake(now), Log: logs.Logger, SignalStates: newMemoryStates[SignalState](),
		Signals: []Signal{
			{Name: "seen-recently", When: anyMotion},
			{Name: "morning", When: func(Vars) (bool, error) { return true, nil }},
		},
		OnSignalWhy: func(name, _ string, dead []string) { said[name] = dead },
	}
	e.initSignals()
	h := &home{
		devices: map[string]map[string]any{
			"hall-sensor":    {capability.Occupied: true},
			"landing-sensor": {capability.Occupied: true},
			"porch-lamp":     {capability.On: false},
		},
		liveness: map[string]hub.Liveness{
			"hall-sensor": {LastSeen: now}, "landing-sensor": {Offline: true}, "porch-lamp": {Offline: true},
		},
	}
	look := func() {
		t.Helper()
		e.mu.Lock()
		e.lookAtSignals(now, h)
		e.mu.Unlock()
		if got := said["seen-recently"]; !slices.Equal(got, []string{"landing-sensor"}) {
			t.Errorf("the signal over the sensors leaves out %v, want only landing-sensor", got)
		}
		if got := said["morning"]; len(got) > 0 {
			t.Errorf("the signal that reads no device leaves out %v", got)
		}
	}
	look()
	early = true
	look()
	e.runs.Wait()

	const leftOut = "Left dead Devices out of Signal"
	if !logs.Has(leftOut, "signal=signal/seen-recently", "landing-sensor") {
		t.Error("nothing logged the landing sensor being left out")
	}
	if logs.Has(leftOut, "porch-lamp") || logs.Has(leftOut, "signal=signal/morning") {
		t.Errorf("a device no signal reads was logged as left out:\n%s", strings.Join(logs.Lines(), "\n"))
	}
	if logs.Has("Counted every Device in Signal again") {
		t.Errorf("a look that stopped before the dead sensor counted it again:\n%s", strings.Join(logs.Lines(), "\n"))
	}
}

// A room's read leaves out a dead member only for a value it would have read, and only while the
// device is still in the room.
func TestASignalOverARoomLeavesOutOnlyWhatItWouldRead(t *testing.T) {
	inHall := func(name string) DeviceRead {
		return DeviceRead{Device: name, Capability: capability.Occupied, Room: "hall"}
	}
	s := &signalState{reads: map[DeviceRead]bool{
		inHall("hall-sensor"): true, inHall("hall-lamp"): true, inHall("moved-sensor"): true,
		{Device: "porch-sensor", Capability: capability.Occupied}: true,
	}}
	h := &home{
		devices: map[string]map[string]any{
			"hall-sensor":  {capability.Occupied: true},
			"hall-lamp":    {capability.On: false},
			"moved-sensor": {capability.Occupied: true},
			"porch-sensor": {capability.Occupied: false},
		},
		members: map[string]hub.Member{
			"hall-sensor": {Room: "hall"}, "hall-lamp": {Room: "hall"}, "moved-sensor": {Room: "garage"},
		},
	}
	dead := []string{"hall-lamp", "hall-sensor", "moved-sensor", "porch-sensor"}
	if got, want := s.leftOut(h, dead), []string{"hall-sensor", "porch-sensor"}; !slices.Equal(got, want) {
		t.Errorf("left out %v, want %v: not the lamp, which has nothing the room's read reads, nor the sensor "+
			"that left the room", got, want)
	}
}
