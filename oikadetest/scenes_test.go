package oikadetest_test

import (
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/oikadetest"
)

// The design's examples of looks, scenes and the list (OIK-401), with brightness for colour, which
// is OIK-22's.

var (
	Living, Hallway, Cuisine, Chamber = oikade.Room("living"), oikade.Room("hallway"), oikade.Room("cuisine"),
		oikade.Room("chamber")

	LivingLamp    = oikade.Device[oikade.DimmableLight]("living-lamp", Living)
	LivingSpot    = oikade.Device[oikade.DimmableLight]("living-spot", Living)
	LivingTV      = oikade.Device[oikade.OnOffPlugInUnit]("living-tv", Living) // the TV's plug
	LivingShutter = oikade.Device[oikade.WindowCovering]("living-shutter", Living)
	HallwayLamp   = oikade.Device[oikade.DimmableLight]("hallway-lamp", Hallway)
	FrontLock     = oikade.Device[oikade.DoorLock]("front-lock", Hallway)
	BackLock      = oikade.Device[oikade.DoorLock]("back-lock", Cuisine)
	CuisineSpots  = oikade.Device[oikade.DimmableLight]("cuisine-spots", Cuisine)
	CuisineStrip  = oikade.Device[oikade.DimmableLight]("cuisine-strip", Cuisine)
	ChambreAC     = oikade.Device[oikade.RoomAirConditioner]("chamber-ac", Chamber)
	ChambreWindow = oikade.Device[oikade.ContactSensor]("chamber-window", Chamber)
	ChambreSensor = oikade.Device[struct {
		oikade.OccupancySensor
		Temperature oikade.Number
	}]("chamber-sensor", Chamber)
	LivingMotion = oikade.Device[oikade.OccupancySensor]("living-motion", Living)
	Porch        = oikade.Device[oikade.DimmableLight]("porch", Garden)
	GardenSpots  = oikade.Device[oikade.DimmableLight]("garden-spots", Garden)

	Garden = oikade.Room("garden")
)

// at is a time on the day the examples run, in UTC.
func at(hhmm string) time.Time {
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		panic(err)
	}
	return time.Date(2030, time.January, 7, t.Hour(), t.Minute(), 0, 0, time.UTC)
}

// until moves the home's clock on to the next hhmm.
func until(h *oikadetest.Home, hhmm string) {
	t := at(hhmm)
	for t.Before(h.Now()) {
		t = t.Add(24 * time.Hour)
	}
	h.Advance(t.Sub(h.Now()))
}

// filmHome is example 1: one look in two scenes, the film's own writes first.
func filmHome() *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	living := home.Room(Living, oikade.Lights)
	warm := home.Look("warm-living").Set(living.On.To(true), living.Brightness.To(40))
	film := home.Scene("film", LivingTV.On).
		Set(LivingLamp.Brightness.To(15), LivingShutter.Position.To(100), warm)
	evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).Set(warm)
	livingOff := home.Look("living-off").Set(living.On.To(false))
	home.Scenes().OverrideFor(time.Hour).Rank(film, evening).Default(livingOff)
	return home
}

// filmDevices are the lounge's lights off at full brightness, the TV off and the shutter open.
func filmDevices() []oikadetest.Device {
	brightness, position := string(oikade.Brightness), string(oikade.Position)
	light := func(name string) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: "living", DeviceType: oikade.DimmableLight{}, Capabilities: []string{on, brightness},
			Values: map[string]any{on: false, brightness: 100.0},
		}
	}
	return []oikadetest.Device{
		light("living-lamp"), light("living-spot"),
		{
			Hardware: "living-tv", Room: "living", DeviceType: oikade.OnOffPlugInUnit{}, Capabilities: []string{on},
			Values: map[string]any{on: false},
		},
		{Hardware: "living-shutter", Room: "living", Capabilities: []string{position}, Values: map[string]any{position: 0.0}},
	}
}

