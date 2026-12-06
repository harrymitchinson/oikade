package oikade

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"oikade.dev/internal/control"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/testkit"
)

// checked is what oikade check prints of a home: its mistakes, as the home's own check says them, or
// its warnings.
func checked(h *Home) string {
	if _, _, err := h.compile(); err != nil {
		return "Error: " + err.Error() + "\n"
	}
	var out strings.Builder
	for _, w := range h.manifest().Warnings {
		fmt.Fprintln(&out, "Warning:", w)
	}
	return out.String()
}

var nightTime = Daily("23:00", "06:00")

// What oikade check refuses in a scene list, and warns of, as it prints them.
func TestCheckOfScenes(t *testing.T) {
	var out bytes.Buffer
	var lamp DimmableLight
	var radiator Thermostat
	for _, tc := range []struct {
		name string
		home func(h *Home)
	}{
		{"a look inside itself", func(h *Home) {
			a, b := h.Look("a"), h.Look("b")
			a.Set(lamp.On.To(true), b)
			b.Set(a)
			h.Scenes().Default(a)
		}},
		{"a scene inside itself", func(h *Home) {
			night := h.Scene("night", nightTime).Set(lamp.On.To(false))
			late := h.Scene("late", Daily("01:00", "05:00")).Set(night)
			night.Set(late)
			h.Scenes().Rank(night)
		}},
		{"a scene latched inside another", func(h *Home) {
			dark := h.Scene("porch-after-dark", nightTime).LatchUntil(Daily("07:00", "08:00")).Set(lamp.On.To(true))
			h.Scenes().Rank(h.Scene("away", Not(lamp.On)).Set(dark))
		}},
		{"a scene latched two scenes deep", func(h *Home) {
			dark := h.Scene("porch-after-dark", nightTime).LatchUntil(Daily("07:00", "08:00")).Set(lamp.On.To(true))
			away := h.Scene("away", Not(lamp.On)).Set(dark)
			h.Scenes().Rank(h.Scene("holiday", Daily("00:00", "23:59")).Set(away))
		}},
		{"a flow twice in the list", func(h *Home) {
			party := h.Flow("party-time", func(*FlowRun) {}).When(lamp.On.Becomes(true))
			h.Scenes().Safety(party).Rank(party, h.Scene("evening", nightTime).Set(lamp.On.To(true)))
		}},
		{"a look and a scene that write nothing", func(h *Home) {
			h.Scenes().Rank(h.Scene("night", nightTime)).Default(h.Look("bare"))
		}},
		{"a scene the list doesn't reach", func(h *Home) {
			h.Scene("night", nightTime).Set(lamp.On.To(false))
			h.Scenes().Default(h.Look("day").Set(lamp.On.To(true)))
		}},
		{"two with one name", func(h *Home) {
			h.Scenes().
				Rank(h.Scene("night", nightTime).Set(lamp.On.To(false))).
				Default(h.Look("night").Set(lamp.On.To(true)))
		}},
		{"Scenes twice", func(h *Home) {
			day := h.Look("day").Set(lamp.On.To(true))
			h.Scenes().Default(day)
			h.Scenes().Default(day)
		}},
		{"a capability in two override calls", func(h *Home) {
			h.Scenes().
				OverrideFor(time.Hour, radiator.Setpoint).
				NoOverride(radiator.Setpoint).
				Rank(h.Scene("night", nightTime).Set(radiator.Setpoint.To(16)))
		}},
		{"a capability a decision has too", func(h *Home) {
			h.Decide(h.Room(Room("hall"), Heaters).Setpoint).Default(19)
			h.Scenes().Rank(h.Scene("night", nightTime).Set(radiator.Setpoint.To(16)))
		}},
		{"a room written twice for one kind", func(h *Home) {
			h.Scenes().Rank(h.Scene("night", nightTime).Set(
				h.Room(Room("hall"), Lights).On.To(false), h.Room(Room("hall"), Plugs).On.To(true),
				h.Room(Room("hall")).On.To(true),
			))
		}},
		{"a call that names what nothing in the list writes", func(h *Home) {
			h.Scenes().
				Limits(lamp.On, Limits{MinimumOff: time.Minute}).
				Rank(h.Scene("night", nightTime).Set(h.Room(Room("hall"), Plugs).On.To(false)))
		}},
		{"a room's kinds that Default doesn't set", func(h *Home) {
			h.Scenes().
				Rank(h.Scene("night", nightTime).Set(h.Room(Room("hall"), Plugs).On.To(false))).
				Default(h.Look("day").Set(h.Room(Room("hall"), Lights).On.To(true)))
		}},
		{"what only Rank sets", func(h *Home) {
			h.Scenes().
				Rank(h.Scene("night", nightTime).Set(radiator.Setpoint.To(16), lamp.On.To(false))).
				Default(h.Look("day").Set(radiator.Setpoint.To(19)))
		}},
		{"a tweak after its look", func(h *Home) {
			hall := h.Room(Room("hall"), Lights)
			warm := h.Look("warm-hall").Set(hall.On.To(true), hall.Brightness.To(40))
			h.Scenes().Rank(h.Scene("film", Not(lamp.On)).Set(warm, lamp.Brightness.To(15)))
		}},
		{"a scene below a look", func(h *Home) {
			h.Scenes().Rank(h.Look("bright").Set(lamp.On.To(true)), h.Scene("night", nightTime).Set(lamp.On.To(false)))
		}},
		{"a scene inside a scene, below its write", func(h *Home) {
			late := h.Scene("late", Daily("01:00", "05:00")).Set(lamp.On.To(false))
			h.Scenes().Rank(h.Scene("night", nightTime).Set(lamp.On.To(true), late))
		}},
		{"a scene below a safety look", func(h *Home) {
			h.Scenes().Safety(h.Look("off").Set(lamp.On.To(false))).Rank(h.Scene("night", nightTime).Set(lamp.On.To(true)))
		}},
		{"a member's write below its group's", func(h *Home) {
			lights := h.Group("hall-lights", lamp)
			h.Scenes().Rank(h.Scene("night", nightTime).Set(lights.On.To(false), lamp.On.To(true)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			declaring(t)
			lamp = Device[DimmableLight]("hall-lamp", Room("hall"))
			radiator = Device[Thermostat]("hall-radiator", Room("hall"))
			fmt.Fprintf(&out, "# %s\n%s\n", tc.name, checked(homeWith(Options{}, tc.home)))
		})
	}
	testkit.Golden(t, "check-scenes", out.Bytes())
}

// A room written for two kinds in one look is a write for each, and a call naming one device that
// only the room's write reaches gives it an arbitration of its own, with the call's.
func TestARoomsKindsAndADeviceACallNames(t *testing.T) {
	declaring(t)
	lamp := Device[DimmableLight]("hall-lamp", Room("hall"))
	Device[OnOffPlugInUnit]("hall-plug", Room("hall"))
	h := homeWith(Options{}, func(h *Home) {
		h.Scenes().
			Limits(lamp.On, Limits{MinimumOff: 5 * time.Minute}).
			Rank(h.Scene("night", nightTime).Set(
				h.Room(Room("hall"), Lights).On.To(false), h.Room(Room("hall"), Plugs).On.To(true),
			))
	})
	if _, _, err := h.compile(); err != nil {
		t.Fatal(err)
	}
	rules := h.manifest().Rules
	keys := make([]string, 0, len(rules))
	for _, r := range rules {
		keys = append(keys, r.Name)
	}
	lights := "scene/night/rank/room/hall/OnOffLight+DimmableLight+ColorTemperatureLight+ExtendedColorLight/on"
	if !strings.Contains(strings.Join(keys, " "), lights) {
		t.Errorf("the rules are %v", keys)
	}
	settings, err := h.settings()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(settings, func(c wire.DeviceControl) bool { return c.Device == "hall-lamp" })
	if i < 0 || settings[i].Entry.MinimumOff != control.Duration(5*time.Minute) || len(settings[i].Entry.Lines) != 2 {
		t.Errorf("the lamp's arbitration is %+v, in %+v", i, settings)
	}
}

// A pause of a look or a scene reaches its writes, and not a flow's or another scene's of the name.
func TestAPauseOfASceneIsItsWrites(t *testing.T) {
	for _, tc := range []struct {
		rule, name string
		want       bool
	}{
		{"scene/film", "scene/film/rank/device/hue/0x2/brightness", true},
		{"scene/warm", "scene/warm/in/film/rank/room/living/on", true},
		{"scene/film", "scene/warm/in/film/rank/room/living/on", true},
		{"film", "scene/film/rank/device/hue/0x2/brightness", false},
		{"scene/film", "scene/film-noir/rank/device/hue/0x2/brightness", false},
		{"scene/film", "film", false},
	} {
		if got := inScene(tc.rule, tc.name); got != tc.want {
			t.Errorf("a pause of %s reaches %s: %t, want %t", tc.rule, tc.name, got, tc.want)
		}
	}
}

// A nil look in a flow's Set says so.
func TestANilLookInAFlowSaysSo(t *testing.T) {
	var party *Look
	_, err := (&FlowRun{name: "party-time"}).sets([]flowPart{party.For(time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "a part is a nil look") {
		t.Fatalf("got %v", err)
	}
}

// A write below another is refused only when the one above applies whenever it does, on every device
// it covers: never for a room's write below a device's, nor for a scene below another with its own
// conditions, however alike.
func TestWritesThatMayStillWin(t *testing.T) {
	declaring(t)
	lamp := Device[DimmableLight]("hall-lamp", Room("hall"))
	for name, home := range map[string]func(h *Home){
		"a device's write above a room's": func(h *Home) {
			hall := h.Room(Room("hall"), Lights)
			h.Scenes().Rank(h.Scene("film", Not(lamp.On)).Set(lamp.Brightness.To(15), hall.Brightness.To(40)))
		},
		"a room's write below a look's of a device": func(h *Home) {
			h.Scenes().Rank(h.Look("lamp-on").Set(lamp.On.To(true)),
				h.Scene("night", nightTime).Set(h.Room(Room("hall"), Lights).On.To(false)))
		},
		"a scene below another with a Delay": func(h *Home) {
			h.Scenes().Rank(h.Scene("dusk", nightTime).Delay(time.Minute).Set(lamp.On.To(true)),
				h.Scene("night", nightTime).Set(lamp.On.To(false)))
		},
		"a look in Safety and in Rank": func(h *Home) {
			off := h.Look("lamp-off").Set(lamp.On.To(false))
			h.Scenes().Safety(off).Rank(off)
		},
		"a look in two scenes": func(h *Home) {
			off := h.Look("lamp-off").Set(lamp.On.To(false))
			h.Scenes().Rank(h.Scene("night", nightTime).Set(off), h.Scene("away", Not(lamp.On)).Set(off))
		},
	} {
		if _, _, err := homeWith(Options{}, home).compile(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
