package simhome

import (
	"testing"
	"time"

	"oikade.dev/internal/engine"
	"oikade.dev/internal/flow"
	"oikade.dev/internal/logging"
)

func noRules() ([]*engine.Compiled, map[string]*flow.Flow, error) { return nil, nil, nil }

// A sensor with nothing new to say hasn't gone: a budget's reading would go stale otherwise, however
// busy the rest of the log keeps the clock.
func TestDevicesStayFreshWhileOthersKeepTheClockBusy(t *testing.T) {
	start := time.Date(2030, time.January, 7, 8, 0, 0, 0, time.UTC)
	sim, err := New(Options{
		Home: Home{Compile: noRules}, Start: start, Log: logging.Discard(),
		Devices: []Device{{Hardware: "quiet", Capabilities: []string{"temperature"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	for m := 1; m <= 30; m++ {
		if err := sim.replayTo(start.Add(time.Duration(m) * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	snap, ok := sim.store.Get(key("quiet"))
	if !ok {
		t.Fatal("no device")
	}
	if snap.LastSeen.Before(start.Add(20 * time.Minute)) {
		t.Fatalf("last seen at %s", snap.LastSeen)
	}
}

// A device the log has offline isn't heard from, so a signal's MaxAge would leave it out, and it's
// heard from again as it comes back.
func TestAnOfflineDeviceIsntSeenUntilItsBack(t *testing.T) {
	start := time.Date(2030, time.January, 7, 8, 0, 0, 0, time.UTC)
	sim, err := New(Options{
		Home: Home{Compile: noRules}, Start: start, Log: logging.Discard(),
		Devices: []Device{{Hardware: "quiet", Capabilities: []string{"temperature"}}, {Hardware: "gone", Capabilities: []string{"temperature"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	lastSeen := func(name string) time.Time {
		t.Helper()
		snap, ok := sim.store.Get(key(name))
		if !ok {
			t.Fatalf("no device %s", name)
		}
		return snap.LastSeen
	}
	if err := sim.went("gone", false, start); err != nil {
		t.Fatal(err)
	}
	if err := sim.replayTo(start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !lastSeen("gone").Equal(start) || lastSeen("quiet").Before(start.Add(50*time.Minute)) {
		t.Fatalf("gone last seen at %s, quiet at %s", lastSeen("gone"), lastSeen("quiet"))
	}
	back := start.Add(time.Hour)
	if err := sim.went("gone", true, back); err != nil {
		t.Fatal(err)
	}
	if !lastSeen("gone").Equal(back) {
		t.Fatalf("gone last seen at %s once back, want %s", lastSeen("gone"), back)
	}
}