func TestExample1OneLookInTwoScenes(t *testing.T) {
	h := oikadetest.New(t, filmHome(), oikadetest.Options{Start: at("18:59"), Devices: filmDevices()})
	h.ExpectValue(LivingLamp.On, false)

	until(h, "19:00")
	h.ExpectValue(LivingLamp.On, true)
	h.ExpectValue(LivingLamp.Brightness, 40.0)
	h.ExpectValue(LivingSpot.On, true)
	h.ExpectValue(LivingSpot.Brightness, 40.0)
	h.ExpectValue(LivingShutter.Position, 0.0)

	until(h, "21:00")
	h.Set(LivingTV.On, true)
	h.ExpectValue(LivingLamp.Brightness, 15.0)
	h.ExpectValue(LivingLamp.On, true)
	h.ExpectValue(LivingShutter.Position, 100.0)
	h.ExpectValue(LivingSpot.Brightness, 40.0)

	until(h, "22:30")
	h.Set(LivingTV.On, false)
	h.ExpectValue(LivingLamp.Brightness, 40.0)
	h.ExpectValue(LivingShutter.Position, 100.0) // No scene sets it now, so it stays closed.

	until(h, "23:30")
	h.ExpectValue(LivingLamp.On, false)
	h.ExpectValue(LivingSpot.On, false)
	h.ExpectValue(LivingLamp.Brightness, 40.0)
}

// downstairsDevices are the hallway's lamp and lock, the kitchen's two lights and lock, all off and
// unlocked.
func downstairsDevices() []oikadetest.Device {
	brightness, locked := string(oikade.Brightness), string(oikade.Locked)
	light := func(name, room string) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: room, DeviceType: oikade.DimmableLight{}, Capabilities: []string{on, brightness},
			Values: map[string]any{on: false, brightness: 100.0},
		}
	}
	lock := func(name, room string) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: room, Capabilities: []string{locked}, Values: map[string]any{locked: false},
		}
	}
	return []oikadetest.Device{
		light("hallway-lamp", "hallway"), light("cuisine-spots", "cuisine"), light("cuisine-strip", "cuisine"),
		lock("front-lock", "hallway"), lock("back-lock", "cuisine"),
	}
}

// kitchenHome is example 2: a room's scene and a group's, on one light, in the order given.
func kitchenHome(nightFirst bool) *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	kitchen := home.Room(Cuisine, oikade.Lights)
	downstairs := home.Group("downstairs", HallwayLamp, CuisineSpots, FrontLock)
	kitchenEvening := home.Scene("kitchen-evening", oikade.Daily("18:00", "23:45")).
		Set(kitchen.On.To(true), kitchen.Brightness.To(30))
	night := home.Scene("night", oikade.Daily("23:30", "06:00")).Set(downstairs.On.To(false))
	kitchenOff := home.Look("kitchen-off").Set(kitchen.On.To(false))
	list := home.Scenes().OverrideFor(time.Hour).Default(kitchenOff)
	if nightFirst {
		list.Rank(night, kitchenEvening)
	} else {
		list.Rank(kitchenEvening, night)
	}
	return home
}

func TestExample2ARoomsSceneAndAGroupsOnOneLight(t *testing.T) {
	h := oikadetest.New(t, kitchenHome(true), oikadetest.Options{Start: at("17:59"), Devices: downstairsDevices()})
	until(h, "18:00")
	h.ExpectValue(CuisineSpots.On, true)
	h.ExpectValue(CuisineSpots.Brightness, 30.0)
	h.ExpectValue(CuisineStrip.On, true)
	h.ExpectValue(CuisineStrip.Brightness, 30.0)

	until(h, "23:30")
	h.ExpectValue(CuisineSpots.On, false) // night is first
	h.ExpectValue(HallwayLamp.On, false)
	h.ExpectValue(CuisineStrip.On, true)

	until(h, "23:45")
	h.ExpectValue(CuisineStrip.On, false)
	h.ExpectValue(CuisineSpots.On, false)
}

func TestExample2RankedTheOtherWayTheSpotsStayOnUntilTheKitchenEveningEnds(t *testing.T) {
	h := oikadetest.New(t, kitchenHome(false), oikadetest.Options{Start: at("17:59"), Devices: downstairsDevices()})
	until(h, "23:30")
	h.ExpectValue(CuisineSpots.On, true)
	h.ExpectValue(HallwayLamp.On, false)
	until(h, "23:45")
	h.ExpectValue(CuisineSpots.On, false) // now from night
	h.ExpectValue(CuisineStrip.On, false)
	h.ExpectClaim(CuisineSpots.On, "scene/night/rank/group/downstairs/on", "Normal")
}

// lockUpHome is example 4, with away's own writes: a look in two scenes, the locks' taps held for
// half an hour and the lights' for an hour.
func lockUpHome() *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	downstairs := home.Group("downstairs", HallwayLamp, CuisineSpots, FrontLock)
	lockUp := home.Look("lock-up").Set(FrontLock.Locked.To(true), BackLock.Locked.To(true))
	away := home.Scene("away", oikade.Not(LivingTV.On)).Delay(30*time.Minute).Set(downstairs.On.To(false), lockUp)
	night := home.Scene("night", oikade.Daily("23:30", "06:00")).Set(downstairs.On.To(false), lockUp)
	home.Scenes().
		OverrideFor(time.Hour).
		OverrideFor(30*time.Minute, FrontLock.Locked, BackLock.Locked).
		Rank(away, night)
	return home
}

