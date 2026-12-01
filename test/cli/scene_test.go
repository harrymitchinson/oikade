package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oikade.dev/internal/host/api"
)

// lockUpScenes is a look in two scenes, each turned on by a switch.
const lockUpScenes = `package main

import "oikade.dev"

var (
	FrontLock = oikade.Device[oikade.DoorLock]("simulator/front-lock", oikade.Room("hall"))
	BackLock  = oikade.Device[oikade.DoorLock]("simulator/back-lock", oikade.Room("kitchen"))
	AwayMode  = oikade.Device[oikade.OnOffPlugInUnit]("simulator/away-mode")
	NightMode = oikade.Device[oikade.OnOffPlugInUnit]("simulator/night-mode")
)

func lockUp(home *oikade.Home) {
	lockUp := home.Look("lock-up").Set(FrontLock.Locked.To(true), BackLock.Locked.To(true))
	home.Scenes().Rank(
		home.Scene("away", AwayMode.On).Set(lockUp),
		home.Scene("night", NightMode.On).Set(lockUp),
	)
}
`

// oikade pause scene/lock-up stops the look in both scenes it's in, so neither locks the doors, and
// oikade resume brings it back.
func TestPausingALookStopsItInEveryScene(t *testing.T) {
	t.Parallel()
	bin := oikade(t)
	dir := newHome(t, bin)
	writing("scenes.go", lockUpScenes)(t, dir)
	replaceIn(t, filepath.Join(dir, "main.go"), returns, "\tlockUp(home)\n"+returns)
	data := startHost(t, `[
		{"name": "porch-light", "capabilities": ["on"], "values": {"on": false}},
		{"name": "porch-sensor", "capabilities": ["occupied"], "values": {"occupied": false}},
		{"name": "front-lock", "capabilities": ["locked"], "values": {"locked": false}},
		{"name": "back-lock", "capabilities": ["locked"], "values": {"locked": false}},
		{"name": "away-mode", "capabilities": ["on"], "values": {"on": false}},
		{"name": "night-mode", "capabilities": ["on"], "values": {"on": false}}
	]`)
	oik := func(args ...string) string {
		t.Helper()
		out, err := run(t, bin, dir, "", append(args, "--data-dir", data)...)
		if err != nil {
			t.Fatalf("oikade %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	status := func(refs ...string) api.Status {
		t.Helper()
		var st api.Status
		if out := oik(append([]string{"status", "--json"}, refs...)...); json.Unmarshal([]byte(out), &st) != nil {
			t.Fatalf("oikade status --json printed:\n%s", out)
		}
		return st
	}
	locks := func() []any {
		t.Helper()
		var values []any
		for _, d := range status("hardware/simulator/front-lock/locked", "hardware/simulator/back-lock/locked").Devices {
			for _, c := range d.Capabilities {
				values = append(values, c.Value)
			}
		}
		return values
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s never happened", what)
			}
		}
	}
	applies := func(scene string) func() bool {
		return func() bool {
			st := status(scene)
			return len(st.Scenes) == 1 && st.Scenes[0].Value != nil && *st.Scenes[0].Value
		}
	}
	oik("deploy")

	out := oik("pause", "scene/lock-up")
	if !strings.Contains(out, "Paused scene/lock-up, in scene/away and scene/night. It had no claims to end") {
		t.Errorf("oikade pause scene/lock-up printed:\n%s", out)
	}
	oik("set", "hardware/simulator/away-mode/on", "true")
	until("scene/away applying", applies("scene/away"))
	oik("set", "hardware/simulator/night-mode/on", "true")
	until("scene/night applying", applies("scene/night"))
	if got := locks(); len(got) != 2 || got[0] != false || got[1] != false {
		t.Fatalf("with scene/lock-up paused, the locks are %v", got)
	}
	if st := status("scene/lock-up"); len(st.Scenes) != 1 || !st.Scenes[0].Paused {
		t.Errorf("status says scene/lock-up is %+v", st.Scenes)
	}

	out = oik("resume", "scene/lock-up")
	if !strings.Contains(out, "Resumed scene/lock-up, in scene/away and scene/night") {
		t.Errorf("oikade resume scene/lock-up printed:\n%s", out)
	}
	until("both locks locking", func() bool {
		got := locks()
		return len(got) == 2 && got[0] == true && got[1] == true
	})
	out = oik("pause", "scene/lock-up")
	if !strings.Contains(out, "and ended its claims on hardware/simulator/back-lock/locked, "+
		"hardware/simulator/front-lock/locked") {
		t.Errorf("oikade pause scene/lock-up printed:\n%s", out)
	}
}
