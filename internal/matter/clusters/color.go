package clusters

import (
	"math"

	"oikade.dev/internal/color"
	"oikade.dev/internal/matter/im"
	"oikade.dev/internal/matter/tlv"
)

const IDColorControl uint32 = 0x0300

// The Color Control features a light has, which are its ColorCapabilities too: hue and saturation,
// xy, and colour temperature.
const (
	ColorHS uint32 = 1 << 0
	ColorXY uint32 = 1 << 3
	ColorCT uint32 = 1 << 4
)

// The ColorMode values: the view of the light's colour that's in charge.
const (
	ColorModeHS = 0
	ColorModeXY = 1
	ColorModeCT = 2
)

// The Color Control commands.
const (
	CommandMoveToHue              = 0x00
	CommandMoveHue                = 0x01
	CommandStepHue                = 0x02
	CommandMoveToSaturation       = 0x03
	CommandMoveSaturation         = 0x04
	CommandStepSaturation         = 0x05
	CommandMoveToHueAndSaturation = 0x06
	CommandMoveToColor            = 0x07
	CommandMoveColor              = 0x08
	CommandStepColor              = 0x09
	CommandMoveToColorTemperature = 0x0A
	CommandStopMoveStep           = 0x47
	CommandMoveColorTemperature   = 0x4B
	CommandStepColorTemperature   = 0x4C
)

const (
	attrCurrentHue             = 0x0000
	attrCurrentSaturation      = 0x0001
	attrCurrentX               = 0x0003
	attrCurrentY               = 0x0004
	attrColorTemperatureMireds = 0x0007
	attrColorMode              = 0x0008
	attrColorOptions           = 0x000F
	attrEnhancedColorMode      = 0x4001
)

const (
	// maxColorValue is the most CurrentHue and CurrentSaturation hold.
	maxColorValue = 254
	// maxXYMireds is the most CurrentX, CurrentY and ColorTemperatureMireds hold.
	maxXYMireds = 0xFEFF
	// defaultMireds is ColorTemperatureMireds until the light reports, the spec's 4000 K.
	defaultMireds = 250
)

// The MoveMode and StepMode values, Up and Down: 0 stops a move, and a step can't stop.
const (
	moveUp   = 1
	moveDown = 3
)

// Color is a Color Control cluster for a light: a white, as a colour temperature, and with ColorHS
// and ColorXY a colour, as a hue and saturation and as xy. Its views are kept in step: a command
// that sets one sets the others to the same colour, and ColorMode to the one it set. A move or
// step goes at once to where it ends, since the bridge can't run a transition on the light.
type Color struct {
	cluster  *im.Cluster
	features uint32
	mode     uint8
	// hue and saturation are on Matter's scale, 0 to 254, and x and y in 65536ths.
	hue, saturation uint8
	x, y            uint16
	mireds          uint16
	// minMireds and maxMireds are the light's physical range: its coolest white and its warmest.
	minMireds, maxMireds uint16
	options              uint64
	// OnWhite is called, under the Node's lock, once for each command a client sends that sets a
	// colour temperature, in kelvin. It must not block.
	OnWhite func(kelvin float64)
	// OnColor is called, under the Node's lock, once for each command a client sends that sets a
	// colour by hue, saturation or xy. It must not block.
	OnColor func(c color.HS)
}

