package oikadetest_test

import (
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/oikadetest"
)

var (
	DeskLamp  = oikade.Device[oikade.OnOffLight]("desk-lamp")
	ShelfLamp = oikade.Device[oikade.OnOffLight]("shelf-lamp")
)

var (
	lamp       = oikade.Bool{Device: "lamp", Capability: oikade.On}
	lampLevel  = oikade.Number{Device: "lamp", Capability: oikade.Brightness}
	heaterOn   = oikade.Bool{Device: "heater", Capability: oikade.On}
	button     = oikade.Bool{Device: "button", Capability: oikade.On}
	glare      = oikade.Bool{Device: "glare", Capability: oikade.On}
	brightness = string(oikade.Brightness)
)

// stepDevices are a dimmable lamp, off at full brightness, a heater, a button and a switch that
// says the lamp came on bright.
func stepDevices() []oikadetest.Device {
	return []oikadetest.Device{
		{Hardware: "lamp", Capabilities: []string{on, brightness}, Values: map[string]any{on: false, brightness: 100.0}},
		{Hardware: "heater", Capabilities: []string{on}, Values: map[string]any{on: false}},
		{Hardware: "button", Capabilities: []string{on}, Values: map[string]any{on: false}},
		{Hardware: "glare", Capabilities: []string{on}, Values: map[string]any{on: false}},
		{Hardware: "fan", Capabilities: []string{on}, Values: map[string]any{on: false}},
		{Hardware: "desk-lamp", Capabilities: []string{on}, Values: map[string]any{on: true}},
		{Hardware: "shelf-lamp", Capabilities: []string{on}, Values: map[string]any{on: true}},
	}
}

// A flow's Set of the lamp's on and its brightness reaches it as one set: nothing ever sees it on at
// its old brightness, as it would if the on came first.
func TestAFlowsSetOfSeveralReachesTheDeviceAsOneSet(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	home.Flow("reading", func(r *oikade.FlowRun) {
		r.Set(lamp.To(true), lampLevel.To(40))
	}).When(button.Becomes(true))
	home.Flow("glare", setting(glare.To(true))).When(lamp.Becomes(true)).If(lampLevel.Above(50))
	h := oikadetest.New(t, home, oikadetest.Options{Devices: stepDevices()})
	h.Set(button, true)
	h.ExpectFinished("reading")
	h.ExpectValue(lamp, true)
	h.ExpectValue(lampLevel, 40.0)
	h.ExpectValue(glare, false)
}

// Where two parts of a step write one capability, the first wins, for a write and a claim alike.
func TestTheFirstPartOnACapabilityWins(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	warm := home.Flow("warm", func(r *oikade.FlowRun) {
		r.Set(fan.To(true), heaterOn.To(true).For(time.Hour), fan.To(false), heaterOn.To(false).For(2*time.Hour))
	}).When(button.Becomes(true))
	home.Decide(heaterOn).Flows(warm).Default(false)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: stepDevices()})
	h.Set(button, true)
	h.ExpectFinished("warm")
	h.ExpectValue(fan, true)
	h.ExpectValue(heaterOn, true)
	h.Advance(time.Hour + time.Minute)
	h.ExpectValue(heaterOn, false)
	for _, w := range h.Writes() {
		if w.Device == "fan" && w.Value != true {
			t.Errorf("the fan was written %v", w.Value)
		}
	}
}

// A step with a part that's refused, here a claim on a capability whose decision has no Flows line
// for the flow, claims and writes nothing, and the run fails.
func TestAStepWithARefusedPartDoesNothing(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	warm := home.Flow("warm", func(r *oikade.FlowRun) {
		r.Set(heaterOn.To(true).For(time.Hour), fan.To(true), lamp.To(true).For(time.Hour))
	}).When(button.Becomes(true))
	home.Decide(heaterOn).Flows(warm).Default(false)
	home.Decide(lamp).Default(false)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: stepDevices()})
	h.Set(button, true)
	if h.Finished("warm") {
		t.Error("the run succeeded")
	}
	for _, c := range h.Claims(heaterOn) {
		if c.Source == "flow/warm" {
			t.Errorf("the heater has the flow's claim: %+v", c)
		}
	}
	h.ExpectValue(heaterOn, false)
	h.ExpectValue(fan, false)
}

// A group's part is refused whole when a member refuses it, here one whose decision has no Flows
// line for the flow, and refuses the step with it: a group is declared, so that's a mistake in the
// code, where a room's member is read as it's written.
func TestAGroupsPartIsRefusedWithItsMember(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	lamps := home.Group("study-lamps", DeskLamp, ShelfLamp)
	home.Flow("study-off", func(r *oikade.FlowRun) {
		r.Set(lamps.On.To(false), fan.To(true))
	}).When(button.Becomes(true))
	home.Decide(ShelfLamp.On).Default(true)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: stepDevices()})
	h.Set(button, true)
	if h.Finished("study-off") {
		t.Error("the run succeeded")
	}
	h.ExpectValue(DeskLamp.On, true)
	h.ExpectValue(fan, false)
}

// A step of several replays after a crash as it was: its claims are the ones it made, and end
// together an hour after it, not an hour after the restart.
func TestAStepOfSeveralReplaysAfterARestart(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	evening := home.Flow("evening", func(r *oikade.FlowRun) {
		r.Set(heaterOn.To(true).For(time.Hour), lamp.To(true).For(time.Hour))
		r.Sleep(2 * time.Hour)
	}).When(button.Becomes(true))
	home.Decide(heaterOn).Flows(evening).Default(false)
	home.Decide(lamp).Flows(evening).Default(false)
	h := oikadetest.New(t, home, oikadetest.Options{Devices: stepDevices()})
	h.Set(button, true)
	h.Advance(30 * time.Minute)
	h.Restart()
	h.ExpectClaim(heaterOn, "flow/evening", "Normal")
	h.ExpectClaim(lamp, "flow/evening", "Normal")
	h.Advance(29 * time.Minute)
	h.ExpectValue(heaterOn, true)
	h.ExpectValue(lamp, true)
	h.Advance(2 * time.Minute)
	h.ExpectValue(heaterOn, false)
	h.ExpectValue(lamp, false)
	writes := 0
	for _, w := range h.Writes() {
		if w.Value == true {
			writes++
		}
	}
	if writes != 2 {
		t.Errorf("%d writes of true, want one each: %v", writes, h.Writes())
	}
}
