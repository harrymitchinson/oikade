package zigbee2mqtt

import (
	"fmt"
	"math"
	"reflect"
	"slices"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/devicetype"
)

// bridgeDevice is an entry of <base>/bridge/devices, with only the fields the plugin reads.
type bridgeDevice struct {
	IEEEAddress  string      `json:"ieee_address"`
	FriendlyName string      `json:"friendly_name"`
	Type         string      `json:"type"`
	Definition   *definition `json:"definition"`
	// SoftwareBuildID is the device's firmware, as its Basic cluster says, nil if it didn't say. It's
	// whatever the device sent, so that one that isn't a string costs only itself, not the list.
	SoftwareBuildID any `json:"software_build_id"`
}

type definition struct {
	Vendor  string   `json:"vendor"`
	Model   string   `json:"model"`
	Exposes []expose `json:"exposes"`
}

type expose struct {
	Type     string   `json:"type"`
	Name     string   `json:"name"`
	Property string   `json:"property"`
	Endpoint string   `json:"endpoint"`
	Unit     string   `json:"unit"`
	ValueOn  any      `json:"value_on"`
	ValueOff any      `json:"value_off"`
	ValueMin *float64 `json:"value_min"`
	ValueMax *float64 `json:"value_max"`
	Access   int      `json:"access"`
	Features []expose `json:"features"`
}

// accessGet is the bit of an expose's access that says the property can be read with a /get
// (https://www.zigbee2mqtt.io/guide/usage/exposes.html#access). Zigbee2MQTT sets access on the leaf
// features, not on a light or a switch. A sleeping sensor's properties have it clear, since it
// can't answer.
const accessGet = 0b100

// Zigbee2MQTT expose types, and the feature that switches a light or a switch.
const (
	exposeBinary    = "binary"
	exposeNumeric   = "numeric"
	exposeLight     = "light"
	exposeSwitch    = "switch"
	exposeCover     = "cover"
	exposeLock      = "lock"
	exposeComposite = "composite"
	featureState    = "state"
)

// A light's color_mode while it shows a white, and the ways its colour is read and written: as xy,
// or as hue and saturation.
const (
	modeWhite = "color_temp"
	colorXY   = "xy"
	colorHS   = "hs"
)

// binding maps one Zigbee2MQTT property to a canonical capability.
type binding struct {
	capability string
	property   string
	// valueOn and valueOff are a binary property's raw values for true and false.
	valueOn, valueOff any
	// invert flips a boolean (Zigbee2MQTT's contact is true when closed).
	invert bool
	// scale is the raw maximum that maps to 100% (brightness).
	scale float64
	// reverse is a percentage the other way round: Oikade's is 100 minus Zigbee2MQTT's (position,
	// which Zigbee2MQTT has at 100 when open).
	reverse bool
	// states read an enum property as a bool (a lock's lock_state). A /set or /get names setProperty
	// instead, with valueOn or valueOff, since Zigbee2MQTT has no converter for lock_state.
	states      map[string]bool
	setProperty string
	// get is whether the property can be read with a /get.
	get bool
	// whenOn is whether the property goes to a light only while it's on. Instance.Set keeps it while
	// the light is off: Zigbee2MQTT takes a brightness sent without a state as an on, and a light
	// takes no white or colour while it's off, since Zigbee2MQTT leaves that to its Color Control
	// Options, which by default say not to.
	whenOn bool
	// mireds is a colour temperature Zigbee2MQTT has in mireds.
	mireds bool
	// mode is the color_mode the value holds in. While a payload's is another, the device has none:
	// Zigbee2MQTT works a colour light's color_temp out from its colour.
	mode string
	// color is how a hue or a saturation is read from and written to the light's color: colorXY or
	// colorHS.
	color string
	// covers is the part of its capability's range the device covers, nil for all of it.
	covers *capability.Range
}

// lockStates are a lock's lock_state: only a bolt that's fully thrown is locked. Any other value,
// such as a firmware's own or an empty one, isn't, so a jammed lock never reads locked.
var lockStates = map[string]bool{"locked": true}

// setter is the binding as a /set or /get names it: setProperty, if it has one, with valueOn or
// valueOff.
func (b binding) setter() binding {
	if b.setProperty != "" {
		b.property, b.states, b.setProperty = b.setProperty, nil, ""
	}
	return b
}

