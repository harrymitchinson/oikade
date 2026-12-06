// Package contract is the oikade/v1 plugin contract (docs/plugin-contract.md) as Go types.
//
// Oikade's decoder, the Go plugin SDK and the conformance suite all use these types, so the bytes
// on the wire can't drift between them. It imports nothing from internal/, whose packages import
// it, so a plugin in another module can use it.
package contract

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Contract is the contract version, as carried in Status and DevicesFile.
const Contract = 1

// The values of the status and availability topics.
const (
	Online  = "online"
	Offline = "offline"
)

// The environment a plugin runs with.
const (
	// EnvMQTTURL is the broker an outside plugin speaks the contract on. A plugin your home imports
	// isn't given one.
	EnvMQTTURL = "OIKADE_MQTT_URL"
	// EnvTopic is the plugin's topic root, oikade/v1/<plugin>.
	EnvTopic = "OIKADE_TOPIC"
	// EnvDevicesFile is optional: a DevicesFile listing the plugin's devices.
	EnvDevicesFile = "OIKADE_DEVICES_FILE"
	// EnvSecretsDir is the directory of the secrets the plugin's setup kept, one file each. Under the
	// host it's always set.
	EnvSecretsDir = "OIKADE_SECRETS_DIR"
)

// The capabilities a plugin may announce and report, as docs/capabilities.md lists them. Oikade's
// registry gives each one's type and range, and rejects any other name.
const (
	// On is whether a light, switch or outlet is on: a bool.
	On = "on"
	// Brightness is a light's brightness in percent.
	Brightness = "brightness"
	// Temperature is in degrees Celsius.
	Temperature = "temperature"
	// Humidity is relative humidity in percent.
	Humidity = "humidity"
	// Open is true while a door or window is open.
	Open = "open"
	// Occupied is true while motion or presence is detected.
	Occupied = "occupied"
	// Battery is a battery's charge in percent.
	Battery = "battery"
	// LinkQuality is a radio link's quality, from 0 to 255.
	LinkQuality = "link-quality"
	// Setpoint is the temperature a heater or thermostat aims for, in degrees Celsius.
	Setpoint = "setpoint"
	// Locked is true while a lock's bolt is fully thrown: a bool.
	Locked = "locked"
	// Position is how far closed a blind, shade or shutter is, in percent: 0 is fully open and 100
	// fully closed, as in Matter.
	Position = "position"
	// Mode is what an air conditioner or heat pump does while it's on: one of the Mode names, as a
	// string. Off is On false, so there's no off mode.
	Mode = "mode"
	// Illuminance is the light level in lux, from 0 to 3,576,000, Matter's most.
	Illuminance = "illuminance"
	// ColorTemperature is the white a light shows, in kelvin from 1000 to 20000. It's null while the
	// light shows a colour rather than a white.
	ColorTemperature = "color-temperature"
	// Hue is a light's colour's hue, in degrees from 0 to 360.
	Hue = "hue"
	// Saturation is a light's colour's saturation, in percent.
	Saturation = "saturation"
)

// The names Mode takes.
const (
	ModeAuto = "auto"
	ModeHeat = "heat"
	ModeCool = "cool"
	ModeDry  = "dry"
	ModeFan  = "fan"
)

// The device types a plugin may report for a device that's on or off, in Matter's names. A device's
// other types follow from its capabilities. Report one only if the plugin knows what the device is:
// a relay doesn't, as it can't tell what it switches.
const (
	OnOffLight                 = "OnOffLight"
	DimmableLight              = "DimmableLight"
	OnOffPlugInUnit            = "OnOffPlugInUnit"
	DimmablePlugInUnit         = "DimmablePlugInUnit"
	MountedOnOffControl        = "MountedOnOffControl"
	MountedDimmableLoadControl = "MountedDimmableLoadControl"
	// ColorTemperatureLight is a light with a brightness and a colour temperature.
	ColorTemperatureLight = "ColorTemperatureLight"
	// ExtendedColorLight is a light with a brightness, a colour temperature, a hue and a saturation.
	ExtendedColorLight = "ExtendedColorLight"
)