// NewColor returns a Color Control cluster with features, some of ColorHS, ColorXY and ColorCT. A
// colour temperature runs from minKelvin to maxKelvin, the light's physical range.
func NewColor(features uint32, minKelvin, maxKelvin float64) *Color {
	c := &Color{features: features, minMireds: toMireds(maxKelvin), maxMireds: toMireds(minKelvin)}
	c.maxMireds = max(c.maxMireds, c.minMireds)
	c.cluster = &im.Cluster{ID: IDColorControl, Revision: 6, FeatureMap: features}
	add := func(feature uint32, a ...im.Attribute) {
		if feature == 0 || features&feature != 0 {
			c.cluster.Attributes = append(c.cluster.Attributes, a...)
		}
	}
	add(ColorHS,
		readOnly(attrCurrentHue, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.hue)) }),
		readOnly(attrCurrentSaturation, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.saturation)) }))
	add(0, uintAttr(0x0002, 0)) // RemainingTime
	add(ColorXY,
		readOnly(attrCurrentX, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.x)) }),
		readOnly(attrCurrentY, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.y)) }))
	add(ColorCT, readOnly(attrColorTemperatureMireds, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.mireds)) }))
	add(0,
		readOnly(attrColorMode, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.mode)) }),
		im.Attribute{
			ID:   attrColorOptions,
			Read: func(_ *im.Request, w *tlv.Writer, tag tlv.Tag) error { w.PutUint(tag, c.options); return nil },
			Write: func(_ *im.Request, r *tlv.Reader, op im.WriteOp) im.Status {
				v, err := r.Uint()
				if err != nil || op != im.Replace {
					return im.StatusInvalidDataType
				}
				if v > 1 { // ExecuteIfOff is its only bit
					return im.StatusConstraintError
				}
				if v != c.options {
					c.options = v
					c.cluster.Changed(attrColorOptions)
				}
				return im.StatusSuccess
			},
		},
		uintAttr(0x0010, 0), // NumberOfPrimaries
		readOnly(attrEnhancedColorMode, func(w *tlv.Writer, tag tlv.Tag) { w.PutUint(tag, uint64(c.mode)) }),
		uintAttr(0x400A, uint64(features)), // ColorCapabilities
	)
	add(ColorCT,
		uintAttr(0x400B, uint64(c.minMireds)),                                 // ColorTempPhysicalMinMireds
		uintAttr(0x400C, uint64(c.maxMireds)),                                 // ColorTempPhysicalMaxMireds
		uintAttr(0x400D, uint64(c.minMireds)),                                 // CoupleColorTempToLevelMinMireds
		readOnly(0x4010, func(w *tlv.Writer, tag tlv.Tag) { w.PutNull(tag) }), // StartUpColorTemperatureMireds: the light's own
	)
	command := func(feature uint32, cmds ...im.Command) {
		if features&feature != 0 {
			c.cluster.Commands = append(c.cluster.Commands, cmds...)
		}
	}
	command(ColorHS,
		im.Command{ID: CommandMoveToHue, Invoke: c.moveToHue},
		im.Command{ID: CommandMoveHue, Invoke: c.moveHue},
		im.Command{ID: CommandStepHue, Invoke: c.stepHue},
		im.Command{ID: CommandMoveToSaturation, Invoke: c.moveToSaturation},
		im.Command{ID: CommandMoveSaturation, Invoke: c.moveSaturation},
		im.Command{ID: CommandStepSaturation, Invoke: c.stepSaturation},
		im.Command{ID: CommandMoveToHueAndSaturation, Invoke: c.moveToHueAndSaturation})
	command(ColorXY,
		im.Command{ID: CommandMoveToColor, Invoke: c.moveToColor},
		im.Command{ID: CommandMoveColor, Invoke: c.moveColor},
		im.Command{ID: CommandStepColor, Invoke: c.stepColor})
	command(ColorCT, im.Command{ID: CommandMoveToColorTemperature, Invoke: c.moveToColorTemperature})
	command(ColorHS|ColorXY|ColorCT, im.Command{ID: CommandStopMoveStep, Invoke: func(*im.Request, *tlv.Reader) (*im.Response, error) {
		return nil, nil
	}})
	command(ColorCT,
		im.Command{ID: CommandMoveColorTemperature, Invoke: c.moveColorTemperature},
		im.Command{ID: CommandStepColorTemperature, Invoke: c.stepColorTemperature})
	c.toWhite(defaultMireds)
	return c
}

// Cluster returns the cluster to add to an endpoint.
func (c *Color) Cluster() *im.Cluster { return c.cluster }

// SetWhite records that the light shows a white at kelvin, as it reports, within its physical
// range, which is all a controller may be told. Call it inside Node.Update.
func (c *Color) SetWhite(kelvin float64) { c.toWhite(toMireds(kelvin)) }

// SetColor records that the light shows a colour, as it reports. A colour mode a controller chose
// stays, and a report of the colour it set, as near as hue and saturation say, leaves its xy as it
// wrote them. A light with neither ColorHS nor ColorXY has no colour to show it in. Call it inside
// Node.Update.
func (c *Color) SetColor(hs color.HS) {
	if c.features&(ColorHS|ColorXY) == 0 {
		return
	}
	h, s := hs.Matter()
	mode := c.mode
	if mode == ColorModeCT {
		mode = c.colorMode()
	}
	if mode == c.mode && h == c.hue && s == c.saturation {
		return
	}
	xy := hs.XY()
	c.set(mode, h, s, toXY(xy.X), toXY(xy.Y), c.mireds)
}

// toWhite shows a white, within the physical range of a light with ColorCT, and as its colour on
// a light without.
func (c *Color) toWhite(mireds uint16) {
	mode := uint8(ColorModeCT)
	if c.features&ColorCT != 0 {
		mireds = min(max(mireds, c.minMireds), c.maxMireds)
	} else {
		mode = c.colorMode()
	}
	xy := color.White(color.Mireds(float64(mireds)))
	h, s := xy.HS().Matter()
	c.set(mode, h, s, toXY(xy.X), toXY(xy.Y), mireds)
}

func (c *Color) toHS(hue, saturation uint8) {
	xy := color.FromMatter(hue, saturation).XY()
	c.set(c.colorMode(), hue, saturation, toXY(xy.X), toXY(xy.Y), c.mireds)
}

