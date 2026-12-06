package oikadetest_test

import (
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/oikadetest"
)

var (
	DriveLanterns = oikade.Bool{Device: "drive-lanterns", Capability: oikade.On}
	GardenSensor  = struct {
		oikade.Hardware
		Illuminance oikade.Number
	}{oikade.Hardware{Key: "garden-sensor"}, oikade.Number{Device: "garden-sensor", Capability: oikade.Illuminance}}
	HallLamp = oikade.Bool{Device: "hall-lamp", Capability: oikade.On}
)

// The drive's lanterns come on at dusk. While the garden sensor's light level is invalid, the case
// can't be worked out, as before a first report, so the lanterns keep their state, and they follow
// the light level again once it's back.
func TestTheLanternsKeepTheirStateWhileTheLightLevelIsUnknown(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Decide(DriveLanterns).
		Case("dusk", true, GardenSensor.Illuminance.Below(30)).
		Default(false)
	illuminance := string(oikade.Illuminance)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: []oikadetest.Device{
		{Hardware: "drive-lanterns", Capabilities: []string{on}, Values: map[string]any{on: false}},
		{Hardware: "garden-sensor", Capabilities: []string{illuminance}, Values: map[string]any{illuminance: 200.0}},
	}})
	h.ExpectValue(DriveLanterns, false)

	h.Set(GardenSensor.Illuminance, 10)
	h.ExpectValue(DriveLanterns, true)

	h.Clear(GardenSensor.Illuminance)
	if v, ok := h.Value(GardenSensor.Illuminance); ok {
		t.Fatalf("the light level is %v after its sensor cleared it, want none", v)
	}
	h.Advance(time.Hour)
	h.ExpectValue(DriveLanterns, true)

	h.Set(GardenSensor.Illuminance, 50)
	h.ExpectValue(DriveLanterns, false)
	h.Clear(GardenSensor.Illuminance)
	h.Advance(time.Hour)
	h.ExpectValue(DriveLanterns, false)

	h.Set(GardenSensor.Illuminance, 12)
	h.ExpectValue(DriveLanterns, true)
}

// A group's Any skips a member that no longer has a value, as one that hasn't reported, rather than
// reading the last value it had.
func TestAGroupsAnySkipsAMemberWithNoValue(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	presence := home.Group("presence", HallSensor, BathroomSensor)
	home.Decide(HallLamp).Case("someone", true, presence.Occupied.Any()).Default(false)
	occupied := string(oikade.Occupied)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: []oikadetest.Device{
		{Hardware: "hall-sensor", Capabilities: []string{occupied}, Values: map[string]any{occupied: true}},
		{Hardware: "bathroom-sensor", Capabilities: []string{occupied}, Values: map[string]any{occupied: false}},
		{Hardware: "hall-lamp", Capabilities: []string{on}, Values: map[string]any{on: false}},
	}})
	h.ExpectValue(HallLamp, true)

	h.Clear(HallSensor.Occupied)
	h.ExpectValue(HallLamp, false)

	h.Set(BathroomSensor.Occupied, true)
	h.ExpectValue(HallLamp, true)
}
