package devicetype

import (
	"slices"
	"testing"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
)

func TestOf(t *testing.T) {
	on, dim := []string{capability.On}, []string{capability.On, capability.Brightness}
	white := []string{capability.On, capability.Brightness, capability.ColorTemperature}
	colour := []string{capability.On, capability.Brightness, capability.ColorTemperature, capability.Hue, capability.Saturation}
	for name, tc := range map[string]struct {
		yours, drivers Type
		caps           []string
		want           []Type
	}{
		"on alone is a plug":               {"", "", on, []Type{OnOffPlugInUnit}},
		"with a brightness a light":        {"", "", dim, []Type{DimmableLight}},
		"the driver's beats the default":   {"", OnOffLight, on, []Type{OnOffLight}},
		"yours beats the driver's":         {MountedOnOffControl, OnOffLight, on, []Type{MountedOnOffControl}},
		"an unknown driver's is ignored":   {"", "Toaster", on, []Type{OnOffPlugInUnit}},
		"nothing to dim drops dimmable":    {DimmablePlugInUnit, "", on, []Type{OnOffPlugInUnit}},
		"yours can leave dimming out":      {OnOffLight, "", dim, []Type{OnOffLight}},
		"sensors follow capabilities":      {"", "", []string{capability.Temperature, capability.Occupied, capability.Battery}, []Type{OccupancySensor, TemperatureSensor}},
		"a type means nothing without on":  {OnOffLight, OnOffLight, []string{capability.Open}, []Type{ContactSensor}},
		"a switch with a sensor is both":   {"", "", []string{capability.On, capability.Humidity}, []Type{OnOffPlugInUnit, HumiditySensor}},
		"battery alone is no device type":  {"", "", []string{capability.Battery}, nil},
		"a light level is a light sensor":  {"", "", []string{capability.Occupied, capability.Illuminance}, []Type{OccupancySensor, LightSensor}},
		"a dimmable wall control":          {MountedDimmableLoadControl, "", dim, []Type{MountedDimmableLoadControl}},
		"a light without brightness is on": {"", DimmableLight, on, []Type{OnOffLight}},
		"a setpoint is a thermostat":       {"", "", []string{capability.On, capability.Setpoint, capability.Temperature}, []Type{Thermostat}},
		"a thermostat's on is its own":     {OnOffLight, OnOffPlugInUnit, []string{capability.On, capability.Setpoint}, []Type{Thermostat}},
		"a thermostat keeps other sensors": {"", "", []string{capability.Setpoint, capability.Humidity}, []Type{Thermostat, HumiditySensor}},
		"a setpoint and a mode are an air conditioner": {OnOffPlugInUnit, "", []string{capability.On, capability.Mode, capability.Setpoint, capability.Temperature},
			[]Type{RoomAirConditioner}},
		"a mode alone is no air conditioner": {"", "", []string{capability.On, capability.Mode}, []Type{OnOffPlugInUnit}},
		"an air conditioner needs an on":     {"", "", []string{capability.Mode, capability.Setpoint}, []Type{Thermostat}},
		"a lock":                             {"", "", []string{capability.Locked, capability.Battery}, []Type{DoorLock}},
		"a colour light":                     {"", ExtendedColorLight, colour, []Type{ExtendedColorLight}},
		"a colour light with only white":     {"", ExtendedColorLight, white, []Type{ColorTemperatureLight}},
		"a white light without its white":    {ColorTemperatureLight, "", dim, []Type{DimmableLight}},
		"a colour light without brightness":  {"", ExtendedColorLight, append([]string{capability.On}, colour[2:]...), []Type{OnOffLight}},
		"a colour light without white":       {"", ExtendedColorLight, []string{capability.On, capability.Brightness, capability.Hue, capability.Saturation}, []Type{DimmableLight}},
		"yours stays dimmable with colour":   {DimmableLight, ExtendedColorLight, colour, []Type{DimmableLight}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Of(tc.yours, tc.drivers, tc.caps); !slices.Equal(got, tc.want) {
				t.Errorf("Of(%q, %q, %v) = %v, want %v", tc.yours, tc.drivers, tc.caps, got, tc.want)
			}
		})
	}
}

func TestChoosable(t *testing.T) {
	for _, typ := range OnOff {
		if !Choosable(typ) {
			t.Errorf("%s isn't choosable", typ)
		}
		if next, ok := fallback[typ]; ok && (!Choosable(next) || len(Lacks(next, Has(typ))) > 0 || len(Has(next)) >= len(Has(typ))) {
			t.Errorf("%s falls back to %s", typ, next)
		}
	}
	for _, typ := range []Type{"", OccupancySensor, "onofflight"} {
		if Choosable(typ) {
			t.Errorf("%q is choosable", typ)
		}
	}
}

// The contract's device types are the ones you can choose, so a plugin can report any of them.
func TestTheContractHasTheChoosableTypes(t *testing.T) {
	ours := make([]string, 0, len(OnOff))
	for _, typ := range OnOff {
		ours = append(ours, string(typ))
	}
	if got := contract.DeviceTypes(); !slices.Equal(got, ours) {
		t.Errorf("the contract has %v, want %v", got, ours)
	}
}
