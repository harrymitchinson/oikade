// Package capability is the registry of protocol-neutral capabilities. Drivers translate to and
// from these; Matter, metrics and rules only ever see them.
//
// # Naming a capability
//
// A capability is named for the person writing a rule, not for a protocol:
//
//   - What a person would say: "is the porch occupied", not "occupancy-detected".
//   - One word if it can be, in kebab case if it can't (link-quality). No protocol, vendor or
//     domain prefix, because any driver reports it: not zigbee.link-quality or sensor.temperature.
//   - What the device is, a light or an outlet, isn't in the name: one on serves both.
//   - A bool is true in the state its name says: open is true while the door is open, whatever
//     Zigbee2MQTT's contact or Matter's Boolean State say. Inverting is the mapping's job.
//   - Units are the ones a person writes: degrees Celsius and percent, never a protocol's scale
//     such as 0-254.
//   - A choice of a few things is names, as a person says them (dry, fan), not a protocol's
//     numbers. Off isn't one of them when the device has an on: it's On false.
//
// Each name is a judgement call, so a new one is checked against these and the existing names.
// contract/v1 holds the names, package oikade gives them to homes as typed constants, and Spec.Matter
// says what the Matter bridge shows each one as. docs/capabilities.md is generated from here.
package capability

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"oikade.dev/contract/v1"
)

// The capabilities. contract/v1 holds their names.
const (
	// On is whether a light, switch or outlet is on.
	On = contract.On
	// Brightness is a light's brightness in percent (0-100). It doesn't turn the light on or off:
	// drivers report On separately.
	Brightness = contract.Brightness
	// Temperature is in degrees Celsius.
	Temperature = contract.Temperature
	// Humidity is relative humidity in percent.
	Humidity = contract.Humidity
	// Open is true while a door or window is open. Zigbee2MQTT's "contact" and Matter's Boolean
	// State are both true while it's shut.
	Open = contract.Open
	// Occupied is true while motion or presence is detected.
	Occupied = contract.Occupied
	// Battery is a battery's charge in percent.
	Battery = contract.Battery
	// LinkQuality is a radio link's quality, from 0 to 255.
	LinkQuality = contract.LinkQuality
	// Setpoint is the temperature a heater or thermostat aims for, in degrees Celsius. It doesn't
	// turn the device on or off: On does.
	Setpoint = contract.Setpoint
	// Locked is true while a lock's bolt is fully thrown. A bolt partway, or jammed, isn't locked.
	Locked = contract.Locked
	// Position is how far closed a blind, shade or shutter is, in percent: 0 is fully open and 100
	// fully closed, as in Matter. A driver whose platform is the other way round, as Zigbee2MQTT's
	// is, inverts it.
	Position = contract.Position
	// Mode is what an air conditioner or heat pump does while it's on: one of ModeNames. It's kept
	// while the device is off: On turns it on and off.
	Mode = contract.Mode
	// Illuminance is the light level in lux.
	Illuminance = contract.Illuminance
	// ColorTemperature is the white a light shows, in kelvin. A light showing a colour has none.
	ColorTemperature = contract.ColorTemperature
	// Hue is a light's colour's hue, in degrees.
	Hue = contract.Hue
	// Saturation is a light's colour's saturation, in percent.
	Saturation = contract.Saturation
)

// Color is a light's colour as a home writes it, one of its Parts: a white, written as its
// ColorTemperature, or a colour, written as its Hue and Saturation, each a LightColor. A device
// doesn't report it: its colour is what its parts show (Shown).
const Color = "color"

// ModeNames are Mode's names, in the order that gives each its number. The list is append-only.
var ModeNames = []string{contract.ModeAuto, contract.ModeHeat, contract.ModeCool, contract.ModeDry, contract.ModeFan}

// Kind is a capability's value type.
type Kind string

const (
	KindBool   Kind = "Bool"
	KindNumber Kind = "Number"
	// KindName is one of a few names, such as a mode. Each has a fixed number, its index in Names,
	// which is what claims hold and metrics export, so Names is append-only.
	KindName Kind = "Name"
	// KindColor is a LightColor, which claims hold as its Float.
	KindColor Kind = "Color"
)

