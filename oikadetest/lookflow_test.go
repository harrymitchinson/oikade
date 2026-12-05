package oikadetest_test

import (
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/oikadetest"
)

// partyHome is example 6: a look in a flow, which the list ranks above the film, with brightness in
// place of colour. body is the flow's.
func partyHome(body func(r *oikade.FlowRun, party *oikade.Look)) (*oikade.Home, *oikade.Look) {
	home := oikade.NewHome(oikade.Options{})
	living := home.Room(Living, oikade.Lights)
	warm := home.Look("warm-living").Set(living.On.To(true), living.Brightness.To(40))
	film := home.Scene("film", LivingTV.On).
		Set(LivingLamp.Brightness.To(15), LivingShutter.Position.To(100), warm)
	evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).Set(warm)
	livingOff := home.Look("living-off").Set(living.On.To(false))
	party := home.Look("party").Set(living.Brightness.To(100), LivingShutter.Position.To(100))
	partyTime := home.Flow("party-time", func(r *oikade.FlowRun) { body(r, party) }).At(oikade.Clock("20:00"))
	home.Scenes().OverrideFor(time.Hour).Rank(partyTime, film, evening).Default(livingOff)
	return home, party
}

func forTwoHours(r *oikade.FlowRun, party *oikade.Look) { r.Set(party.For(2 * time.Hour)) }

func TestExample6ALookInAFlow(t *testing.T) {
	home, _ := partyHome(forTwoHours)
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("19:00"), Devices: filmDevices()})
	h.ExpectValue(LivingLamp.Brightness, 40.0)

	until(h, "20:00")
	h.ExpectFinished("party-time")
	h.ExpectValue(LivingLamp.Brightness, 100.0)
	h.ExpectValue(LivingSpot.Brightness, 100.0)
	h.ExpectValue(LivingLamp.On, true) // evening's
	h.ExpectValue(LivingShutter.Position, 100.0)
	h.ExpectClaim(LivingLamp.Brightness, "flow/party-time", "Normal")

	// The flow is above the film, so the party's look stays.
	until(h, "21:00")
	h.Set(LivingTV.On, true)
	h.ExpectValue(LivingLamp.Brightness, 100.0)
	h.ExpectValue(LivingSpot.Brightness, 100.0)

	until(h, "22:00")
	h.ExpectValue(LivingLamp.Brightness, 15.0) // the film's
	h.ExpectValue(LivingSpot.Brightness, 40.0)
	h.ExpectValue(LivingShutter.Position, 100.0)
}

func TestExample6WithTheTVOffTheEveningComesBack(t *testing.T) {
	home, _ := partyHome(forTwoHours)
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("19:00"), Devices: filmDevices()})
	until(h, "22:00")
	h.ExpectValue(LivingLamp.Brightness, 40.0)
	h.ExpectValue(LivingShutter.Position, 100.0) // nothing sets it, so it stays closed
}

// A look's claims end together, so they reach a lamp as one set: nothing ever sees it off at the
// party's brightness, or bright while it's still on.
func TestALooksClaimsEndTogetherAsOneSet(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	living := home.Room(Living, oikade.Lights)
	party := home.Look("party").Set(living.On.To(true), living.Brightness.To(70))
	partyTime := home.Flow("party-time", func(r *oikade.FlowRun) { r.Set(party.For(time.Hour)) }).
		At(oikade.Clock("20:00"))
	home.Flow("off-dim", setting(glare.To(true))).
		When(LivingLamp.On.Becomes(false)).If(LivingLamp.Brightness.Below(80))
	home.Flow("on-bright", setting(glare.To(true))).
		When(LivingLamp.Brightness).If(oikade.All(LivingLamp.On, LivingLamp.Brightness.Above(80)))
	home.Scenes().Rank(partyTime).Default(home.Look("living-off").Set(living.On.To(false), living.Brightness.To(100)))
	devices := append(filmDevices(), oikadetest.Device{
		Hardware: "glare", Capabilities: []string{on}, Values: map[string]any{on: false},
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("19:00"), Devices: devices})
	until(h, "20:00")
	h.ExpectValue(LivingLamp.On, true)
	h.ExpectValue(LivingLamp.Brightness, 70.0)
	until(h, "21:00")
	h.ExpectValue(LivingLamp.On, false)
	h.ExpectValue(LivingLamp.Brightness, 100.0)
	h.ExpectValue(glare, false)
}

// A run that set a look replays after a crash with the claims it made, which end two hours after
// the step, and once the look is edited, it's dropped, and its claims with it.
func TestARunThatSetALookReplaysUntilTheLookIsEdited(t *testing.T) {
	home, party := partyHome(func(r *oikade.FlowRun, party *oikade.Look) {
		r.Set(party.For(2 * time.Hour))
		r.Sleep(3 * time.Hour)
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("19:00"), Devices: filmDevices()})
	until(h, "20:30")
	h.Restart()
	h.ExpectClaim(LivingLamp.Brightness, "flow/party-time", "Normal")
	h.ExpectValue(LivingLamp.Brightness, 100.0)
	until(h, "21:00")
	h.ExpectValue(LivingLamp.Brightness, 100.0)

	party.Set(LivingLamp.On.To(true))
	h.Restart()
	h.ExpectValue(LivingLamp.Brightness, 40.0)
	for _, c := range h.Claims(LivingLamp.Brightness) {
		if c.Source == "flow/party-time" {
			t.Errorf("the dropped run's claim is left: %+v", c)
		}
	}
	if h.Finished("party-time") {
		t.Error("the edited run went on")
	}
}