func TestExample4ALookInTwoScenes(t *testing.T) {
	devices := append(downstairsDevices(), oikadetest.Device{
		Hardware: "living-tv", Room: "living", DeviceType: oikade.OnOffPlugInUnit{}, Capabilities: []string{on},
		Values: map[string]any{on: true},
	})
	h := oikadetest.New(t, lockUpHome(), oikadetest.Options{Start: at("23:00"), Devices: devices})
	h.ExpectValue(FrontLock.Locked, false)

	until(h, "23:30")
	h.ExpectValue(FrontLock.Locked, true)
	h.ExpectValue(BackLock.Locked, true)
	h.ExpectClaim(FrontLock.Locked, "scene/lock-up/in/night/rank/device/front-lock/locked", "Normal")

	// An unlock in the Home app wins for half an hour, and a light turned on for an hour.
	h.Advance(2*time.Hour + 30*time.Minute)
	h.Set(FrontLock.Locked, false)
	h.Set(HallwayLamp.On, true)
	h.Advance(29 * time.Minute)
	h.ExpectValue(FrontLock.Locked, false)
	h.Advance(2 * time.Minute)
	h.ExpectValue(FrontLock.Locked, true)
	h.ExpectValue(HallwayLamp.On, true)
	h.Advance(30 * time.Minute)
	h.ExpectValue(HallwayLamp.On, false)
}

// acHome is example 5: an air conditioner, with a window above a tap.
func acHome() *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	windowOpen := home.Scene("window-open", ChambreWindow.Open).Set(ChambreAC.On.To(false))
	hot := home.Scene("hot", ChambreSensor.Temperature.Above(26), ChambreSensor.Occupied).
		Delay(10*time.Minute).
		Set(ChambreAC.On.To(true), ChambreAC.Mode.To(oikade.ModeCool), ChambreAC.Setpoint.To(22))
	acOff := home.Look("ac-off").Set(ChambreAC.On.To(false))
	home.Scenes().
		Safety(windowOpen).
		OverrideFor(time.Hour).
		OverrideFor(2*time.Hour, ChambreAC.On).
		Limits(ChambreAC.On, oikade.Limits{MinimumOff: 5 * time.Minute}).
		Rank(hot).
		Default(acOff)
	return home
}

func acDevices() []oikadetest.Device {
	setpoint, mode, temperature := string(oikade.Setpoint), string(oikade.Mode), string(oikade.Temperature)
	open, occupied := string(oikade.Open), string(oikade.Occupied)
	return []oikadetest.Device{
		{
			Hardware: "chamber-ac", Room: "chamber", Capabilities: []string{on, setpoint, mode},
			Values: map[string]any{on: false, setpoint: 25.0, mode: string(oikade.ModeHeat)},
		},
		{Hardware: "chamber-window", Room: "chamber", Capabilities: []string{open}, Values: map[string]any{open: false}},
		{
			Hardware: "chamber-sensor", Room: "chamber", Capabilities: []string{occupied, temperature},
			Values: map[string]any{occupied: true, temperature: 24.0},
		},
	}
}

func TestExample5AnAirConditionerWithAWindowAboveATap(t *testing.T) {
	h := oikadetest.New(t, acHome(), oikadetest.Options{Start: at("14:00"), Devices: acDevices()})
	h.ExpectValue(ChambreAC.On, false)

	h.Set(ChambreSensor.Temperature, 27)
	h.Advance(9 * time.Minute)
	h.ExpectValue(ChambreAC.On, false)
	h.Advance(time.Minute)
	h.ExpectValue(ChambreAC.On, true)
	h.ExpectValue(ChambreAC.Mode, oikade.ModeCool)
	h.ExpectValue(ChambreAC.Setpoint, 22.0)

	// The window opens, and shut a minute later, the unit rests for its MinimumOff.
	h.Set(ChambreWindow.Open, true)
	h.ExpectValue(ChambreAC.On, false)
	h.Advance(time.Minute)
	h.Set(ChambreWindow.Open, false)
	h.ExpectValue(ChambreAC.On, false)
	h.Advance(4 * time.Minute)
	h.ExpectValue(ChambreAC.On, true)

	// A tap off beats hot for two hours.
	h.Set(ChambreAC.On, false)
	h.Advance(time.Hour + 59*time.Minute)
	h.ExpectValue(ChambreAC.On, false)
	h.Advance(2 * time.Minute)
	h.ExpectValue(ChambreAC.On, true)

	// hot ends: off, from ac-off, and the mode and setpoint stay.
	h.Set(ChambreSensor.Temperature, 24)
	h.ExpectValue(ChambreAC.On, false)
	h.ExpectValue(ChambreAC.Mode, oikade.ModeCool)
	h.ExpectValue(ChambreAC.Setpoint, 22.0)
}

