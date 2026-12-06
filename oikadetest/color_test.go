package oikadetest_test

import (
	"slices"
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/internal/capability"
	"oikade.dev/oikadetest"
)

var (
	LoungeLamp  = oikade.Color{Device: "lounge-lamp", Capability: "color"}
	LoungeStrip = oikade.Color{Device: "lounge-strip", Capability: "color"}
	LoungeBulb  = oikade.Color{Device: "lounge-bulb", Capability: "color"}
	LoungeRoom  = oikade.Room("lounge")
)

var (
	colorTemperature = capability.ColorTemperature
	hue, saturation  = capability.Hue, capability.Saturation
	colourLight      = []string{on, brightness, colorTemperature, hue, saturation}
)

// at6pm is a day's 18:00, an hour before the evening's white.
var at6pm = time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

// The evening's white, and a party's colour over it from a flow, which hands back to the white as one
// set when its claim ends.
func TestAPartysColourHandsBackToTheEveningsWhite(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(LoungeLamp).
		Flows().
		Case("evening", oikade.White(2700), oikade.Daily("19:00", "07:00")).
		Default(oikade.White(4000))
	home.Flow("party", func(r *oikade.FlowRun) {
		r.Set(home.Room(LoungeRoom, oikade.Lights).Color.To(oikade.HS(300, 80)).For(time.Hour))
	}).At(oikade.Clock("20:00"))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{{
		Hardware: "lounge-lamp", Room: "lounge", Capabilities: colourLight, DeviceType: oikade.ExtendedColorLight{},
		Values: map[string]any{on: true, brightness: 80.0, colorTemperature: 4000.0, hue: 40.0, saturation: 20.0},
	}}})
	h.ExpectValue(LoungeLamp, oikade.White(4000))

	h.Advance(90 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.White(2700))

	h.Advance(time.Hour)
	h.ExpectValue(LoungeLamp, oikade.HS(300, 80))
	lampWhite := oikade.Number{Device: "lounge-lamp", Capability: oikade.Capability[float64](colorTemperature)}
	if v, ok := h.Value(lampWhite); ok {
		t.Errorf("the lamp showing a colour has a colour temperature of %v", v)
	}

	h.Advance(time.Hour)
	h.ExpectValue(LoungeLamp, oikade.White(2700))
	writes := h.Writes()
	last := writes[len(writes)-1]
	partied := slices.ContainsFunc(writes, func(w oikadetest.Write) bool { return w.Value == oikade.HS(300, 80) })
	if last.Capability != "color" || last.Value != oikade.White(2700) || !partied {
		t.Errorf("the writes are %v, want the party's colour, then the evening's white as one set", writes)
	}
}

// A tap on a colour in an app sets the lamp's hue and saturation, which is one outside change of its
// colour, held as an override until the decision's answer next changes.
func TestATapOnAColourIsOneOverride(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(LoungeLamp).
		Case("evening", oikade.White(2700), oikade.Daily("19:00", "07:00")).
		OverrideUntilNext().
		Default(oikade.White(4000))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{{
		Hardware: "lounge-lamp", Capabilities: colourLight,
		Values: map[string]any{on: true, colorTemperature: 4000.0, hue: 40.0, saturation: 20.0},
	}}})
	h.ExpectValue(LoungeLamp, oikade.White(4000))
	before := len(h.Writes())

	h.Set(LoungeLamp, oikade.HS(230, 70))
	h.ExpectValue(LoungeLamp, oikade.HS(230, 70))
	claims := h.Claims(LoungeLamp)
	if len(claims) != 1 || claims[0].Source != "device" || claims[0].Value != oikade.HS(230, 70) || !claims[0].Winner {
		t.Errorf("the claims are %+v, want the tap's colour, winning", claims)
	}
	if got := h.Writes()[before:]; len(got) > 0 {
		t.Errorf("the tap was written over: %v", got)
	}

	h.Advance(90 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.White(2700))
}

// A colour's claim outlives a restart.
func TestAColoursClaimSurvivesARestart(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(LoungeLamp).Flows().Default(oikade.White(4000))
	home.Flow("party", func(r *oikade.FlowRun) {
		r.Set(LoungeLamp.To(oikade.HS(300, 80)).For(time.Hour))
	}).At(oikade.Clock("19:00"))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{{
		Hardware: "lounge-lamp", Capabilities: colourLight, Values: map[string]any{colorTemperature: 4000.0},
	}}})
	h.Advance(61 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.HS(300, 80))

	h.Restart()
	h.ExpectClaim(LoungeLamp, "flow/party", "Normal")
	h.ExpectValue(LoungeLamp, oikade.HS(300, 80))
	h.Advance(time.Hour)
	h.ExpectValue(LoungeLamp, oikade.White(4000))
}

