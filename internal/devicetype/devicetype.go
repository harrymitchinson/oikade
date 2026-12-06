// Package devicetype says what a device is, in Matter's names, such as a light, a plug, a wall
// switch, a thermostat or a sensor. Only a device that's on or off can be more than one thing, so
// that's the type you or its driver can choose, and the rest follow from its capabilities. Of gives
// the answer the Matter bridge and oikade list devices read.
package devicetype

import (
	"slices"
	"strings"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
)

// Type is a Matter device type's name.
type Type string

// The device types of a device that's on or off, which you or its driver choose between. They're
// the plugin contract's, so a plugin can report any of them.
const (
	OnOffLight                 Type = contract.OnOffLight
	DimmableLight              Type = contract.DimmableLight
	OnOffPlugInUnit            Type = contract.OnOffPlugInUnit
	DimmablePlugInUnit         Type = contract.DimmablePlugInUnit
	MountedOnOffControl        Type = contract.MountedOnOffControl
	MountedDimmableLoadControl Type = contract.MountedDimmableLoadControl
	ColorTemperatureLight      Type = contract.ColorTemperatureLight
	ExtendedColorLight         Type = contract.ExtendedColorLight
)

// The device types that follow from a sensor's or a lock's capabilities.
const (
	OccupancySensor   Type = "OccupancySensor"
	ContactSensor     Type = "ContactSensor"
	TemperatureSensor Type = "TemperatureSensor"
	HumiditySensor    Type = "HumiditySensor"
	LightSensor       Type = "LightSensor"
	DoorLock          Type = "DoorLock"
	WindowCovering    Type = "WindowCovering"
)

// Thermostat is a heater or thermostat: a device with a setpoint. Its on is the heater's, so it isn't
// also a light or a plug, and its temperature is what it heats to, so it isn't a Temperature Sensor.
const Thermostat Type = "Thermostat"

// RoomAirConditioner is an air conditioner or heat pump: a device with a setpoint, a mode and an on,
// which Matter's Room Air Conditioner needs. Its on and temperature are its own, as a Thermostat's
// are. One with no on is a Thermostat.
const RoomAirConditioner Type = "RoomAirConditioner"

// has are the capabilities a device of each type always has.
var has = map[Type][]string{
	OnOffLight: {capability.On}, DimmableLight: {capability.On, capability.Brightness},
	ColorTemperatureLight: {capability.On, capability.Brightness, capability.ColorTemperature},
	ExtendedColorLight:    {capability.On, capability.Brightness, capability.ColorTemperature, capability.Hue, capability.Saturation},
	OnOffPlugInUnit:       {capability.On}, DimmablePlugInUnit: {capability.On, capability.Brightness},
	MountedOnOffControl: {capability.On}, MountedDimmableLoadControl: {capability.On, capability.Brightness},
	OccupancySensor: {capability.Occupied}, ContactSensor: {capability.Open},
	TemperatureSensor: {capability.Temperature}, HumiditySensor: {capability.Humidity},
	LightSensor: {capability.Illuminance}, DoorLock: {capability.Locked}, WindowCovering: {capability.Position}, Thermostat: {capability.Setpoint},
	RoomAirConditioner: {capability.On, capability.Setpoint, capability.Mode},
}

// Has are the capabilities a device of type t always has, which its Go type has a field for.
func Has(t Type) []string { return slices.Clone(has[t]) }

// OnOff are the types a device that's on or off can be, in the order an error lists them.
var OnOff = []Type{
	OnOffLight, DimmableLight, OnOffPlugInUnit, DimmablePlugInUnit, MountedOnOffControl, MountedDimmableLoadControl,
	ColorTemperatureLight, ExtendedColorLight,
}

// fallback is the type a device of each is instead when it lacks a capability the type needs: a
// colour light without its colours is the light it can be, and a dimmable type with no brightness
// its on/off sibling.
var fallback = map[Type]Type{
	ExtendedColorLight:         ColorTemperatureLight,
	ColorTemperatureLight:      DimmableLight,
	DimmableLight:              OnOffLight,
	DimmablePlugInUnit:         OnOffPlugInUnit,
	MountedDimmableLoadControl: MountedOnOffControl,
}

