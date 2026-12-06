package oikade

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/ident"
	"oikade.dev/sdk/plugin"
)

// declaring gives a test the program's declarations to itself, and puts back what was there.
func declaring(t *testing.T) {
	t.Helper()
	declared.mu.Lock()
	devices, rooms, mistakes := declared.devices, declared.rooms, declared.mistakes
	declared.devices, declared.rooms, declared.mistakes = nil, nil, nil
	declared.mu.Unlock()
	t.Cleanup(func() {
		declared.mu.Lock()
		defer declared.mu.Unlock()
		declared.devices, declared.rooms, declared.mistakes = devices, rooms, mistakes
	})
}

// sensor is a device with capabilities beyond its type's.
type sensor = struct {
	OccupancySensor
	Temperature, Battery Number
}

func TestADeviceHasItsHardwareInEveryCapability(t *testing.T) {
	declaring(t)
	cuisine := Room("cuisine")
	capteur := Device[sensor]("hue/0x1", cuisine)
	plafond := Device[DimmableLight]("hue/0x2", cuisine, Label("Plafond"))
	prise := Device[OnOffPlugInUnit]("hue/0x3")

	if capteur.Key != "hue/0x1" {
		t.Errorf("its key is %q", capteur.Key)
	}
	if capteur.Occupied.Capability != Occupied || capteur.Temperature.Capability != Temperature ||
		capteur.Battery != (Number{Device: "hue/0x1", Capability: Battery}) {
		t.Errorf("got %+v", capteur)
	}
	if plafond.On != (Bool{Device: "hue/0x2", Capability: On}) ||
		plafond.Brightness != (Number{Device: "hue/0x2", Capability: Brightness}) {
		t.Errorf("got %+v", plafond)
	}

	// The room has the devices placed in it, and is a group of them.
	members := cuisine.g.members
	if len(members) != 2 || members[0].name != "hue/0x1" || members[1].name != "hue/0x2" {
		t.Fatalf("the room has %+v", members)
	}
	if !slices.Equal(members[0].capabilities, []string{"battery", "occupied", "temperature"}) {
		t.Errorf("the sensor has %v in the room", members[0].capabilities)
	}
	if Room("cuisine").Occupied != cuisine.Occupied {
		t.Error("a room made twice is two rooms")
	}
	if ref := cuisine.Occupied.String(); ref != "room/cuisine/occupied" {
		t.Errorf("the room's occupied is %s", ref)
	}

	h := decide(func(h *Home) {
		h.Plugin("hue", aPlugin)
		h.Group("lamps", plafond, prise)
		h.Decide(plafond.On).Case("someone-in", true, cuisine.Occupied.Any()).Default(false)
	})
	if _, _, err := h.compile(); err != nil {
		t.Fatal(err)
	}
	want := []wire.DeviceDeclaration{
		{
			Hardware: "hue/0x1", Room: "cuisine", DeviceType: devicetype.OccupancySensor,
			Capabilities: []string{"battery", "occupied", "temperature"},
		},
		{
			Hardware: "hue/0x2", Room: "cuisine", DeviceType: devicetype.DimmableLight,
			Capabilities: []string{"brightness", "on"}, Label: "Plafond",
		},
		{Hardware: "hue/0x3", DeviceType: devicetype.OnOffPlugInUnit, Capabilities: []string{"on"}},
	}
	g, _ := json.Marshal(h.manifest().Inventory)
	if w, _ := json.Marshal(want); string(g) != string(w) {
		t.Errorf("got %s, want %s", g, w)
	}
	if r := wire.Declarations(want); r[0].Driver != "plugin/hue" || r[0].ID != "0x1" || r[0].Hardware != "hue/0x1" {
		t.Errorf("the registry gets %+v", r[0])
	}
}

func TestHomeRoomIsTheRoomOrSomeKindsOfIt(t *testing.T) {
	declaring(t)
	salon := Room("salon")
	h := NewHome(Options{})
	if h.Room(salon).On != salon.On || h.Room(salon, Everything).On != salon.On {
		t.Error("the whole room isn't the room")
	}
	got := h.Room(salon, Lights)
	want := lights
	if g := got.On.g; g == salon.On.g || g.room != "salon" || !slices.Equal(g.types, want) {
		t.Errorf("the lights are %+v", got.On.g)
	}
	if h.Room(salon, Lights).On != got.On {
		t.Error("the lights made twice are two groups")
	}
}

func TestDevicesAreChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		add  func(*Home)
		want string
	}{
		"no hardware":   {func(*Home) { Device[OnOffLight]("") }, "it needs its hardware"},
		"escaped wrong": {func(*Home) { Device[OnOffLight]("relays/io://1/2") }, `is relays/io:%2F%2F1%2F2`},
		"no ID":         {func(*Home) { Device[OnOffLight]("relays/") }, "has no ID"},
		"no plugin":     {func(*Home) { Device[OnOffLight]("hue/0x1") }, "plugin hue's, which this home doesn't import"},
		"twice": {
			func(*Home) { Device[OnOffLight]("relays/a"); Device[OnOffPlugInUnit]("relays/a") }, "declared twice",
		},
		"not a capability": {func(*Home) {
			Device[struct {
				OnOffLight
				Note string
			}]("relays/a")
		}, "its field Note isn't a capability"},
		"misnamed": {func(*Home) {
			Device[struct {
				OnOffLight
				Warmth Number
			}]("relays/a")
		}, "its field Warmth isn't named as a capability is"},
		"of the wrong kind": {func(*Home) {
			Device[struct {
				OnOffLight
				Temperature Bool
			}]("relays/a")
		},
			"its field Temperature is an oikade.Bool, and temperature is an oikade.Number"},
		"two rooms":   {func(*Home) { Device[OnOffLight]("relays/a", Room("a"), Room("b")) }, "it's placed in a and b"},
		"no room":     {func(*Home) { Device[OnOffLight]("relays/a", RoomGroup{}) }, "isn't one from oikade.Room"},
		"empty label": {func(*Home) { Device[OnOffLight]("relays/a", Label(" ")) }, "its Label is empty"},
		"a label on two lines": {
			func(*Home) { Device[OnOffLight]("relays/a", Label("Clim\nsalon")) }, "has a control character",
		},
		"by pointer": {
			func(*Home) { Device[struct{ *OnOffLight }]("relays/a") }, "it embeds OnOffLight by pointer or interface",
		},
		"a nil kind": {func(h *Home) { h.Room(Room("salon"), Kinds(nil)) }, "oikade.Kinds has a nil device type"},
		"a colour's part as a number": {func(*Home) {
			Device[struct {
				DimmableLight
				Hue Number
			}]("relays/a")
		}, "its field Hue is part of a light's Color: give it an oikade.Color"},
		"a colour on a white light": {func(h *Home) {
			lamp := Device[ColorTemperatureLight]("relays/a")
			h.Decide(lamp.Color).Case("party", HS(300, 80), lamp.On).Default(White(4000))
		}, "relays/a is a ColorTemperatureLight, which shows whites, not HS(300, 80)"},
		"a bad room": {func(*Home) { Device[OnOffLight]("relays/a", Room("Le Salon")) }, `"Le Salon" isn't a room name`},
		"not a struct": {func(*Home) { Device[DeviceType]("relays/a") },
			"its type, oikade.DeviceType, isn't a device type"},
		"a plugin named as the simulator": {func(h *Home) { h.Plugin(ident.Simulator, aPlugin) },
			"plugin simulator: simulator is simulated hardware's"},
	} {
		t.Run(name, func(t *testing.T) {
			declaring(t)
			h := decide(func(h *Home) { h.Plugin("relays", aPlugin); tc.add(h) })
			if _, _, err := h.compile(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// Simulated hardware is no plugin's, so it needs no import.
func TestSimulatedHardwareNeedsNoPlugin(t *testing.T) {
	declaring(t)
	Device[OnOffLight]("simulator/porch-light")
	if _, _, err := decide(func(*Home) {}).compile(); err != nil {
		t.Error(err)
	}
}

type extras struct{ Temperature Number }

func TestADeviceCanEmbedAStructThatIsntExported(t *testing.T) {
	declaring(t)
	lamp := Device[struct {
		OnOffLight
		extras
	}]("relays/a")
	if lamp.Temperature != (Number{Device: "relays/a", Capability: Temperature}) {
		t.Errorf("got %+v", lamp)
	}
	h := decide(func(h *Home) { h.Plugin("relays", aPlugin); h.Group("warm", lamp) })
	if _, _, err := h.compile(); err != nil {
		t.Fatal(err)
	}
	if got := h.groups[0].members[0].capabilities; !slices.Equal(got, []string{"on", "temperature"}) {
		t.Errorf("in a group, it has %v", got)
	}
}

// Each device type is one of devicetype's, under its name, and every one there has one.
func TestEveryDeviceTypeIsInGo(t *testing.T) {
	types := []DeviceType{
		ColorTemperatureLight{}, ExtendedColorLight{},
		OnOffLight{}, DimmableLight{}, OnOffPlugInUnit{}, DimmablePlugInUnit{}, MountedOnOffControl{},
		MountedDimmableLoadControl{}, OccupancySensor{}, ContactSensor{}, TemperatureSensor{}, HumiditySensor{},
		LightSensor{}, DoorLock{}, WindowCovering{}, Thermostat{}, RoomAirConditioner{},
	}
	got := make([]devicetype.Type, 0, len(types))
	for _, typ := range types {
		if name := reflect.TypeOf(typ).Name(); name != string(typ.deviceType()) {
			t.Errorf("oikade.%s is a %s", name, typ.deviceType())
		}
		var fields []string
		for field := range reflect.TypeOf(typ).Fields() {
			if c, err := capabilityOfField(field); err == nil {
				fields = append(fields, c)
			}
		}
		// A colour light's Color is its colour's parts.
		has := slices.DeleteFunc(devicetype.Has(typ.deviceType()), func(c string) bool { return capability.PartOf(c) != "" })
		if len(has) < len(devicetype.Has(typ.deviceType())) {
			has = append(has, capability.Color)
		}
		if !slices.Equal(slices.Sorted(slices.Values(fields)), slices.Sorted(slices.Values(has))) {
			t.Errorf("oikade.%s has %v, and devicetype says %v", typ.deviceType(), fields, has)
		}
		got = append(got, typ.deviceType())
	}
	all := slices.Clone(devicetype.All)
	slices.Sort(all)
	slices.Sort(got)
	if !slices.Equal(got, all) {
		t.Errorf("Go has %v, and devicetype %v", got, all)
	}
}

var aPlugin = func(plugin.Environment, []contract.DeclaredDevice) (plugin.Handler, error) { return nil, nil }

// lights are the types of Lights.
var lights = []devicetype.Type{
	devicetype.OnOffLight, devicetype.DimmableLight, devicetype.ColorTemperatureLight, devicetype.ExtendedColorLight,
}