// A room's colour leaves out a light with no hue, and a white reaches a light with no colour
// temperature as that white's colour.
func TestARoomsColourReachesTheLightsThatShowIt(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Flow("party", func(r *oikade.FlowRun) {
		r.Set(home.Room(LoungeRoom, oikade.Lights).Color.To(oikade.HS(300, 80)))
	}).At(oikade.Clock("19:00"))
	home.Flow("calm", func(r *oikade.FlowRun) {
		r.Set(home.Room(LoungeRoom, oikade.Lights).Color.To(oikade.White(2700)))
	}).At(oikade.Clock("20:00"))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{
		{Hardware: "lounge-lamp", Room: "lounge", Capabilities: colourLight,
			Values: map[string]any{colorTemperature: 4000.0}},
		{Hardware: "lounge-bulb", Room: "lounge", Capabilities: []string{on, brightness, colorTemperature},
			Values: map[string]any{colorTemperature: 4000.0}},
		{Hardware: "lounge-strip", Room: "lounge", Capabilities: []string{on, brightness, hue, saturation},
			Values: map[string]any{hue: 0.0, saturation: 0.0}},
	}})
	h.Advance(61 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.HS(300, 80))
	h.ExpectValue(LoungeStrip, oikade.HS(300, 80))
	h.ExpectValue(LoungeBulb, oikade.White(4000))

	h.Advance(time.Hour)
	h.ExpectValue(LoungeLamp, oikade.White(2700))
	h.ExpectValue(LoungeBulb, oikade.White(2700))
	strip, _ := h.Value(LoungeStrip)
	if want := capability.ForLight([]string{hue}, capability.White(2700)); strip != oikade.HS(want.Hue, want.Saturation) {
		t.Errorf("the strip is %v, want 2700 K's colour, %v", strip, want)
	}
}

// A scene's colour, over a look's in the scene list's Default.
func TestAScenesColourBeatsTheDefaultLooks(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	evening := home.Scene("evening", oikade.Daily("19:00", "23:00")).Set(LoungeLamp.To(oikade.HS(30, 60)))
	home.Scenes().Rank(evening).Default(home.Look("day").Set(LoungeLamp.To(oikade.White(5000))))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{{
		Hardware: "lounge-lamp", Capabilities: colourLight, Values: map[string]any{colorTemperature: 4000.0},
	}}})
	h.ExpectValue(LoungeLamp, oikade.White(5000))
	h.Advance(90 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.HS(30, 60))
	h.ExpectClaim(LoungeLamp, "scene/evening/rank/device/lounge-lamp/color", "Normal")
}

// A room's decision with a colour leaves it out on a bulb with no hue, where the white below it wins,
// rather than writing a hue the bulb doesn't have.
func TestARoomsDecidedColourSkipsABulbWithNoHue(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(home.Room(LoungeRoom, oikade.Lights).Color).
		Case("party", oikade.HS(300, 80), oikade.Daily("19:00", "23:00")).
		Default(oikade.White(2700))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{
		{Hardware: "lounge-lamp", Room: "lounge", Capabilities: colourLight,
			Values: map[string]any{colorTemperature: 4000.0}},
		{Hardware: "lounge-bulb", Room: "lounge", Capabilities: []string{on, brightness, colorTemperature},
			Values: map[string]any{colorTemperature: 4000.0}},
	}})
	h.ExpectValue(LoungeBulb, oikade.White(2700))
	h.Advance(90 * time.Minute)
	h.ExpectValue(LoungeLamp, oikade.HS(300, 80))
	h.ExpectValue(LoungeBulb, oikade.White(2700))
	h.Restart()
	h.Advance(time.Minute)
	h.ExpectValue(LoungeBulb, oikade.White(2700))
}

// A condition reads a light's colour as it shows it, and a flow's read of it outlives a restart.
func TestALightsColourCanBeRead(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(HallLamp).
		Case("matching", true, oikade.ConditionFunc("lamp is blue", func(s oikade.Snapshot) bool {
			return s.Get(LoungeLamp) == oikade.HS(230, 70)
		})).
		Default(false)
	home.Flow("echo", func(r *oikade.FlowRun) {
		c := r.Get(LoungeLamp)
		r.Sleep(time.Hour)
		r.Set(LoungeStrip.To(c))
	}).At(oikade.Clock("19:00"))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at6pm, Devices: []oikadetest.Device{
		{Hardware: "lounge-lamp", Capabilities: colourLight, Values: map[string]any{colorTemperature: 4000.0}},
		{Hardware: "lounge-strip", Capabilities: []string{on, hue, saturation},
			Values: map[string]any{hue: 0.0, saturation: 0.0}},
		{Hardware: "hall-lamp", Capabilities: []string{on}, Values: map[string]any{on: false}},
	}})
	h.ExpectValue(HallLamp, false)
	h.Set(LoungeLamp, oikade.HS(230, 70))
	h.ExpectValue(HallLamp, true)

	h.Advance(61 * time.Minute)
	h.Restart()
	h.Advance(time.Hour)
	h.ExpectValue(LoungeStrip, oikade.HS(230, 70))
}