// A flow in Safety beats a tap in the Home app, where one in Rank doesn't.
func TestAFlowInSafetyBeatsATap(t *testing.T) {
	for _, safety := range []bool{true, false} {
		home := oikade.NewHome(oikade.Options{})
		living := home.Room(Living, oikade.Lights)
		bright := home.Look("all-bright").Set(living.On.To(true), living.Brightness.To(100))
		intruder := home.Flow("intruder", func(r *oikade.FlowRun) { r.Set(bright.For(time.Hour)) }).
			When(button.Becomes(true))
		evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).
			Set(living.On.To(true), living.Brightness.To(40))
		list := home.Scenes().OverrideFor(time.Hour).Default(home.Look("living-off").Set(living.On.To(false)))
		level, want := "Normal", 30.0
		if safety {
			list.Safety(intruder).Rank(evening)
			level, want = "Safety", 100.0
		} else {
			list.Rank(intruder, evening)
		}
		devices := append(filmDevices(), oikadetest.Device{
			Hardware: "button", Capabilities: []string{on}, Values: map[string]any{on: false},
		})
		h := oikadetest.New(t, home, oikadetest.Options{Start: at("20:00"), Devices: devices})
		h.Set(button, true)
		h.ExpectValue(LivingLamp.Brightness, 100.0)
		h.ExpectClaim(LivingLamp.Brightness, "flow/intruder", level)
		h.Advance(time.Minute)
		h.Set(LivingLamp.Brightness, 30)
		h.ExpectValue(LivingLamp.Brightness, want)
	}
}

// A flow the list doesn't rank can't set what it writes: the step is refused, and the run fails.
func TestAFlowTheListDoesntRankCantSetWhatItWrites(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	living := home.Room(Living, oikade.Lights)
	dim := home.Look("dim").Set(living.Brightness.To(10))
	home.Flow("dim-down", func(r *oikade.FlowRun) { r.Set(dim.For(time.Hour)) }).When(button.Becomes(true))
	evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).
		Set(living.On.To(true), living.Brightness.To(40))
	home.Scenes().Rank(evening).Default(home.Look("living-off").Set(living.On.To(false)))
	devices := append(filmDevices(), oikadetest.Device{
		Hardware: "button", Capabilities: []string{on}, Values: map[string]any{on: false},
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("20:00"), Devices: devices})
	h.Set(button, true)
	if h.Finished("dim-down") {
		t.Error("the run succeeded")
	}
	h.ExpectValue(LivingLamp.Brightness, 40.0)
}

// A flow the list doesn't rank still sets a room's devices of kinds the list doesn't write.
func TestAFlowTheListDoesntRankSetsWhatItDoesntWrite(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	lights, plugs := home.Room(Living, oikade.Lights), home.Room(Living, oikade.Plugs)
	home.Flow("plugs-on", func(r *oikade.FlowRun) { r.Set(plugs.On.To(true).For(time.Hour)) }).
		When(button.Becomes(true))
	evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).Set(lights.On.To(true))
	home.Scenes().Rank(evening).Default(home.Look("living-off").Set(lights.On.To(false)))
	devices := append(filmDevices(), oikadetest.Device{
		Hardware: "button", Capabilities: []string{on}, Values: map[string]any{on: false},
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("20:00"), Devices: devices})
	h.Set(button, true)
	h.ExpectFinished("plugs-on")
	h.ExpectValue(LivingTV.On, true)
}

// A flow's room claim sets the room's other members and leaves one with its own decision, which has
// no Flows line for the flow, to that decision. The step succeeds.
func TestARoomsClaimLeavesAMemberToItsOwnDecision(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	living := home.Room(Living, oikade.Lights)
	bright := home.Look("bright").Set(living.Brightness.To(100))
	home.Flow("brighten", func(r *oikade.FlowRun) { r.Set(bright.For(time.Hour)) }).When(button.Becomes(true))
	home.Decide(LivingSpot.Brightness).Default(60)
	devices := append(filmDevices(), oikadetest.Device{
		Hardware: "button", Capabilities: []string{on}, Values: map[string]any{on: false},
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("20:00"), Devices: devices})
	h.ExpectValue(LivingSpot.Brightness, 60.0)
	h.Set(button, true)
	h.ExpectFinished("brighten")
	h.ExpectValue(LivingLamp.Brightness, 100.0)
	h.ExpectValue(LivingSpot.Brightness, 60.0)
	for _, c := range h.Claims(LivingSpot.Brightness) {
		if c.Source == "flow/brighten" {
			t.Errorf("the spot has the flow's claim: %+v", c)
		}
	}
}
