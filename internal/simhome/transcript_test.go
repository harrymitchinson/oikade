package simhome_test

import (
	"strings"
	"testing"
	"time"

	"oikade.dev"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/simhome"
)

// The home oikade init writes prints, run after run, the transcript the README and docs/testing.md
// show: a moment's lines in one order, a case's change before the write it causes.
func TestDevPrintsTheSameTranscriptEachRun(t *testing.T) {
	occupied := string(oikade.Occupied)
	home := oikade.NewHome(oikade.Options{})
	home.Decide(switchOf("simulator/porch-light")).
		Case("motion", true, oikade.Bool{Device: "simulator/porch-sensor", Capability: oikade.Occupied}).
		Linger(5 * time.Minute).
		Default(false)
	simulated, err := simhome.FromHome(home, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	devices := simhome.Declared([]wire.DeviceDeclaration{
		{Hardware: "simulator/porch-light", Room: "porch", DeviceType: devicetype.OnOffLight, Capabilities: []string{on}},
		{Hardware: "simulator/porch-sensor", Room: "porch", DeviceType: devicetype.OccupancySensor, Capabilities: []string{occupied}},
	})
	script := strings.Join([]string{
		"set hardware/simulator/porch-sensor/occupied true",
		"set hardware/simulator/porch-sensor/occupied false",
		"advance 6m",
	}, "\n") + "\n"
	const want = `Simulating 2 devices from Sat 11:00. Type help for the commands.
Sat 11:00 Wrote hardware/simulator/porch-light/on = false
Sat 11:00 case/simulator/porch-light/on/motion applies
Sat 11:00 Wrote hardware/simulator/porch-light/on = true
Sat 11:05 case/simulator/porch-light/on/motion no longer applies
Sat 11:05 Wrote hardware/simulator/porch-light/on = false
`
	saturday := time.Date(2030, time.January, 12, 11, 0, 0, 0, time.UTC)
	for run := range 50 {
		var out strings.Builder
		o := simhome.Options{Home: simulated, Devices: devices, Start: saturday}
		if err := simhome.Dev(t.Context(), o, strings.NewReader(script), &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("run %d printed:\n%s\nwant:\n%s", run+1, out.String(), want)
		}
	}
}