// Spec describes a capability's type and valid range.
type Spec struct {
	// Go is the capability's name in a home: package oikade's constant, and a handle's field.
	Go       string
	Kind     Kind
	Writable bool
	// Min and Max bound numeric values (inclusive).
	Min, Max float64
	// Unit is what a number is in, for people.
	Unit string
	// Names are a KindName capability's values, in the order of their numbers.
	Names []string
	// Matter is the Matter attribute the bridge shows it as, if any.
	Matter *Matter
	// Settle is how long after a write a report of another value is the device catching up, as a
	// blind does while it travels, rather than somebody changing it. Zero is DefaultSettle.
	Settle time.Duration
	// NoEndWrite is a bool a hold's end leaves as it is, rather than writing the opposite: only an
	// explicit write unlocks a door. A Budget, which turns its target on and off, can't have it.
	NoEndWrite bool
	// Step is what a number a hold follows is rounded to, so a reading's every wobble isn't a write.
	// Half of it, and 0.5 at most, is how far a report may be from a write and still be it (Near).
	// Zero is none: a Follow of it gives its own.
	Step float64
	// Parts are what a KindColor capability is written as, and read from.
	Parts []string
}

// Matter is a Matter cluster's attribute.
type Matter struct {
	Cluster, Attribute     string
	ClusterID, AttributeID uint32
	// Inverted is true when the attribute is true while the capability is false.
	Inverted bool
}

const (
	measuredValue = "MeasuredValue"
	colorControl  = "Color Control"
)

var registry = map[string]Spec{
	On: {Go: "On", Kind: KindBool, Writable: true, Matter: &Matter{
		Cluster: "On/Off", ClusterID: 0x0006, Attribute: "OnOff", AttributeID: 0x0000,
	}},
	Brightness: {Go: "Brightness", Kind: KindNumber, Writable: true, Min: 0, Max: 100, Unit: "%", Step: 1, Matter: &Matter{
		Cluster: "Level Control", ClusterID: 0x0008, Attribute: "CurrentLevel", AttributeID: 0x0000,
	}},
	Temperature: {Go: "Temperature", Kind: KindNumber, Min: -273.15, Max: 1000, Unit: "°C", Matter: &Matter{
		Cluster: "Temperature Measurement", ClusterID: 0x0402, Attribute: measuredValue, AttributeID: 0x0000,
	}},
	Humidity: {Go: "Humidity", Kind: KindNumber, Min: 0, Max: 100, Unit: "%", Matter: &Matter{
		Cluster: "Relative Humidity Measurement", ClusterID: 0x0405, Attribute: measuredValue, AttributeID: 0x0000,
	}},
	Open: {Go: "Open", Kind: KindBool, Matter: &Matter{
		Cluster: "Boolean State", ClusterID: 0x0045, Attribute: "StateValue", AttributeID: 0x0000, Inverted: true,
	}},
	Occupied: {Go: "Occupied", Kind: KindBool, Matter: &Matter{
		Cluster: "Occupancy Sensing", ClusterID: 0x0406, Attribute: "Occupancy", AttributeID: 0x0000,
	}},
	Battery: {Go: "Battery", Kind: KindNumber, Min: 0, Max: 100, Unit: "%", Matter: &Matter{
		Cluster: "Power Source", ClusterID: 0x002F, Attribute: "BatPercentRemaining", AttributeID: 0x000C,
	}},
	LinkQuality: {Go: "LinkQuality", Kind: KindNumber, Min: 0, Max: 255},
	Setpoint: {Go: "Setpoint", Kind: KindNumber, Writable: true, Min: 0, Max: 50, Unit: "°C", Step: 0.5, Matter: &Matter{
		Cluster: "Thermostat", ClusterID: 0x0201, Attribute: "OccupiedHeatingSetpoint", AttributeID: 0x0012,
	}},
	Position: {Go: "Position", Kind: KindNumber, Writable: true, Min: 0, Max: 100, Unit: "%", Settle: 2 * time.Minute, Step: 1, Matter: &Matter{
		Cluster: "Window Covering", ClusterID: 0x0102, Attribute: "CurrentPositionLiftPercent100ths", AttributeID: 0x000E,
	}},
	Mode: {Go: "Mode", Kind: KindName, Writable: true, Names: ModeNames, Matter: &Matter{
		Cluster: "Thermostat", ClusterID: 0x0201, Attribute: "SystemMode", AttributeID: 0x001C,
	}},
	Illuminance: {Go: "Illuminance", Kind: KindNumber, Min: 0, Max: 3_576_000, Unit: "lux", Matter: &Matter{
		Cluster: "Illuminance Measurement", ClusterID: 0x0400, Attribute: measuredValue, AttributeID: 0x0000,
	}},
	ColorTemperature: {Go: "ColorTemperature", Kind: KindNumber, Writable: true, Min: 1000, Max: 20000, Unit: "K", Matter: &Matter{
		Cluster: colorControl, ClusterID: 0x0300, Attribute: "ColorTemperatureMireds", AttributeID: 0x0007,
	}},
	Hue: {Go: "Hue", Kind: KindNumber, Writable: true, Min: 0, Max: 360, Unit: "°", Step: 1, Matter: &Matter{
		Cluster: colorControl, ClusterID: 0x0300, Attribute: "CurrentHue", AttributeID: 0x0000,
	}},
	Saturation: {Go: "Saturation", Kind: KindNumber, Writable: true, Min: 0, Max: 100, Unit: "%", Step: 1, Matter: &Matter{
		Cluster: colorControl, ClusterID: 0x0300, Attribute: "CurrentSaturation", AttributeID: 0x0001,
	}},
	Color: {Go: "Color", Kind: KindColor, Writable: true, Parts: []string{ColorTemperature, Hue, Saturation}},
	Locked: {Go: "Locked", Kind: KindBool, Writable: true, NoEndWrite: true, Settle: 30 * time.Second, Matter: &Matter{
		Cluster: "Door Lock", ClusterID: 0x0101, Attribute: "LockState", AttributeID: 0x0000,
	}},
}