// followed are the types that follow from a capability, in the order the Matter bridge adds them.
var followed = []struct {
	capability string
	typ        Type
}{
	{capability.Locked, DoorLock},
	{capability.Position, WindowCovering},
	{capability.Occupied, OccupancySensor},
	{capability.Open, ContactSensor},
	{capability.Temperature, TemperatureSensor},
	{capability.Humidity, HumiditySensor},
	{capability.Illuminance, LightSensor},
}

// Join lists types, comma-separated.
func Join(types []Type) string {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = string(t)
	}
	return strings.Join(names, ", ")
}

// Any reports whether have has one of want. No want means anything does.
func Any(have, want []Type) bool {
	return len(want) == 0 || slices.ContainsFunc(have, func(t Type) bool { return slices.Contains(want, t) })
}

// All are every type there is.
var All = append(slices.Clone(OnOff), DoorLock, WindowCovering, OccupancySensor, ContactSensor, TemperatureSensor,
	HumiditySensor, LightSensor, Thermostat, RoomAirConditioner)

// Rooms are the types a room rule can be limited to: the on/off types, Thermostat and
// RoomAirConditioner.
var Rooms = append(slices.Clone(OnOff), Thermostat, RoomAirConditioner)

// ForRooms says a room rule can be limited to t.
func ForRooms(t Type) bool { return slices.Contains(Rooms, t) }

// Choosable says t is one you or a driver can choose for a device that's on or off.
func Choosable(t Type) bool { return slices.Contains(OnOff, t) }

// Dimmable says t dims, so it needs a brightness.
func Dimmable(t Type) bool { return slices.Contains(has[t], capability.Brightness) && Choosable(t) }

func Light(t Type) bool {
	return t == OnOffLight || t == DimmableLight || t == ColorTemperatureLight || t == ExtendedColorLight
}

// Lacks are the capabilities a device of type t always has that capabilities doesn't.
func Lacks(t Type, capabilities []string) []string {
	var out []string
	for _, c := range has[t] {
		if !slices.Contains(capabilities, c) {
			out = append(out, c)
		}
	}
	return out
}

// OnOffOf is the type of a device that's on or off: yours, else its driver's, else a dimmable light
// with a brightness and a plug without, since a bare relay could be driving anything. A type on a
// device without a capability it needs falls back: a colour light to the light it can be, and a
// dimmable type to its on/off sibling, as there's nothing to dim. It's empty for a device that isn't
// on or off, and for a thermostat or an air conditioner, whose on is its own.
func OnOffOf(yours, drivers Type, capabilities []string) Type {
	if !slices.Contains(capabilities, capability.On) || slices.Contains(capabilities, capability.Setpoint) {
		return ""
	}
	brightness := slices.Contains(capabilities, capability.Brightness)
	t := yours
	if !Choosable(t) {
		t = drivers
	}
	if !Choosable(t) {
		t = OnOffPlugInUnit
		if brightness {
			t = DimmableLight
		}
	}
	for len(Lacks(t, capabilities)) > 0 && fallback[t] != "" {
		t = fallback[t]
	}
	return t
}

// ClimateOf is what a device with a setpoint is: a RoomAirConditioner with a mode and an on, else a
// Thermostat. It's empty for a device with no setpoint.
func ClimateOf(capabilities []string) Type {
	has := func(c string) bool { return slices.Contains(capabilities, c) }
	switch {
	case !has(capability.Setpoint):
		return ""
	case has(capability.Mode) && has(capability.On):
		return RoomAirConditioner
	}
	return Thermostat
}

// Of is a device's device types: its on/off type, Thermostat or RoomAirConditioner, then any that
// follow from its other capabilities. A battery adds none: Matter shows a power source on the
// device, not as what it is.
func Of(yours, drivers Type, capabilities []string) []Type {
	var out []Type
	climate := ClimateOf(capabilities)
	thermostat := climate != ""
	if thermostat {
		out = append(out, climate)
	} else if t := OnOffOf(yours, drivers, capabilities); t != "" {
		out = append(out, t)
	}
	for _, s := range followed {
		if thermostat && s.capability == capability.Temperature {
			continue
		}
		if slices.Contains(capabilities, s.capability) {
			out = append(out, s.typ)
		}
	}
	return out
}
