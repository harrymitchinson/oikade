// Package color converts a light's colour between the ways it's written: a white as a colour
// temperature, in kelvin or mireds, and a colour as a hue and a saturation or as a point in CIE 1931
// xy. It fits a colour to the gamut a light can show, and puts hue and saturation on Matter's scale.
package color

import "math"

// Mireds is a colour temperature in kelvin as mireds, or one in mireds as kelvin: each is a million
// over the other.
func Mireds(t float64) float64 { return 1e6 / t }

// XY is a colour as a point in CIE 1931 xy.
type XY struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// HS is a colour as a hue, in degrees from 0 to 360, and a saturation, in percent, at full
// brightness in the HSV model over a wide-gamut RGB.
type HS struct{ Hue, Saturation float64 }

// rgbToXYZ is a wide-gamut RGB whose primaries reach past the corners of colour bulbs' gamuts, so
// that nearly everything a bulb shows has a hue and saturation.
var rgbToXYZ = [3][3]float64{
	{0.664511, 0.154324, 0.162028},
	{0.283881, 0.668433, 0.047685},
	{0.000088, 0.072310, 0.986039},
}

var xyzToRGB = invert(rgbToXYZ)

// rgbGamut is the colours the RGB makes: its primaries' points.
var rgbGamut = Gamut{Red: primary(0), Green: primary(1), Blue: primary(2)}

func primary(i int) XY {
	X, Y, Z := rgbToXYZ[0][i], rgbToXYZ[1][i], rgbToXYZ[2][i]
	return XY{X / (X + Y + Z), Y / (X + Y + Z)}
}

// XY is the colour as a point in xy.
func (c HS) XY() XY {
	r, g, b := hsvToRGB(c.Hue, min(max(c.Saturation, 0), 100)/100)
	X, Y, Z := mul(rgbToXYZ, linear(r), linear(g), linear(b))
	sum := X + Y + Z
	return XY{X / sum, Y / sum}
}

// HS is the colour as a hue and saturation. A point the RGB can't make, such as the reddest a bulb
// shows, which lies on the spectrum's edge, has the hue and saturation of the nearest it can.
func (c XY) HS() HS {
	c = rgbGamut.Fit(c)
	r, g, b := mul(xyzToRGB, c.X/c.Y, 1, (1-c.X-c.Y)/c.Y)
	r, g, b = max(r, 0), max(g, 0), max(b, 0)
	m := max(r, g, b)
	h, s := rgbToHS(encode(r/m), encode(g/m), encode(b/m))
	return HS{h, s * 100}
}

// White is the colour of a white at kelvin, on the Planckian locus (Kim et al., 2002), whose
// approximation holds from 1667 to 25000 K: a temperature outside that is taken as its end.
func White(kelvin float64) XY {
	t := min(max(kelvin, 1667), 25000)
	var x float64
	if t <= 4000 {
		x = -0.2661239e9/(t*t*t) - 0.2343589e6/(t*t) + 0.8776956e3/t + 0.179910
	} else {
		x = -3.0258469e9/(t*t*t) + 2.1070379e6/(t*t) + 0.2226347e3/t + 0.240390
	}
	var y float64
	switch {
	case t <= 2222:
		y = -1.1063814*x*x*x - 1.34811020*x*x + 2.18555832*x - 0.20219683
	case t <= 4000:
		y = -0.9549476*x*x*x - 1.37418593*x*x + 2.09137015*x - 0.16748867
	default:
		y = 3.0817580*x*x*x - 5.87338670*x*x + 3.75112997*x - 0.37001483
	}
	return XY{x, y}
}

// Gamut is the triangle of colours a light can show, between its primaries. The zero Gamut is one
// that isn't known.
type Gamut struct {
	Red   XY `json:"red"`
	Green XY `json:"green"`
	Blue  XY `json:"blue"`
}

// IsZero says the gamut isn't known.
func (g Gamut) IsZero() bool { return g == Gamut{} }

// Triangle says the gamut's primaries make a triangle, rather than lie on one line.
func (g Gamut) Triangle() bool { return cross(g.Red, g.Green, g.Blue) != 0 }

func (g Gamut) corners() []XY { return []XY{g.Red, g.Green, g.Blue} }

// Contains says whether the light can show c.
func (g Gamut) Contains(c XY) bool { return inside(g.corners(), c) }

// Fit is the colour nearest c that the light can show: c, or the nearest point on the gamut's
// edges.
func (g Gamut) Fit(c XY) XY { return nearest(g.corners(), c) }

// FitHS is the colour nearest c that the light can show and a hue and saturation can say: c, or the
// nearest point of the part of the gamut inside the RGB's. The reddest a bulb shows lies past the
// RGB, so a colour fitted to the whole gamut would move again on its way through a hue and
// saturation. A gamut wholly past the RGB has no such colour, so c stays as it is.
func (g Gamut) FitHS(c XY) XY {
	overlap := g.corners()
	side := cross(rgbGamut.Red, rgbGamut.Green, rgbGamut.Blue)
	for _, e := range edges(rgbGamut.corners()) {
		if overlap = clip(overlap, e[0], e[1], side); len(overlap) < 3 {
			return c
		}
	}
	return nearest(overlap, c)
}