// Format is a number as a person reads it, with its unit: 21°C, 40% or 12 lux.
func (s Spec) Format(v float64) string {
	out := strconv.FormatFloat(v, 'f', -1, 64)
	if s.Unit == "" {
		return out
	}
	if r, _ := utf8.DecodeRuneInString(s.Unit); unicode.IsLetter(r) {
		out += " "
	}
	return out + s.Unit
}

// DefaultSettle is how long a write settles for a capability that doesn't say: a relay or a light
// reports within it.
const DefaultSettle = 5 * time.Second

// SettleOf is how long a write to the capability settles: its Settle, or DefaultSettle.
func SettleOf(name string) time.Duration {
	if s, ok := Lookup(name); ok && s.Settle > 0 {
		return s.Settle
	}
	return DefaultSettle
}

// Names are every capability's name, sorted.
func Names() []string {
	return slices.Sorted(maps.Keys(registry))
}

func Lookup(name string) (Spec, bool) {
	s, ok := registry[name]
	return s, ok
}

// Validate checks v against the capability and returns it normalised to bool, float64 or, for a
// KindName, string. Values of the wrong kind or out of range are rejected, never coerced.
func Validate(name string, v any) (any, error) {
	s, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unknown capability %q", name)
	}
	switch s.Kind {
	case KindBool:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("%s takes a bool, got %T", name, v)
		}
		return b, nil
	case KindName:
		n, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s takes one of %s, got %T", name, strings.Join(s.Names, ", "), v)
		}
		if !slices.Contains(s.Names, n) {
			return nil, fmt.Errorf("%s is one of %s, not %q", name, strings.Join(s.Names, ", "), n)
		}
		return n, nil
	case KindColor:
		switch c := v.(type) {
		case LightColor:
			return c, c.check()
		case string:
			return ParseColor(c)
		}
		return nil, fmt.Errorf("%s takes White(kelvin) or HS(hue, saturation), got %T", name, v)
	default:
		f, ok := toFloat(v)
		if !ok {
			return nil, fmt.Errorf("%s takes a number, got %T", name, v)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f < s.Min || f > s.Max {
			return nil, fmt.Errorf("%s must be between %g and %g, got %g", name, s.Min, s.Max, f)
		}
		return f, nil
	}
}