// DeviceTypes lists the device types a plugin may report.
func DeviceTypes() []string {
	return []string{
		OnOffLight, DimmableLight, OnOffPlugInUnit, DimmablePlugInUnit, MountedOnOffControl, MountedDimmableLoadControl,
		ColorTemperatureLight, ExtendedColorLight,
	}
}

// ValidDeviceType reports whether t may be a device's deviceType. Empty is valid: the plugin doesn't
// know.
func ValidDeviceType(t string) bool {
	switch t {
	case "", OnOffLight, DimmableLight, OnOffPlugInUnit, DimmablePlugInUnit,
		MountedOnOffControl, MountedDimmableLoadControl, ColorTemperatureLight, ExtendedColorLight:
		return true
	}
	return false
}

const prefix = "oikade/v1/"

// Root is a plugin's topic root, oikade/v1/<plugin>.
type Root string

// NewRoot returns the root of the plugin with this name, which should be a ValidID.
func NewRoot(plugin string) Root {
	return Root(prefix + plugin)
}

// ParseRoot checks a root read from the environment. It rejects anything but oikade/v1/<plugin>,
// where <plugin> is a ValidID, so it can't be a wildcard or one of the roots starting with '_' that
// are Oikade's own.
func ParseRoot(s string) (Root, error) {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return "", fmt.Errorf("topic root %q does not start with %s", s, prefix)
	}
	if !ValidID(rest) {
		return "", fmt.Errorf("topic root %q is not %s<plugin>", s, prefix)
	}
	return Root(s), nil
}

// Plugin is the plugin's name: the root's last segment, or empty for a root that isn't one.
func (r Root) Plugin() string {
	name, ok := strings.CutPrefix(string(r), prefix)
	if !ok {
		return ""
	}
	return name
}

// Status is the status topic.
func (r Root) Status() string { return string(r) + "/status" }

// Devices is the devices topic.
func (r Root) Devices() string { return string(r) + "/devices" }

// State is a device's state topic.
func (r Root) State(id string) string { return string(r) + "/" + id + "/state" }

// Availability is a device's availability topic.
func (r Root) Availability(id string) string { return string(r) + "/" + id + "/availability" }

// Set is a device's set topic.
func (r Root) Set(id string) string { return string(r) + "/" + id + "/set" }

// SetFilter matches every device's set topic.
func (r Root) SetFilter() string { return string(r) + "/+/set" }

// Filter matches every topic under the root.
func (r Root) Filter() string { return string(r) + "/#" }

// Status is the retained status payload, and the Last Will when State is Offline.
type Status struct {
	// State is Online or Offline.
	State string `json:"state"`
	// Contract is Contract. Oikade ignores a plugin that names another until it names this one.
	Contract int `json:"contract"`
	// Error is what's wrong with the plugin as a whole, such as a login its account refused, empty
	// otherwise. It's for a problem no one device carries, as when there are no devices yet.
	// oikade status shows it on one line, cut to 200 characters, so say what would fix it.
	Error string `json:"error,omitempty"`
	// Setup is true when the plugin has a setup that oikade setup can run, over SetupIn and
	// SetupOut.
	Setup bool `json:"setup,omitempty"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// ValidID reports whether id is a valid device ID: 1 to 63 letters, digits, '_', '.' or '-',
// starting with a letter or digit. It never contains a '/', so it fits in a topic.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Devices is the retained devices payload.
type Devices struct {
	// Devices reports each device the plugin serves, once.
	Devices []DeviceReport `json:"devices"`
	// Undeclared counts devices the plugin can see that Oikade doesn't have on record. Oikade
	// ignores it when Discovered is set, and counts them from Discovered instead.
	Undeclared int `json:"undeclared"`
	// Discovered lists every device the plugin sees in its app, declared or not. Nil means the
	// plugin doesn't discover devices; an empty list means its app has none. A device leaving the
	// list means it was removed from its app, not that it's offline.
	Discovered []DiscoveredDevice `json:"discovered,omitzero"`
	// NeedsSetup is true while the plugin can't serve its devices until someone runs its setup,
	// such as one with no credentials yet. Only a plugin whose Status has Setup sets it.
	NeedsSetup bool `json:"needsSetup,omitempty"`
}

// DiscoveredDevice is one device the plugin sees in its app.
type DiscoveredDevice struct {
	// ID is a ValidID, and must stay the same across restarts of the plugin and of its hub or
	// account, until the device is reset or re-paired.
	ID string `json:"id"`
	// Manufacturer, Model, SerialNumber, FirmwareVersion and HardwareVersion are as the device's app
	// or hub gives them, empty if it doesn't.
	Manufacturer    string   `json:"manufacturer,omitempty"`
	Model           string   `json:"model,omitempty"`
	SerialNumber    string   `json:"serialNumber,omitempty"`
	FirmwareVersion string   `json:"firmwareVersion,omitempty"`
	HardwareVersion string   `json:"hardwareVersion,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	// Ranges and Gamut are as in DeviceReport.
	Ranges map[string]Range `json:"ranges,omitempty"`
	Gamut  *Gamut           `json:"gamut,omitempty"`
	// DeviceType is what the device is, one of DeviceTypes, empty if the plugin doesn't know.
	DeviceType string `json:"deviceType,omitempty"`
	// Name and Room are as the user named them in the device's app, empty if it has none.
	Name string `json:"name,omitempty"`
	Room string `json:"room,omitempty"`
}

