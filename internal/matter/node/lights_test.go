package node

import (
	"math"
	"slices"
	"sync"
	"testing"

	"oikade.dev/internal/color"
	"oikade.dev/internal/matter/clusters"
	"oikade.dev/internal/matter/im"
	"oikade.dev/internal/matter/nodetest"
	"oikade.dev/internal/matter/tlv"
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