func TestExample5ATapWhileTheWindowIsOpenWinsOnceItShuts(t *testing.T) {
	h := oikadetest.New(t, acHome(), oikadetest.Options{Start: at("14:00"), Devices: acDevices()})
	h.Set(ChambreWindow.Open, true)
	h.Advance(10 * time.Minute)
	// Written back at once, since window-open is above the override line, but kept.
	h.Set(ChambreAC.On, true)
	h.ExpectValue(ChambreAC.On, false)
	h.Advance(10 * time.Minute)
	h.Set(ChambreWindow.Open, false)
	h.ExpectValue(ChambreAC.On, true)
	h.Advance(2 * time.Hour)
	h.ExpectValue(ChambreAC.On, false)
}

func TestExample7ADimInTheHomeAppAt20(t *testing.T) {
	h := oikadetest.New(t, filmHome(), oikadetest.Options{Start: at("19:00"), Devices: filmDevices()})
	h.ExpectValue(LivingLamp.Brightness, 40.0)
	until(h, "20:00")
	h.Set(LivingLamp.Brightness, 70)

	until(h, "20:30")
	h.Set(LivingTV.On, true)
	h.ExpectValue(LivingShutter.Position, 100.0)
	h.ExpectValue(LivingLamp.Brightness, 70.0)
	h.ExpectValue(LivingLamp.On, true)

	until(h, "21:00")
	h.ExpectValue(LivingLamp.Brightness, 15.0)
}

func TestExample7TurnedOffInTheHomeAppItComesBackOnAt21(t *testing.T) {
	h := oikadetest.New(t, filmHome(), oikadetest.Options{Start: at("19:00"), Devices: filmDevices()})
	until(h, "20:00")
	h.Set(LivingLamp.On, false)
	until(h, "20:59")
	h.ExpectValue(LivingLamp.On, false)
	until(h, "21:00")
	h.ExpectValue(LivingLamp.On, true)
	h.ExpectValue(LivingLamp.Brightness, 40.0)
}

// hallHome is example 8: a lamp someone else turns on, with the night ending a tap on its on when
// untilNext is set.
func hallHome(untilNext bool) *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	downstairs := home.Group("downstairs", HallwayLamp, CuisineSpots, FrontLock)
	night := home.Scene("night", oikade.Daily("23:30", "06:00")).Set(downstairs.On.To(false))
	hallNight := home.Scene("hall-night", oikade.Daily("22:00", "06:00")).Set(HallwayLamp.Brightness.To(20))
	hallDay := home.Look("hall-day").Set(HallwayLamp.Brightness.To(100))
	list := home.Scenes().OverrideFor(time.Hour).Rank(night, hallNight).Default(hallDay)
	if untilNext {
		list.OverrideUntilNext(HallwayLamp.On)
	}
	return home
}

func TestExample8ALampSomeoneElseTurnsOn(t *testing.T) {
	h := oikadetest.New(t, hallHome(false), oikadetest.Options{Start: at("21:59"), Devices: downstairsDevices()})
	h.ExpectValue(HallwayLamp.Brightness, 100.0)
	until(h, "22:00")
	h.ExpectValue(HallwayLamp.Brightness, 20.0)
	h.ExpectValue(HallwayLamp.On, false)

	until(h, "23:10")
	h.Set(HallwayLamp.On, true)
	until(h, "23:30")
	h.ExpectValue(HallwayLamp.On, true) // the tap wins for its hour
	until(h, "00:09")
	h.ExpectValue(HallwayLamp.On, true)
	h.Advance(2 * time.Minute)
	h.ExpectValue(HallwayLamp.On, false)
}

