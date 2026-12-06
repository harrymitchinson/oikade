package node

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/matter/clusters"
	"oikade.dev/internal/matter/im"
	"oikade.dev/internal/matter/nodetest"
	"oikade.dev/internal/matter/tlv"
	"oikade.dev/internal/matterbridge"
	"oikade.dev/internal/testkit"
)

// TestAControllerSetsAColourLight commissions a node with a light of each colour type and a light
// sensor, and drives them as a controller does: it writes Color Control and reads it back, and reads
// the sensor's Illuminance Measurement.
func TestAControllerSetsAColourLight(t *testing.T) {
	n, fake, _ := start(t, Config{DataDir: t.TempDir()})
	testkit.Eventually(t, "the initial window", func() bool { return fake.commissionable() != nil })

	var mu sync.Mutex
	var whites []float64
	var colors []color.HS
	light := func(features uint32) *clusters.Color {
		c := clusters.NewColor(features, 2000, 6536)
		c.OnWhite = func(k float64) { mu.Lock(); whites = append(whites, k); mu.Unlock() }
		c.OnColor = func(hs color.HS) { mu.Lock(); colors = append(colors, hs); mu.Unlock() }
		return c
	}
	ct, extended := light(clusters.ColorCT), light(clusters.ColorHS|clusters.ColorXY|clusters.ColorCT)
	sensor := clusters.NewIlluminance()
	b := n.Bridge()
	for _, d := range []struct {
		id  uint16
		typ im.DeviceType
		cl  []*im.Cluster
	}{
		{2, clusters.DeviceColorTemperatureLight, []*im.Cluster{clusters.NewLightOnOff().Cluster(), clusters.NewLevel().Cluster(), ct.Cluster()}},
		{3, clusters.DeviceExtendedColorLight, []*im.Cluster{clusters.NewLightOnOff().Cluster(), clusters.NewLevel().Cluster(), extended.Cluster()}},
		{4, clusters.DeviceLightSensor, []*im.Cluster{sensor.Cluster()}},
	} {
		if _, err := b.AddDevice(d.id, d.typ, "Light", "light", d.cl...); err != nil {
			t.Fatal(err)
		}
	}
	b.Node.Update(func() { sensor.Set(10) })

	admin := nodetest.New(t).Commission(addr(n), testSetup.Passcode)
	read := func(ep uint16, cluster, attr uint32) any {
		t.Helper()
		reports, err := admin.Read(nodetest.Context(t), im.AttributePath{Endpoint: ep, Cluster: cluster, Attribute: attr})
		if err != nil || len(reports) != 1 || reports[0].Status != im.StatusSuccess {
			t.Fatalf("read %d/%#x/%#x: %+v, %v", ep, cluster, attr, reports, err)
		}
		v, err := im.DecodeValue(reports[0].Data)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	send := func(ep uint16, cmd uint32, fields ...uint64) {
		t.Helper()
		res, err := admin.Invoke(nodetest.Context(t), im.CommandPath{Endpoint: ep, Cluster: clusters.IDColorControl, Command: cmd}, func(w *tlv.Writer) {
			for tag, v := range fields {
				w.PutUint(tlv.Context(uint8(tag)), v)
			}
		}, false, 0)
		if err != nil || res.Status != im.StatusSuccess {
			t.Fatalf("command %#x on endpoint %d: %+v, %v", cmd, ep, res, err)
		}
	}
	types := func(ep uint16) (ids []uint64) {
		for _, d := range read(ep, clusters.IDDescriptor, 0).([]any) {
			ids = append(ids, d.(map[uint8]any)[0].(uint64))
		}
		return ids
	}

	if got := types(2); !slices.Contains(got, 0x010C) {
		t.Errorf("endpoint 2's device types %#x, want Color Temperature Light's", got)
	}
	if got := read(2, clusters.IDColorControl, 0xFFFC); got != uint64(clusters.ColorCT) {
		t.Errorf("a colour temperature light's FeatureMap %v", got)
	}
	send(2, clusters.CommandMoveToColorTemperature, 300, 0, 0, 0)
	if got := read(2, clusters.IDColorControl, 0x0007); got != uint64(300) {
		t.Errorf("ColorTemperatureMireds %v after a write of 300", got)
	}
	send(2, clusters.CommandMoveToColorTemperature, 600, 0, 0, 0)
	if got := read(2, clusters.IDColorControl, 0x0007); got != uint64(500) {
		t.Errorf("ColorTemperatureMireds %v after a write of 600, past the warmest", got)
	}

	if got := types(3); !slices.Contains(got, 0x010D) {
		t.Errorf("endpoint 3's device types %#x, want Extended Color Light's", got)
	}
	send(3, clusters.CommandMoveToHueAndSaturation, 162, 178, 0, 0, 0)
	want := color.FromMatter(162, 178).XY()
	x, y := read(3, clusters.IDColorControl, 0x0003), read(3, clusters.IDColorControl, 0x0004)
	if got := (color.XY{X: float64(x.(uint64)) / 65536, Y: float64(y.(uint64)) / 65536}); max(math.Abs(got.X-want.X), math.Abs(got.Y-want.Y)) > 0.0001 {
		t.Errorf("hue and saturation read back as xy %v, want %v", got, want)
	}
	if got := read(3, clusters.IDColorControl, 0x0008); got != uint64(clusters.ColorModeHS) {
		t.Errorf("ColorMode %v after hue and saturation", got)
	}
	send(3, clusters.CommandMoveToColor, 11141, 45875, 0, 0, 0) // (0.17, 0.7)
	if got := read(3, clusters.IDColorControl, 0x0008); got != uint64(clusters.ColorModeXY) {
		t.Errorf("ColorMode %v after xy", got)
	}
	send(3, clusters.CommandMoveToColorTemperature, 250, 0, 0, 0)
	if got := read(3, clusters.IDColorControl, 0x0008); got != uint64(clusters.ColorModeCT) {
		t.Errorf("ColorMode %v after a white", got)
	}

	if got := types(4); !slices.Contains(got, 0x0106) {
		t.Errorf("endpoint 4's device types %#x, want Light Sensor's", got)
	}
	if got := read(4, clusters.IDIlluminanceMeasurement, 0x0000); got != uint64(10001) {
		t.Errorf("10 lux reads as %v, want 10001", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(whites) != 3 || len(colors) != 2 {
		t.Errorf("heard whites %v and colours %v, want three and two", whites, colors)
	}
}

// TestAControllersColourReachesTheBridgeAsOneWrite commissions a node whose bridge maps an extended
// colour light, as the host's does, and sends it MoveToHueAndSaturation over the network: the bridge
// writes the light's colour once, fitted to its gamut, and the controller reads back what it wrote.
func TestAControllersColourReachesTheBridgeAsOneWrite(t *testing.T) {
	n, fake, _ := start(t, Config{DataDir: t.TempDir()})
	testkit.Eventually(t, "the initial window", func() bool { return fake.commissionable() != nil })
	sets := &colourSets{}
	b := &matterbridge.Bridge{Matter: n.Bridge(), Writes: &matterbridge.Coalescer{
		Setter: sets, Current: func(ident.ID, string) (any, bool) { return nil, false }, Timeout: time.Second,
	}}
	b.Store = hub.NewStore(logging.Discard(), b)
	b.Writes.Start(t.Context())
	gamutC := color.Gamut{Red: color.XY{X: 0.6915, Y: 0.3083}, Green: color.XY{X: 0.17, Y: 0.7}, Blue: color.XY{X: 0.1532, Y: 0.0475}}
	lamp := matterbridge.Device{
		Key: ident.ID{Name: "lounge-lamp"}, Endpoint: 2, Name: "Lounge lamp", Type: devicetype.ExtendedColorLight,
		Capabilities: []string{capability.On, capability.Brightness, capability.ColorTemperature, capability.Hue, capability.Saturation},
		Gamut:        gamutC,
	}
	if err := b.Apply(logging.Test(t), map[uint16]matterbridge.Device{2: lamp}); err != nil {
		t.Fatal(err)
	}

	admin := nodetest.New(t).Commission(addr(n), testSetup.Passcode)
	path := im.CommandPath{Endpoint: 2, Cluster: clusters.IDColorControl, Command: clusters.CommandMoveToHueAndSaturation}
	res, err := admin.Invoke(nodetest.Context(t), path, func(w *tlv.Writer) {
		for tag, v := range []uint64{85, 254, 0, 0, 0} { // a green past gamut C's corner
			w.PutUint(tlv.Context(uint8(tag)), v)
		}
	}, false, 0)
	if err != nil || res.Status != im.StatusSuccess {
		t.Fatalf("MoveToHueAndSaturation: %+v, %v", res, err)
	}
	testkit.Eventually(t, "the bridge's write", func() bool { return len(sets.list()) > 0 })
	asked := color.FromMatter(85, 254)
	fitted, _ := capability.InGamut(gamutC, capability.HS(asked.Hue, asked.Saturation))
	if got, want := sets.list(), []string{"lounge-lamp color=" + fitted.String()}; !slices.Equal(got, want) {
		t.Errorf("the bridge wrote %v, want %v", got, want)
	}
	reports, err := admin.Read(nodetest.Context(t), im.AttributePath{Endpoint: 2, Cluster: clusters.IDColorControl, Attribute: 0x0000})
	if err != nil || len(reports) != 1 {
		t.Fatalf("reading CurrentHue: %+v, %v", reports, err)
	}
	hue, err := im.DecodeValue(reports[0].Data)
	if h, _ := (color.HS{Hue: fitted.Hue, Saturation: fitted.Saturation}).Matter(); err != nil || hue != uint64(h) {
		t.Errorf("CurrentHue reads %v, want the fitted %d", hue, h)
	}
}

// colourSets is a driver.Setter that records each set.
type colourSets struct {
	mu   sync.Mutex
	sets []string
}

func (s *colourSets) Set(_ context.Context, dev ident.ID, writes ...driver.Write) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := dev.Name
	for _, w := range writes {
		set += fmt.Sprint(" ", w.Capability, "=", w.Value)
	}
	s.sets = append(s.sets, set)
	return nil
}

func (s *colourSets) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sets)
}
