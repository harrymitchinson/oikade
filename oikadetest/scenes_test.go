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
	Living, Hallway, Cuisine, Chambre = oikade.Room("living"), oikade.Room("hallway"), oikade.Room("cuisine"),
		oikade.Room("chambre")

	LivingLamp    = oikade.Device[oikade.DimmableLight]("living-lamp", Living)
	LivingSpot    = oikade.Device[oikade.DimmableLight]("living-spot", Living)
	LivingTV      = oikade.Device[oikade.OnOffPlugInUnit]("living-tv", Living) // the TV's plug
	LivingShutter = oikade.Device[oikade.WindowCovering]("living-shutter", Living)
	HallwayLamp   = oikade.Device[oikade.DimmableLight]("hallway-lamp", Hallway)
	FrontLock     = oikade.Device[oikade.DoorLock]("front-lock", Hallway)
	BackLock      = oikade.Device[oikade.DoorLock]("back-lock", Cuisine)
	CuisineSpots  = oikade.Device[oikade.DimmableLight]("cuisine-spots", Cuisine)
	CuisineStrip  = oikade.Device[oikade.DimmableLight]("cuisine-strip", Cuisine)
	ChambreAC     = oikade.Device[oikade.RoomAirConditioner]("chambre-ac", Chambre)
	ChambreWindow = oikade.Device[oikade.ContactSensor]("chambre-window", Chambre)
	ChambreSensor = oikade.Device[struct {
		oikade.OccupancySensor
		Temperature oikade.Number
	}]("chambre-sensor", Chambre)
)

// at is a time on the day the examples run, in UTC.
func at(hhmm string) time.Time {
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		panic(err)
	}
	return time.Date(2030, time.January, 7, t.Hour(), t.Minute(), 0, 0, time.UTC)
}

// until moves the home's clock on to hhmm.
func until(h *oikadetest.Home, hhmm string) {
	h.Advance(at(hhmm).Sub(h.Now()))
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
			Name: name, Room: "living", DeviceType: oikade.DimmableLight{}, Capabilities: []string{on, brightness},
			Values: map[string]any{on: false, brightness: 100.0},
		}
	}
	return []oikadetest.Device{
		light("living-lamp"), light("living-spot"),
		{
			Name: "living-tv", Room: "living", DeviceType: oikade.OnOffPlugInUnit{}, Capabilities: []string{on},
			Values: map[string]any{on: false},
		},
		{Name: "living-shutter", Room: "living", Capabilities: []string{position}, Values: map[string]any{position: 0.0}},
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
