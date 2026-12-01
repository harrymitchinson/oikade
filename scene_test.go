package oikade

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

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
		{"what only Rank sets", func(h *Home) {
			h.Scenes().
				Rank(h.Scene("night", nightTime).Set(radiator.Setpoint.To(16), lamp.On.To(false))).
				Default(h.Look("day").Set(radiator.Setpoint.To(19)))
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