func TestExample8UntilNextTheNightEndsTheTap(t *testing.T) {
	h := oikadetest.New(t, hallHome(true), oikadetest.Options{Start: at("21:59"), Devices: downstairsDevices()})
	until(h, "23:10")
	h.Set(HallwayLamp.On, true)
	until(h, "23:29")
	h.ExpectValue(HallwayLamp.On, true)
	until(h, "23:30")
	h.ExpectValue(HallwayLamp.On, false)
}

// windowOpenedHome keeps the air conditioner off once the window has opened, until someone comes in
// or the TV turning on releases it.
func windowOpenedHome() *oikade.Home {
	home := oikade.NewHome(oikade.Options{})
	opened := home.Scene("window-opened", ChambreWindow.Open).
		LatchUntil(ChambreSensor.Occupied).
		Set(ChambreAC.On.To(false))
	home.Scenes().Rank(opened).Default(home.Look("ac-on").Set(ChambreAC.On.To(true)))
	home.Flow("reset", func(r *oikade.FlowRun) { r.Release("scene/window-opened") }).When(LivingTV.On.Becomes(true))
	return home
}

func TestALatchedSceneAppliesUntilItsConditionOrARelease(t *testing.T) {
	devices := append(acDevices(), oikadetest.Device{
		Hardware: "living-tv", Room: "living", DeviceType: oikade.OnOffPlugInUnit{}, Capabilities: []string{on},
		Values: map[string]any{on: false},
	})
	devices[2].Values[string(oikade.Occupied)] = false
	h := oikadetest.New(t, windowOpenedHome(), oikadetest.Options{Start: at("14:00"), Devices: devices})
	h.ExpectValue(ChambreAC.On, true)

	h.Set(ChambreWindow.Open, true)
	h.ExpectValue(ChambreAC.On, false)
	h.Set(ChambreWindow.Open, false)
	h.Advance(time.Hour)
	h.ExpectValue(ChambreAC.On, false)
	h.Set(ChambreSensor.Occupied, true)
	h.ExpectValue(ChambreAC.On, true)

	h.Set(ChambreSensor.Occupied, false)
	h.Set(ChambreWindow.Open, true)
	h.Set(ChambreWindow.Open, false)
	h.ExpectValue(ChambreAC.On, false)
	h.Set(LivingTV.On, true)
	h.ExpectValue(ChambreAC.On, true)
}

// A room's write in the list skips a device a group's decision sets: the lamp keeps its group's
// brightness while the film dims the rest of the living room.
func TestARoomsWriteSkipsADeviceAGroupDecides(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	lamps := home.Group("reading-lamps", LivingLamp)
	home.Decide(lamps.Brightness).Default(70)
	living := home.Room(Living, oikade.Lights)
	home.Scenes().Rank(home.Scene("film", LivingTV.On).Set(living.Brightness.To(15)))
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("21:00"), Devices: filmDevices()})
	h.Set(LivingTV.On, true)
	h.ExpectValue(LivingSpot.Brightness, 15.0)
	h.ExpectValue(LivingLamp.Brightness, 70.0)
}

// outingHome is example 3: a scene inside a scene, with its own condition, in Greenwich, where the
// sun sets at about 16:10 in January.
func outingHome() *oikade.Home {
	home := oikade.NewHome(oikade.Options{Location: oikade.NewLocation(51.48, 0)})
	living, garden := home.Room(Living, oikade.Lights), home.Room(Garden, oikade.Lights)
	downstairs := home.Group("downstairs", HallwayLamp, CuisineSpots, FrontLock)
	sensors := home.Group("sensors", LivingMotion, ChambreSensor)
	lockUp := home.Look("lock-up").Set(FrontLock.Locked.To(true), BackLock.Locked.To(true))
	porchAfterDark := home.Scene("porch-after-dark", oikade.Daily(oikade.Sunset(0), oikade.Clock("23:00"))).
		Set(Porch.On.To(true))
	away := home.Scene("away", oikade.Not(sensors.Occupied.Any())).
		Delay(30*time.Minute).
		Set(porchAfterDark, garden.On.To(false), downstairs.On.To(false), living.On.To(false), lockUp)
	gardenOff := home.Look("garden-off").Set(garden.On.To(false))
	home.Scenes().OverrideFor(time.Hour).Rank(away, gardenOff)
	return home
}