// DeviceReport is one device the plugin serves, in the devices payload: each device on record, and
// any other it has found. Reporting a device found puts it on record.
type DeviceReport struct {
	// ID is the device's ValidID, listed once.
	ID string `json:"id"`
	// Found is true once the plugin can reach the device.
	Found bool `json:"found"`
	// Manufacturer, Model, SerialNumber, FirmwareVersion, HardwareVersion, Capabilities, Ranges,
	// Gamut and DeviceType matter only when Found is true. The first five are as the device's app or
	// hub gives them, empty if it doesn't.
	Manufacturer    string   `json:"manufacturer,omitempty"`
	Model           string   `json:"model,omitempty"`
	SerialNumber    string   `json:"serialNumber,omitempty"`
	FirmwareVersion string   `json:"firmwareVersion,omitempty"`
	HardwareVersion string   `json:"hardwareVersion,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	// Ranges are the part of each number capability's range the device covers, by capability, for
	// those it can't cover in full, such as a heater that goes no lower than 16 °C. Each lies within
	// its capability's range, on a capability in Capabilities. One the device covers in full needs
	// none.
	Ranges map[string]Range `json:"ranges,omitempty"`
	// Gamut is the colours a device with hue can show, as a bulb can't show them all. Each point
	// lies from 0 to 1. Nil is one whose gamut the plugin doesn't know, whose colours Oikade writes
	// as they're asked for.
	Gamut *Gamut `json:"gamut,omitempty"`
	// DeviceType is what the device is, one of DeviceTypes, empty if the plugin doesn't know.
	DeviceType string `json:"deviceType,omitempty"`
	// Error is a problem with the device's configuration, empty otherwise. A device can be found and
	// still have one, if the plugin can see it and can't use it.
	Error string `json:"error,omitempty"`
}

// Range is the part of a number capability's range that a device covers, from Min to Max, both
// included.
type Range struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Gamut is the triangle of colours a light can show, between its red, green and blue primaries.
type Gamut struct {
	Red   XY `json:"red"`
	Green XY `json:"green"`
	Blue  XY `json:"blue"`
}

// XY is a colour as a point in CIE 1931 xy, each of X and Y from 0 to 1.
type XY struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// State is a device's current values: bool, float64 within the capability's range, or, for Mode, one
// of its names as a string. A value is nil, null in JSON, while the device doesn't have one, such as a
// light level its sensor says is invalid. It's full, but for values a device has yet to report and
// can't be asked for.
type State map[string]any

// SetCommand is a change to one device, as sent on <root>/<id>/set: one or more of its
// capabilities, applied as one change.
type SetCommand struct {
	ID string
	// Values holds each capability once. ParseSet gives them in the contract's order: an On of false
	// first, then the rest by name, then an On of true, so a light goes off before it changes, and
	// changes before it comes on.
	Values []SetValue
}

// SetValue is one capability's new value in a SetCommand.
type SetValue struct {
	Capability string
	// Value is a bool, a float64 or, for Mode, a string.
	Value any
}

// Value returns the value the command sets capability to, and whether it sets it.
func (c SetCommand) Value(capability string) (any, bool) {
	for _, v := range c.Values {
		if v.Capability == capability {
			return v.Value, true
		}
	}
	return nil, false
}

// Capabilities are the capabilities the command sets, in its order.
func (c SetCommand) Capabilities() []string {
	names := make([]string, len(c.Values))
	for i, v := range c.Values {
		names[i] = v.Capability
	}
	return names
}

// Payload is the command's set payload, {"<capability>": value, …}. It fails for a command that
// sets nothing, or a capability that's empty or repeated.
func (c SetCommand) Payload() ([]byte, error) {
	if len(c.Values) == 0 {
		return nil, errors.New("set command has no capability")
	}
	values := make(map[string]any, len(c.Values))
	for _, v := range c.Values {
		if v.Capability == "" {
			return nil, errors.New("set command has an empty capability")
		}
		if _, repeated := values[v.Capability]; repeated {
			return nil, fmt.Errorf("set command sets %s twice", v.Capability)
		}
		values[v.Capability] = v.Value
	}
	return json.Marshal(values)
}

// ParseSet parses a message on <root>/<id>/set. ok is false for any other topic; err is set for a
// payload that isn't an object of one or more capabilities, each once, with a bool or number value,
// or a string for Mode. The command's Values are in the contract's order. Whether each capability
// exists and its value is in range, or one of Mode's names, is left to the caller.
func (r Root) ParseSet(topic string, payload []byte) (cmd SetCommand, ok bool, err error) {
	rest, found := strings.CutPrefix(topic, string(r)+"/")
	if !found {
		return SetCommand{}, false, nil
	}
	id, found := strings.CutSuffix(rest, "/set")
	if !found || id == "" || strings.ContainsAny(id, "/+#") {
		return SetCommand{}, false, nil
	}
	values, err := members(payload)
	if err != nil {
		return SetCommand{}, true, fmt.Errorf("set payload is not a JSON object: %w", err)
	}
	if len(values) == 0 {
		return SetCommand{}, true, errors.New("set payload has no capability")
	}
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		name := v.Capability
		switch {
		case name == "":
			return SetCommand{}, true, errors.New("set payload has an empty capability")
		case seen[name]:
			return SetCommand{}, true, fmt.Errorf("set payload has %s twice", name)
		}
		seen[name] = true
		switch v.Value.(type) {
		case bool, float64:
		case string:
			if name != Mode {
				return SetCommand{}, true, fmt.Errorf("set value of %s is a string, which only %s takes", name, Mode)
			}
		default:
			want := "a bool or a number"
			if name == Mode {
				want = "a string"
			}
			return SetCommand{}, true, fmt.Errorf("set value of %s is %s, want %s", name, kind(v.Value), want)
		}
	}
	slices.SortFunc(values, func(a, b SetValue) int {
		return cmp.Or(cmp.Compare(place(a), place(b)), strings.Compare(a.Capability, b.Capability))
	})
	return SetCommand{ID: id, Values: values}, true, nil
}

// place is a value's part of the contract's order: an On of false, then the rest, then an On of true.
func place(v SetValue) int {
	switch {
	case v.Capability != On:
		return 1
	case v.Value == true:
		return 2
	}
	return 0
}

// members reads a JSON object's members in order. Unlike decoding into a map, it keeps a repeated
// name twice.
func members(payload []byte) ([]SetValue, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("want an object")
	}
	var values []SetValue
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		var value any
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		values = append(values, SetValue{Capability: name, Value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the object")
	}
	return values, nil
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// DevicesFile is the devices file an outside plugin may be given in EnvDevicesFile. Contract is
// Contract, and Devices lists the devices it serves.
type DevicesFile struct {
	Contract int              `json:"contract"`
	Devices  []DeclaredDevice `json:"devices"`
}

// DeclaredDevice is a device on record for the plugin, from its devices file or, for a plugin your
// home imports, from the host. Name is a name for it, from its app's name or its ID, DisplayName the
// one people see, as Matter controllers show it, and Room its room, if it has one.
type DeclaredDevice struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Room        string `json:"room,omitempty"`
}