// bindings derives capability bindings from a device's exposes. Features of an endpoint, such as a
// multi-gang switch's state_l2, are skipped.
func bindings(exposes []expose) []binding {
	var out []binding
	for _, e := range exposes {
		if e.Endpoint != "" {
			continue
		}
		switch e.Type {
		case exposeLight:
			out = append(out, lightBindings(e.Features)...)
		case exposeSwitch:
			for _, f := range e.Features {
				if f.Endpoint == "" && f.Name == featureState && f.Type == exposeBinary {
					out = append(out, binding{capability: capability.On, property: f.Property, valueOn: f.ValueOn, valueOff: f.ValueOff, get: f.gettable()})
				}
			}
		case exposeCover:
			// A cover with no position only opens and closes, which position can't say.
			for _, f := range e.Features {
				if f.Endpoint == "" && f.Name == "position" && f.Type == exposeNumeric {
					out = append(out, binding{capability: capability.Position, property: f.Property, reverse: true, get: f.gettable()})
				}
			}
		case exposeLock:
			out = append(out, lockBindings(e.Features)...)
		case exposeNumeric:
			c, ok := numeric[e.Name]
			// Zigbee2MQTT 1 has a light sensor's lux as illuminance_lux, and its illuminance raw.
			if (e.Name == "illuminance" || e.Name == "illuminance_lux") && e.Unit == "lx" {
				c, ok = capability.Illuminance, true
			}
			if ok {
				out = append(out, binding{capability: c, property: e.Property, get: e.gettable()})
			}
		case exposeBinary:
			switch e.Name {
			case "contact":
				out = append(out, binding{capability: capability.Open, property: e.Property, invert: true, get: e.gettable()})
			case "occupancy":
				out = append(out, binding{capability: capability.Occupied, property: e.Property, get: e.gettable()})
			}
		}
	}
	// A device with a light and a switch at its root has two properties for on. The first is the
	// one it's switched by and reports, so the other can't flip the value back and forth.
	seen := map[string]bool{}
	return slices.DeleteFunc(out, func(b binding) bool {
		dup := seen[b.capability]
		seen[b.capability] = true
		return dup
	})
}

// lightBindings binds a light's on, brightness, colour temperature, and hue and saturation.
func lightBindings(features []expose) []binding {
	var out []binding
	var xy, hs *expose
	for i, f := range features {
		switch {
		case f.Endpoint != "":
		case f.Name == featureState && f.Type == exposeBinary:
			out = append(out, binding{capability: capability.On, property: f.Property, valueOn: f.ValueOn, valueOff: f.ValueOff, get: f.gettable()})
		case f.Name == "brightness" && f.Type == exposeNumeric:
			max := 254.0
			if f.ValueMax != nil && *f.ValueMax > 0 {
				max = *f.ValueMax
			}
			out = append(out, binding{capability: capability.Brightness, property: f.Property, scale: max, get: f.gettable(), whenOn: true})
		case f.Name == "color_temp" && f.Type == exposeNumeric:
			b := binding{capability: capability.ColorTemperature, property: f.Property, mireds: true, mode: modeWhite, get: f.gettable(), whenOn: true}
			if f.ValueMin != nil && f.ValueMax != nil {
				if r, ok := capability.WhiteRange(*f.ValueMin, *f.ValueMax); ok {
					b.covers = &r
				}
			}
			out = append(out, b)
		case f.Name == "color_xy" && f.Type == exposeComposite:
			xy = &features[i]
		case f.Name == "color_hs" && f.Type == exposeComposite:
			hs = &features[i]
		}
	}
	// A colour goes as xy where the light takes it: Zigbee2MQTT keeps xy to four decimals, and a
	// light's own hue to whole degrees from 254 steps, which would read back as a change.
	f, kind := xy, colorXY
	if f == nil {
		f, kind = hs, colorHS
	}
	if f != nil {
		for _, c := range []string{capability.Hue, capability.Saturation} {
			out = append(out, binding{capability: c, property: f.Property, color: kind, get: f.gettable(), whenOn: true})
		}
	}
	return out
}

// lockBindings binds locked to a lock's state, which a /set writes LOCK or UNLOCK to. It's read from
// lock_state where the lock has one, since state says what it was told, and lock_state where the
// bolt is.
func lockBindings(features []expose) []binding {
	var state, lockState *expose
	for i, f := range features {
		switch {
		case f.Endpoint != "":
		case f.Name == featureState && f.Type == exposeBinary:
			state = &features[i]
		case f.Name == "lock_state":
			lockState = &features[i]
		}
	}
	if state == nil {
		return nil
	}
	b := binding{capability: capability.Locked, property: state.Property, valueOn: state.ValueOn, valueOff: state.ValueOff, get: state.gettable()}
	if lockState != nil {
		// A /get of state reads the lock, which reports lock_state with it.
		b.property, b.states, b.setProperty = lockState.Property, lockStates, state.Property
	}
	return []binding{b}
}

// deviceType is what a device is, from the expose it's switched by: the first at its root with a
// state, as bindings takes. A light is an on/off light, or by what it shows a dimmable, colour
// temperature or extended colour light. One with a colour and no colour temperature is a dimmable
// light with a hue and saturation. A switch says nothing, because a relay can't tell what it
// switches.
func deviceType(exposes []expose) devicetype.Type {
	for _, e := range exposes {
		if e.Endpoint != "" || (e.Type != exposeLight && e.Type != exposeSwitch) {
			continue
		}
		has := func(name, kind string) bool {
			return slices.ContainsFunc(e.Features, func(f expose) bool {
				return f.Endpoint == "" && f.Name == name && f.Type == kind
			})
		}
		switch {
		case !has(featureState, exposeBinary):
			continue
		case e.Type == exposeSwitch:
			return ""
		case !has("brightness", exposeNumeric):
			return devicetype.OnOffLight
		case !has("color_temp", exposeNumeric):
			return devicetype.DimmableLight
		case has("color_xy", exposeComposite) || has("color_hs", exposeComposite):
			return devicetype.ExtendedColorLight
		}
		return devicetype.ColorTemperatureLight
	}
	return ""
}