// Range is the part of a number capability's range that one device covers, both ends included. Its
// JSON is in the registry, and so in oikade list devices --json.
type Range struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Fit is v brought within the range.
func (r Range) Fit(v float64) float64 { return min(max(v, r.Min), r.Max) }

// CheckRange says why a device can't cover r of a capability: it isn't a number, or r is empty or
// reaches past the capability's own range.
func CheckRange(name string, r Range) error {
	s, ok := registry[name]
	switch {
	case !ok:
		return fmt.Errorf("unknown capability %q", name)
	case s.Kind != KindNumber:
		return fmt.Errorf("%s isn't a number, so it has no range", name)
	case math.IsNaN(r.Min) || math.IsNaN(r.Max) || r.Min > r.Max:
		return fmt.Errorf("%s's range of %g to %g is empty", name, r.Min, r.Max)
	case r.Min < s.Min || r.Max > s.Max:
		return fmt.Errorf("%s's range of %g to %g reaches past its %g to %g", name, r.Min, r.Max, s.Min, s.Max)
	}
	return nil
}

// ParseJSON decodes a JSON scalar and validates it for the capability.
func ParseJSON(name string, raw []byte) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return Validate(name, v)
}

// tolerance is how far a reported number may be from a written one and still be it. Drivers round
// on the way to and from the device: a brightness of 40 comes back from Zigbee2MQTT as 40.2. Bools
// are 0 and 1, and names a whole number apart, so it can't confuse them.
const tolerance = 0.5

// Near reports whether a number reported for a capability is one written to it, allowing for the
// rounding drivers do: within half a step of it, and never more than tolerance, so a setpoint turned
// up by its 0.5 °C step is still a change. A colour temperature is within half a mired, and a colour
// as NearColor says.
func Near(name string, reported, wrote float64) bool {
	switch name {
	case ColorTemperature:
		return nearMireds(reported, wrote)
	case Color:
		r, ok := ColorOf(reported)
		w, ok2 := ColorOf(wrote)
		return ok && ok2 && NearColor(r, w)
	}
	tol := tolerance
	if s, ok := Lookup(name); ok && s.Step > 0 {
		tol = min(tol, s.Step/2)
	}
	return math.Abs(reported-wrote) <= tol
}

// Float converts a validated value to a float64 for metrics and claims: bools become 0 or 1, a
// name its number, and a colour its Float.
func Float(v any) float64 {
	switch v := v.(type) {
	case LightColor:
		return v.Float()
	case bool:
		if v {
			return 1
		}
		return 0
	case string:
		return numbers[v]
	}
	f, _ := toFloat(v)
	return f
}

// numbers are every KindName capability's names' numbers. A name means one number in all of them,
// which the registry's tests check, so Float needs no capability.
var numbers = func() map[string]float64 {
	out := map[string]float64{}
	for _, s := range registry {
		for i, n := range s.Names {
			out[n] = float64(i)
		}
	}
	return out
}()

// NameOf is the name a KindName capability's number stands for, and false for a number that isn't
// one of them.
func NameOf(name string, f float64) (string, bool) {
	s, ok := registry[name]
	if !ok || s.Kind != KindName || f != math.Trunc(f) || f < 0 || int(f) >= len(s.Names) {
		return "", false
	}
	return s.Names[int(f)], true
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// Averaged is the capability a rolling average's name, such as "temperature over 24h", averages,
// or name itself when it isn't one.
func Averaged(name string) string {
	base, _, _ := strings.Cut(name, " over ")
	return base
}
