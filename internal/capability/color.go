package capability

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/color"
)

// LightColor is a light's Color: a white, as a colour temperature, or a colour, as a hue and a
// saturation. It reads as a home writes it, White(2700) or HS(230, 70), which is its JSON too.
type LightColor struct {
	White bool
	// Kelvin is a white's colour temperature, and Hue and Saturation a colour's, in degrees and
	// percent.
	Kelvin, Hue, Saturation float64
}

// White is the white at kelvin.
func White(kelvin float64) LightColor { return LightColor{White: true, Kelvin: kelvin} }

// HS is the colour of a hue and a saturation.
func HS(hue, saturation float64) LightColor { return LightColor{Hue: hue, Saturation: saturation} }

func (c LightColor) String() string {
	if c.White {
		return "White(" + colorNumber(c.Kelvin) + ")"
	}
	return "HS(" + colorNumber(c.Hue) + ", " + colorNumber(c.Saturation) + ")"
}

// colorNumber is to two decimals at most: a claim holds a colour's hue and saturation in hundredths.
func colorNumber(v float64) string {
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

func (c LightColor) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

func (c *LightColor) UnmarshalText(b []byte) error {
	v, err := ParseColor(string(b))
	*c = v
	return err
}

// ParseColor reads a colour as String writes it, and checks it's one a light can be asked for.
func ParseColor(s string) (LightColor, error) {
	wrong := fmt.Errorf("%s is White(kelvin) or HS(hue, saturation), not %q", Color, s)
	call, ok := strings.CutSuffix(strings.TrimSpace(s), ")")
	if !ok {
		return LightColor{}, wrong
	}
	if k, ok := strings.CutPrefix(call, "White("); ok {
		kelvin, err := strconv.ParseFloat(strings.TrimSpace(k), 64)
		if err != nil {
			return LightColor{}, wrong
		}
		c := White(kelvin)
		return c, c.check()
	}
	args, ok := strings.CutPrefix(call, "HS(")
	if !ok {
		return LightColor{}, wrong
	}
	h, sat, ok := strings.Cut(args, ",")
	hue, err1 := strconv.ParseFloat(strings.TrimSpace(h), 64)
	saturation, err2 := strconv.ParseFloat(strings.TrimSpace(sat), 64)
	if !ok || err1 != nil || err2 != nil {
		return LightColor{}, wrong
	}
	c := HS(hue, saturation)
	return c, c.check()
}

// check says why a light can't be asked for c: a number past its capability's range.
func (c LightColor) check() error {
	if c.White {
		_, err := Validate(ColorTemperature, c.Kelvin)
		return err
	}
	if _, err := Validate(Hue, c.Hue); err != nil {
		return err
	}
	_, err := Validate(Saturation, c.Saturation)
	return err
}

// Float is c as the one number a claim holds: a white is its kelvin, and a colour is below zero,
// its hue and saturation in hundredths.
func (c LightColor) Float() float64 {
	if c.White {
		return c.Kelvin
	}
	h, s := math.Round(math.Mod(c.Hue, 360)*100), math.Round(c.Saturation*100)
	return -(1 + h*hsBase + s)
}

// hsBase is a saturation's place in a colour's number: one more than its most, in hundredths.
const hsBase = 10001

// ColorOf is the colour a claim's number holds, and false for a number that isn't one.
func ColorOf(f float64) (LightColor, bool) {
	spec := registry[ColorTemperature]
	switch {
	case f >= spec.Min && f <= spec.Max:
		return White(f), true
	case f > -1 || f != math.Trunc(f):
		return LightColor{}, false
	}
	n := -f - 1
	h, s := math.Floor(n/hsBase), math.Mod(n, hsBase)
	if h > 36000 || s > 10000 {
		return LightColor{}, false
	}
	return HS(h/100, s/100), true
}

// Shown is the colour a device shows, from its values: a white while it has a colour temperature,
// and otherwise its hue and saturation. False says it shows neither.
func Shown(values map[string]any) (LightColor, bool) {
	if k, ok := values[ColorTemperature].(float64); ok {
		return White(k), true
	}
	h, ok := values[Hue].(float64)
	s, ok2 := values[Saturation].(float64)
	if ok && ok2 {
		return HS(h, s), true
	}
	return LightColor{}, false
}

// xyNear is how far apart in xy two colours may be and still be one: a platform keeps xy to four
// decimals, and a claim a colour's hue and saturation to two.
const xyNear = 0.0002

// NearColor says a colour a light reported is the one written to it, allowing for the rounding on
// the way: two whites within half a mired, and two colours within xyNear, compared through the same
// conversion, or within half of Hue's and Saturation's steps, for a platform that keeps them whole.
func NearColor(reported, wrote LightColor) bool {
	switch {
	case reported.White != wrote.White:
		return false
	case reported.White:
		return nearMireds(reported.Kelvin, wrote.Kelvin)
	case Near(Hue, math.Mod(reported.Hue-wrote.Hue+540, 360)-180, 0) && Near(Saturation, reported.Saturation, wrote.Saturation):
		return true
	}
	a := color.HS{Hue: reported.Hue, Saturation: reported.Saturation}.XY()
	b := color.HS{Hue: wrote.Hue, Saturation: wrote.Saturation}.XY()
	return math.Abs(a.X-b.X) <= xyNear && math.Abs(a.Y-b.Y) <= xyNear
}

// nearMireds says two colour temperatures are within half a mired, as a platform that keeps mireds
// rounds them.
func nearMireds(a, b float64) bool {
	if a <= 0 || b <= 0 {
		return a == b
	}
	return math.Abs(color.Mireds(a)-color.Mireds(b)) <= 0.5
}

// WhiteRange is the colour temperatures a light shows between coolest and warmest, in mireds, to
// the kelvin. A light that shows every one Oikade takes has none, as has one whose mireds make no
// range.
func WhiteRange(coolest, warmest float64) (Range, bool) {
	if !(coolest > 0 && warmest > 0) {
		return Range{}, false
	}
	spec := registry[ColorTemperature]
	r := Range{
		Min: max(math.Round(color.Mireds(warmest)), spec.Min),
		Max: min(math.Round(color.Mireds(coolest)), spec.Max),
	}
	if CheckRange(ColorTemperature, r) != nil || r == (Range{Min: spec.Min, Max: spec.Max}) {
		return Range{}, false
	}
	return r, true
}

// ForLight is c as a light with these capabilities shows it: a white on a light with no colour
// temperature is that white's colour.
func ForLight(capabilities []string, c LightColor) LightColor {
	if c.White && !slices.Contains(capabilities, ColorTemperature) && slices.Contains(capabilities, Hue) {
		hs := color.White(c.Kelvin).HS()
		return HS(math.Round(hs.Hue*100)/100, math.Round(hs.Saturation*100)/100)
	}
	return c
}

// GamutOf is a gamut from the contract as Oikade keeps it, the zero Gamut for nil.
func GamutOf(g *contract.Gamut) color.Gamut {
	if g == nil {
		return color.Gamut{}
	}
	return color.Gamut{Red: color.XY(g.Red), Green: color.XY(g.Green), Blue: color.XY(g.Blue)}
}

// CheckGamut says why a light can't show the colours between g's primaries: one lies outside 0 to
// 1, or they make no triangle.
func CheckGamut(g color.Gamut) error {
	for _, p := range []struct {
		name string
		xy   color.XY
	}{{"red", g.Red}, {"green", g.Green}, {"blue", g.Blue}} {
		if !(p.xy.X >= 0 && p.xy.X <= 1 && p.xy.Y >= 0 && p.xy.Y <= 1) {
			return fmt.Errorf("a gamut whose %s, (%g, %g), lies outside 0 to 1", p.name, p.xy.X, p.xy.Y)
		}
	}
	if !g.Triangle() {
		return errors.New("a gamut whose points make no triangle")
	}
	return nil
}

// InGamut is c as a light that shows g shows it: the nearest colour inside g, and true if that isn't
// c. A colour within xyNear of g is inside it, so one fitted once and rounded isn't fitted again. A
// white, and any colour on a light whose gamut isn't known, are shown as they are.
func InGamut(g color.Gamut, c LightColor) (LightColor, bool) {
	if c.White || g.IsZero() {
		return c, false
	}
	xy := color.HS{Hue: c.Hue, Saturation: c.Saturation}.XY()
	fitted := g.FitHS(xy)
	if math.Hypot(fitted.X-xy.X, fitted.Y-xy.Y) <= xyNear {
		return c, false
	}
	hs := fitted.HS()
	return HS(math.Round(hs.Hue*100)/100, math.Round(hs.Saturation*100)/100), true
}

// LightReport is values as a light with these capabilities reports them: a colour as its parts, and
// no colour temperature while it's given a colour, as a real light reports while it shows one.
func LightReport(capabilities []string, values map[string]any) (map[string]any, error) {
	out := maps.Clone(values)
	if v, ok := out[Color]; ok {
		c, err := Validate(Color, v)
		if err != nil {
			return nil, err
		}
		delete(out, Color)
		for _, p := range Parts(capabilities, c.(LightColor)) {
			out[p.Capability] = p.Value
		}
	}
	_, colour := out[Hue]
	if _, white := out[ColorTemperature]; colour && !white && slices.Contains(capabilities, ColorTemperature) {
		out[ColorTemperature] = nil
	}
	return out, nil
}

// Part is a number a colour is written as.
type Part struct {
	Capability string
	Value      float64
}

// Parts are what a colour is written to a light as, by the capabilities it has: a white as its
// colour temperature, or, on a light with none, as that white's hue and saturation, and a colour
// as its hue and saturation.
func Parts(capabilities []string, c LightColor) []Part {
	if c = ForLight(capabilities, c); c.White {
		return []Part{{ColorTemperature, c.Kelvin}}
	}
	return []Part{{Hue, c.Hue}, {Saturation, c.Saturation}}
}

// Takes says a device with these capabilities takes v for capability: it has it, or, for a colour,
// what it's written as. A colour that isn't known yet needs a colour temperature or a hue.
func Takes(capabilities []string, name string, v any) bool {
	if name != Color {
		return slices.Contains(capabilities, name)
	}
	has := func(c string) bool { return slices.Contains(capabilities, c) }
	colour := has(Hue) && has(Saturation)
	if c, ok := v.(LightColor); ok && !c.White {
		return colour
	}
	return has(ColorTemperature) || colour
}

// PartOf is the capability a capability is part of, such as Color for Hue, or empty.
func PartOf(name string) string {
	if slices.Contains(registry[Color].Parts, name) {
		return Color
	}
	return ""
}

// ColorOfPart is the colour to set in place of a set of one of its parts, with the other part as
// the device's values have it: White(2700) for a colour temperature of 2700, and HS(200, 70) for a
// hue of 200 on a light whose saturation is 70. A part neither gives is named, as in
// HS(200, saturation).
func ColorOfPart(part string, v any, values map[string]any) string {
	number := func(v any, name string) string {
		if f, ok := toFloat(v); ok {
			return colorNumber(f)
		}
		return name
	}
	switch part {
	case Hue:
		return "HS(" + number(v, "hue") + ", " + number(values[Saturation], "saturation") + ")"
	case Saturation:
		return "HS(" + number(values[Hue], "hue") + ", " + number(v, "saturation") + ")"
	}
	return "White(" + number(v, "kelvin") + ")"
}

// Reportable says a device can report a capability: it's known, and not one a home writes as
// others, as Color is.
func Reportable(name string) bool {
	s, ok := registry[name]
	return ok && s.Parts == nil
}