func (e expose) gettable() bool { return e.Access&accessGet != 0 }

var numeric = map[string]string{
	"temperature": capability.Temperature,
	"humidity":    capability.Humidity,
	"battery":     capability.Battery,
	"linkquality": capability.LinkQuality,
}

// decode converts a raw property value to a canonical one, validated against the registry.
func (b binding) decode(raw any) (any, error) {
	var v any
	switch {
	case b.states != nil:
		s, ok := raw.(string)
		if !ok {
			return capability.Validate(b.capability, raw)
		}
		v = b.states[s]
	case b.reverse:
		f, ok := raw.(float64)
		if !ok {
			return capability.Validate(b.capability, raw)
		}
		v = 100 - f
	case b.scale > 0:
		f, ok := raw.(float64)
		if !ok {
			return capability.Validate(b.capability, raw)
		}
		v = roundTo(f*100/b.scale, 1)
	case b.mireds:
		f, ok := raw.(float64)
		if !ok || f <= 0 {
			return capability.Validate(b.capability, raw)
		}
		v = color.Mireds(f)
	case b.color != "":
		hs, err := b.colorOf(raw)
		if err != nil {
			return nil, err
		}
		v = hs.Saturation
		if b.capability == capability.Hue {
			v = hs.Hue
		}
	case b.valueOn != nil:
		switch {
		case same(raw, b.valueOn):
			v = true
		case same(raw, b.valueOff):
			v = false
		default:
			v = raw
		}
	case b.invert:
		bv, ok := raw.(bool)
		if !ok {
			return capability.Validate(b.capability, raw)
		}
		v = !bv
	default:
		v = raw
	}
	return capability.Validate(b.capability, v)
}

// colorOf is the hue and saturation of a light's color: its own, or those of its x and y, to the
// hundredth.
func (b binding) colorOf(raw any) (color.HS, error) {
	m, _ := raw.(map[string]any)
	if b.color == colorHS {
		h, ok := m["hue"].(float64)
		s, ok2 := m["saturation"].(float64)
		if !ok || !ok2 {
			return color.HS{}, fmt.Errorf("%s takes a color with a hue and a saturation, got %v", b.capability, raw)
		}
		return color.HS{Hue: h, Saturation: s}, nil
	}
	x, ok := m["x"].(float64)
	y, ok2 := m["y"].(float64)
	if !ok || !ok2 || !(x >= 0 && x <= 1 && y >= 0 && y <= 1) {
		return color.HS{}, fmt.Errorf("%s takes a color with an x and a y from 0 to 1, got %v", b.capability, raw)
	}
	hs := color.XY{X: x, Y: y}.HS()
	return color.HS{Hue: roundTo(hs.Hue, 2), Saturation: roundTo(hs.Saturation, 2)}, nil
}

// encodeColor is a hue and saturation as a /set sends them in a light's color: as they are, or as
// their xy.
func (b binding) encodeColor(hue, saturation float64) map[string]any {
	if b.color == colorHS {
		return map[string]any{"hue": hue, "saturation": saturation}
	}
	xy := color.HS{Hue: hue, Saturation: saturation}.XY()
	return map[string]any{"x": roundTo(xy.X, 4), "y": roundTo(xy.Y, 4)}
}

// same says whether two values decoded from JSON are the same scalar. An object or an array is
// never the same as anything: comparing two of them with == panics, and a device's definition and
// its payloads both come from the network.
func same(a, b any) bool {
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

// sameValue says whether two decoded values are the same, a nil, for a value a device hasn't now,
// only as another.
func sameValue(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return same(a, b)
}

// encode converts a canonical value to the raw property value for a /set payload.
func (b binding) encode(v any) any {
	switch {
	case b.reverse:
		return int(roundTo(100-capability.Float(v), 0))
	case b.scale > 0:
		return int(roundTo(capability.Float(v)*b.scale/100, 0))
	case b.mireds:
		return int(math.Round(color.Mireds(capability.Float(v))))
	case b.valueOn != nil:
		if v == true {
			return b.valueOn
		}
		return b.valueOff
	case b.invert:
		return v != true
	}
	return v
}

func roundTo(f float64, places int) float64 {
	p := 1.0
	for range places {
		p *= 10
	}
	if f < 0 {
		return float64(int64(f*p-0.5)) / p
	}
	return float64(int64(f*p+0.5)) / p
}