// edges are a convex polygon's sides, each from one corner to the next.
func edges(corners []XY) [][2]XY {
	out := make([][2]XY, len(corners))
	for i, a := range corners {
		out[i] = [2]XY{a, corners[(i+1)%len(corners)]}
	}
	return out
}

// inside says a convex polygon holds c: c is on the same side of every edge.
func inside(corners []XY, c XY) bool {
	neg, pos := false, false
	for _, e := range edges(corners) {
		d := cross(e[0], e[1], c)
		neg, pos = neg || d < 0, pos || d > 0
	}
	return !neg || !pos
}

// nearest is the point of a convex polygon nearest c: c, or the nearest point on its edges.
func nearest(corners []XY, c XY) XY {
	if inside(corners, c) {
		return c
	}
	best, dist := c, math.Inf(1)
	for _, e := range edges(corners) {
		p := nearestOnSegment(e[0], e[1], c)
		if d := math.Hypot(p.X-c.X, p.Y-c.Y); d < dist {
			best, dist = p, d
		}
	}
	return best
}

// clip is the part of a convex polygon left of the line from a to b, or right of it for a negative
// side, by Sutherland and Hodgman.
func clip(corners []XY, a, b XY, side float64) []XY {
	in := func(p XY) bool { return cross(a, b, p)*side >= 0 }
	var out []XY
	for _, e := range edges(corners) {
		p, q := e[0], e[1]
		if in(p) {
			out = append(out, p)
		}
		if in(p) != in(q) {
			dp, dq := cross(a, b, p), cross(a, b, q)
			t := dp / (dp - dq)
			out = append(out, XY{p.X + t*(q.X-p.X), p.Y + t*(q.Y-p.Y)})
		}
	}
	return out
}

// matterMax is the top of Matter's scale for hue and saturation, which is 360° or 100%.
const matterMax = 254

// Matter is the colour's hue and saturation on Matter's scale, 0 to 254.
func (c HS) Matter() (hue, saturation uint8) {
	h := math.Mod(c.Hue, 360)
	if h < 0 {
		h += 360
	}
	s := min(max(c.Saturation, 0), 100)
	return uint8(math.Round(h / 360 * matterMax)), uint8(math.Round(s / 100 * matterMax))
}

// FromMatter is a colour whose hue and saturation are on Matter's scale, 0 to 254.
func FromMatter(hue, saturation uint8) HS {
	return HS{float64(min(hue, matterMax)) / matterMax * 360, float64(min(saturation, matterMax)) / matterMax * 100}
}

// cross converts each product, so that it isn't fused into one that leaves a point on an edge off it.
func cross(a, b, p XY) float64 { return float64((b.X-a.X)*(p.Y-a.Y)) - float64((b.Y-a.Y)*(p.X-a.X)) }

func nearestOnSegment(a, b, p XY) XY {
	dx, dy := b.X-a.X, b.Y-a.Y
	if dx == 0 && dy == 0 {
		return a
	}
	t := ((p.X-a.X)*dx + (p.Y-a.Y)*dy) / (dx*dx + dy*dy)
	t = min(max(t, 0), 1)
	return XY{a.X + t*dx, a.Y + t*dy}
}

// linear and encode are sRGB's transfer function and its inverse: HSV works on encoded values.
func linear(v float64) float64 {
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

func encode(v float64) float64 {
	if v <= 0.0031308 {
		return v * 12.92
	}
	return 1.055*math.Pow(v, 1/2.4) - 0.055
}

func hsvToRGB(hue, s float64) (r, g, b float64) {
	h := math.Mod(hue, 360)
	if h < 0 {
		h += 360
	}
	h /= 60
	f := h - math.Floor(h)
	p, q, t := 1-s, 1-s*f, 1-s*(1-f)
	switch int(h) {
	case 0:
		return 1, t, p
	case 1:
		return q, 1, p
	case 2:
		return p, 1, t
	case 3:
		return p, q, 1
	case 4:
		return t, p, 1
	default:
		return 1, p, q
	}
}

func rgbToHS(r, g, b float64) (hue, s float64) {
	hi, lo := max(r, g, b), min(r, g, b)
	d := hi - lo
	if d == 0 {
		return 0, 0
	}
	switch hi {
	case r:
		hue = math.Mod((g-b)/d, 6)
	case g:
		hue = (b-r)/d + 2
	default:
		hue = (r-g)/d + 4
	}
	hue *= 60
	if hue < 0 {
		hue += 360
	}
	return hue, d / hi
}

func mul(m [3][3]float64, a, b, c float64) (x, y, z float64) {
	return m[0][0]*a + m[0][1]*b + m[0][2]*c,
		m[1][0]*a + m[1][1]*b + m[1][2]*c,
		m[2][0]*a + m[2][1]*b + m[2][2]*c
}

func invert(m [3][3]float64) [3][3]float64 {
	a, b, c := m[0][0], m[0][1], m[0][2]
	d, e, f := m[1][0], m[1][1], m[1][2]
	g, h, i := m[2][0], m[2][1], m[2][2]
	det := a*(e*i-f*h) - b*(d*i-f*g) + c*(d*h-e*g)
	return [3][3]float64{
		{(e*i - f*h) / det, (c*h - b*i) / det, (b*f - c*e) / det},
		{(f*g - d*i) / det, (a*i - c*g) / det, (c*d - a*f) / det},
		{(d*h - e*g) / det, (b*g - a*h) / det, (a*e - b*d) / det},
	}
}