// outingDevices are someone at home in the living room, the lights on and the doors unlocked.
func outingDevices() []oikadetest.Device {
	occupied, brightness, locked := string(oikade.Occupied), string(oikade.Brightness), string(oikade.Locked)
	light := func(name, room string, isOn bool) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: room, DeviceType: oikade.DimmableLight{}, Capabilities: []string{on, brightness},
			Values: map[string]any{on: isOn, brightness: 100.0},
		}
	}
	sensor := func(name, room string, isOccupied bool) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: room, Capabilities: []string{occupied}, Values: map[string]any{occupied: isOccupied},
		}
	}
	lock := func(name, room string) oikadetest.Device {
		return oikadetest.Device{
			Hardware: name, Room: room, Capabilities: []string{locked}, Values: map[string]any{locked: false},
		}
	}
	return []oikadetest.Device{
		light("porch", "garden", false), light("garden-spots", "garden", true), light("living-lamp", "living", true),
		light("hallway-lamp", "hallway", true), light("cuisine-spots", "cuisine", true),
		sensor("living-motion", "living", true), sensor("chamber-sensor", "chamber", false),
		lock("front-lock", "hallway"), lock("back-lock", "cuisine"),
	}
}

func TestExample3ASceneInsideAScene(t *testing.T) {
	h := oikadetest.New(t, outingHome(), oikadetest.Options{Start: at("19:00"), Devices: outingDevices()})
	until(h, "19:30")
	h.Set(LivingMotion.Occupied, false)
	h.Advance(29 * time.Minute)
	h.ExpectValue(Porch.On, false)
	h.ExpectValue(FrontLock.Locked, false)

	// After the Delay, away applies, and porch-after-dark, first in it, sets the porch.
	until(h, "20:00")
	h.ExpectValue(Porch.On, true)
	h.ExpectValue(GardenSpots.On, false)
	h.ExpectValue(LivingLamp.On, false)
	h.ExpectValue(HallwayLamp.On, false)
	h.ExpectValue(CuisineSpots.On, false)
	h.ExpectValue(FrontLock.Locked, true)
	h.ExpectValue(BackLock.Locked, true)
	h.ExpectClaim(Porch.On, "scene/porch-after-dark/in/away/rank/device/porch/on", "Normal")

	// At 23:00 porch-after-dark stops, and the porch's next part in away is the garden's.
	until(h, "23:00")
	h.ExpectValue(Porch.On, false)
	h.ExpectClaim(Porch.On, "scene/away/rank/room/garden/on", "Normal")
}

func TestExample3SomeoneComesHomeAt21(t *testing.T) {
	h := oikadetest.New(t, outingHome(), oikadetest.Options{Start: at("19:30"), Devices: outingDevices()})
	h.Set(LivingMotion.Occupied, false)
	until(h, "20:00")
	h.ExpectValue(Porch.On, true)
	until(h, "21:00")
	h.Set(LivingMotion.Occupied, true)
	h.ExpectValue(Porch.On, false) // from garden-off
	h.ExpectClaim(Porch.On, "scene/garden-off/rank/room/garden/on", "Normal")
}

func TestExample3SomeonesHomeAt20(t *testing.T) {
	h := oikadetest.New(t, outingHome(), oikadetest.Options{Start: at("19:00"), Devices: outingDevices()})
	until(h, "20:00")
	h.ExpectValue(Porch.On, false) // porch-after-dark is only in away
}

// An inner scene's Linger ends when the scene it's in stops.
func TestAnInnerLingerEndsWithTheOuterScene(t *testing.T) {
	home := oikade.NewHome(oikade.Options{})
	sensors := home.Group("sensors", LivingMotion, ChambreSensor)
	tv := home.Scene("tv-on", LivingTV.On).Linger(10 * time.Minute).Set(LivingLamp.On.To(true))
	away := home.Scene("away", oikade.Not(sensors.Occupied.Any())).Set(tv)
	home.Scenes().Rank(away).Default(home.Look("lamp-off").Set(LivingLamp.On.To(false)))
	devices := append(outingDevices(), oikadetest.Device{
		Hardware: "living-tv", Room: "living", DeviceType: oikade.OnOffPlugInUnit{}, Capabilities: []string{on},
		Values: map[string]any{on: false},
	})
	h := oikadetest.New(t, home, oikadetest.Options{Start: at("19:00"), Devices: devices})
	h.ExpectValue(LivingLamp.On, false)
	h.Set(LivingMotion.Occupied, false)
	h.Set(LivingTV.On, true)
	h.ExpectValue(LivingLamp.On, true)
	h.Set(LivingTV.On, false)
	h.Advance(2 * time.Minute)
	h.ExpectValue(LivingLamp.On, true) // tv-on lingers
	h.Set(LivingMotion.Occupied, true)
	h.ExpectValue(LivingLamp.On, false)
}