func (c *Color) toXY(x, y uint16) {
	h, s := color.XY{X: fromXY(x), Y: fromXY(y)}.HS().Matter()
	mode := uint8(ColorModeXY)
	if c.features&ColorXY == 0 {
		mode = c.colorMode()
	}
	c.set(mode, h, s, x, y, c.mireds)
}

// colorMode is the view a colour is in: hue and saturation, if the light has them.
func (c *Color) colorMode() uint8 {
	if c.features&ColorHS != 0 {
		return ColorModeHS
	}
	return ColorModeXY
}

// set records the light's colour in every view, and the view in charge, and tells subscribers of
// each attribute that changed and is served.
func (c *Color) set(mode, hue, saturation uint8, x, y, mireds uint16) {
	changed := func(feature uint32, attr uint32, differs bool) {
		if differs && (feature == 0 || c.features&feature != 0) {
			c.cluster.Changed(attr)
		}
	}
	changed(0, attrColorMode, mode != c.mode)
	changed(0, attrEnhancedColorMode, mode != c.mode)
	changed(ColorHS, attrCurrentHue, hue != c.hue)
	changed(ColorHS, attrCurrentSaturation, saturation != c.saturation)
	changed(ColorXY, attrCurrentX, x != c.x)
	changed(ColorXY, attrCurrentY, y != c.y)
	changed(ColorCT, attrColorTemperatureMireds, mireds != c.mireds)
	c.mode, c.hue, c.saturation, c.x, c.y, c.mireds = mode, hue, saturation, x, y, mireds
}

func (c *Color) white() {
	if c.OnWhite != nil {
		c.OnWhite(color.Mireds(float64(c.mireds)))
	}
}

func (c *Color) colour(hs color.HS) {
	if c.OnColor != nil {
		c.OnColor(hs)
	}
}

// heardHS sets hue and saturation, and tells OnColor.
func (c *Color) heardHS(hue, saturation uint8) {
	c.toHS(hue, saturation)
	c.colour(color.FromMatter(hue, saturation))
}

// heardXY sets xy, and tells OnColor of its hue and saturation.
func (c *Color) heardXY(x, y uint16) {
	c.toXY(x, y)
	c.colour(color.XY{X: fromXY(x), Y: fromXY(y)}.HS())
}

func (c *Color) heardWhite(mireds uint16) {
	c.toWhite(mireds)
	c.white()
}

// moveToHue is MoveToHue. It goes at once, so its Direction doesn't matter, as long as it's one of
// the four.
func (c *Color) moveToHue(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0)
	if err != nil {
		return nil, err
	}
	if f[0] < 0 || f[0] > maxColorValue || f[1] < 0 || f[1] > 3 {
		return nil, im.StatusConstraintError
	}
	c.heardHS(uint8(f[0]), c.saturation)
	return nil, nil
}

// moveHue is MoveHue, which turns the hue round for as long as it's left to: it has no end to go
// to, so it does nothing.
func (c *Color) moveHue(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	if _, _, err := move(fields); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c *Color) stepHue(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	up, size, _, err := step(fields)
	if err != nil {
		return nil, err
	}
	const turn = maxColorValue + 1
	if !up {
		size = -size
	}
	c.heardHS(uint8(((int64(c.hue)+size)%turn+turn)%turn), c.saturation)
	return nil, nil
}

func (c *Color) moveToSaturation(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0)
	if err != nil {
		return nil, err
	}
	if f[0] < 0 || f[0] > maxColorValue {
		return nil, im.StatusConstraintError
	}
	c.heardHS(c.hue, uint8(f[0]))
	return nil, nil
}

func (c *Color) moveSaturation(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	mode, _, err := move(fields)
	if err != nil || mode == 0 {
		return nil, err
	}
	target := uint8(maxColorValue)
	if mode == moveDown {
		target = 0
	}
	c.heardHS(c.hue, target)
	return nil, nil
}

func (c *Color) stepSaturation(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	up, size, _, err := step(fields)
	if err != nil {
		return nil, err
	}
	if !up {
		size = -size
	}
	c.heardHS(c.hue, uint8(min(max(int64(c.saturation)+size, 0), maxColorValue)))
	return nil, nil
}

func (c *Color) moveToHueAndSaturation(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0, 1)
	if err != nil {
		return nil, err
	}
	if f[0] < 0 || f[0] > maxColorValue || f[1] < 0 || f[1] > maxColorValue {
		return nil, im.StatusConstraintError
	}
	c.heardHS(uint8(f[0]), uint8(f[1]))
	return nil, nil
}

func (c *Color) moveToColor(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0, 1)
	if err != nil {
		return nil, err
	}
	if f[0] < 0 || f[0] > maxXYMireds || f[1] < 0 || f[1] > maxXYMireds {
		return nil, im.StatusConstraintError
	}
	c.heardXY(uint16(f[0]), uint16(f[1]))
	return nil, nil
}

// moveColor is MoveColor, which moves xy for as long as it's left to: it has no end to go to, so
// it does nothing.
func (c *Color) moveColor(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	if _, err := numbers(fields, 0, 1); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c *Color) stepColor(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0, 1)
	if err != nil {
		return nil, err
	}
	if f[0] == 0 && f[1] == 0 {
		return nil, im.StatusInvalidCommand
	}
	c.heardXY(uint16(min(max(int64(c.x)+f[0], 0), maxXYMireds)), uint16(min(max(int64(c.y)+f[1], 0), maxXYMireds)))
	return nil, nil
}

func (c *Color) moveToColorTemperature(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	f, err := numbers(fields, 0)
	if err != nil {
		return nil, err
	}
	if f[0] < 0 || f[0] > maxXYMireds {
		return nil, im.StatusConstraintError
	}
	c.heardWhite(uint16(f[0]))
	return nil, nil
}

func (c *Color) moveColorTemperature(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	mode, f, err := move(fields)
	if err != nil || mode == 0 {
		return nil, err
	}
	lo, hi := c.within(f, 2)
	target := hi
	if mode == moveDown {
		target = lo
	}
	c.heardWhite(target)
	return nil, nil
}

func (c *Color) stepColorTemperature(_ *im.Request, fields *tlv.Reader) (*im.Response, error) {
	up, size, f, err := step(fields)
	if err != nil {
		return nil, err
	}
	lo, hi := c.within(f, 3)
	if !up {
		size = -size
	}
	c.heardWhite(uint16(min(max(int64(c.mireds)+size, int64(lo)), int64(hi))))
	return nil, nil
}

// within is the range a colour temperature may move in: the physical range, narrowed by a
// command's minimum and maximum, in the fields from tag on, where 0 leaves an end as it is.
func (c *Color) within(f map[uint8]int64, tag uint8) (lo, hi uint16) {
	lo, hi = c.minMireds, c.maxMireds
	if v := f[tag]; v > 0 {
		lo = uint16(min(max(v, int64(lo)), int64(hi)))
	}
	if v := f[tag+1]; v > 0 {
		hi = uint16(min(max(v, int64(lo)), int64(hi)))
	}
	return lo, hi
}

// move reads a Move command's MoveMode and Rate: Stop, Up or Down, and a rate that isn't 0 unless
// it stops. It returns the mode and every field.
func move(fields *tlv.Reader) (mode int64, f map[uint8]int64, err error) {
	f, err = numbers(fields, 0, 1)
	switch {
	case err != nil:
		return 0, nil, err
	case f[0] != 0 && f[0] != moveUp && f[0] != moveDown:
		return 0, nil, im.StatusInvalidCommand
	case f[0] != 0 && f[1] == 0:
		return 0, nil, im.StatusInvalidCommand
	}
	return f[0], f, nil
}

// step reads a Step command's StepMode and StepSize: Up or Down, by a size that isn't 0. It
// returns every field too.
func step(fields *tlv.Reader) (up bool, size int64, f map[uint8]int64, err error) {
	f, err = numbers(fields, 0, 1)
	switch {
	case err != nil:
		return false, 0, nil, err
	case f[0] != moveUp && f[0] != moveDown, f[1] <= 0:
		return false, 0, nil, im.StatusInvalidCommand
	}
	return f[0] == moveUp, f[1], f, nil
}

// numbers reads a command's integer fields by tag, signed or not, and fails unless each of need is
// there.
func numbers(fields *tlv.Reader, need ...uint8) (map[uint8]int64, error) {
	if fields == nil {
		return nil, im.StatusInvalidCommand
	}
	f := map[uint8]int64{}
	if err := readFields(fields, func(r *tlv.Reader, tag uint8) error {
		switch r.Type() {
		case tlv.Int:
			v, err := r.Int()
			f[tag] = v
			return err
		case tlv.Uint:
			v, err := r.Uint()
			f[tag] = int64(min(v, math.MaxInt64))
			return err
		}
		return nil
	}); err != nil {
		return nil, im.StatusInvalidCommand
	}
	for _, tag := range need {
		if _, ok := f[tag]; !ok {
			return nil, im.StatusInvalidCommand
		}
	}
	return f, nil
}

// toMireds is a colour temperature in kelvin as ColorTemperatureMireds holds it.
func toMireds(kelvin float64) uint16 {
	return uint16(math.Round(min(max(color.Mireds(kelvin), 1), maxXYMireds)))
}

// toXY is an x or y as CurrentX or CurrentY holds it.
func toXY(v float64) uint16 { return uint16(math.Round(min(max(v*65536, 0), maxXYMireds))) }

func fromXY(v uint16) float64 { return float64(v) / 65536 }
