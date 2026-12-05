package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/registry"
	"oikade.dev/internal/testkit"
)

// fakeGo puts a go on PATH that prints Go's own lines and fails on the subcommand failOn, if any.
func fakeGo(t *testing.T, failOn string) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
echo "go: to add module requirements and sums:" >&2
echo "	go mod tidy" >&2
echo "go: running $1" 
if [ "$1" = "` + failOn + `" ]; then
	echo "go: $1 went wrong" >&2
	exit 1
fi
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func TestModuleFromReleaseHidesGoWhenItPasses(t *testing.T) {
	fakeGo(t, "")
	var stderr bytes.Buffer
	if err := moduleFromRelease(t.Context(), &stderr, t.TempDir(), "home"); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); strings.Contains(got, "go:") || strings.Contains(got, "go mod tidy") {
		t.Errorf("passed on Go's lines:\n%s", got)
	}
	if !strings.HasPrefix(stderr.String(), "Fetching Oikade ") {
		t.Errorf("didn't say what it's doing: %q", stderr.String())
	}
}

func TestModuleFromReleaseShowsGoWhenItFails(t *testing.T) {
	fakeGo(t, "get")
	var stderr bytes.Buffer
	err := moduleFromRelease(t.Context(), &stderr, t.TempDir(), "home")
	if err == nil || !strings.Contains(err.Error(), "go get") {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{"go: to add module requirements and sums:", "go: running get", "go: get went wrong"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("no %q in:\n%s", want, stderr.String())
		}
	}
	if strings.Count(stderr.String(), "go: running") != 1 {
		t.Errorf("showed the output of commands that passed:\n%s", stderr.String())
	}
}

func TestCheckFindsAShownDeviceThatIsntThePlugins(t *testing.T) {
	list := registry.Snapshot{Devices: []registry.Device{
		{ID: "s2", Driver: "plugin/tahoma", Endpoint: 2},
		{ID: "p1", Driver: "plugin/lan", Endpoint: 3},
		{ID: "s9", Driver: "plugin/tahoma", Endpoint: 4, Removed: true},
	}}
	if err := checkShown(list, []wire.HiddenPlugin{{Plugin: "tahoma", Shown: []string{"tahoma/s2"}}}); err != nil {
		t.Errorf("a plugin's own device: %v", err)
	}
	err := checkShown(list, []wire.HiddenPlugin{{Plugin: "tahoma", Shown: []string{"lan/p1", "tahoma/s9", "tahoma/s7"}}})
	for _, ref := range []string{"hardware/lan/p1", "hardware/tahoma/s9", "hardware/tahoma/s7"} {
		if err == nil || !strings.Contains(err.Error(), "ShowOnMatter has "+ref+",") {
			t.Errorf("%s: got %v", ref, err)
		}
	}
}

func TestCheckSaysWhichDevicesADeployHides(t *testing.T) {
	list := registry.Snapshot{Devices: []registry.Device{
		{ID: "s1", Driver: "plugin/tahoma", Endpoint: 2, Capabilities: []string{"position"}},
		{ID: "s2", Driver: "plugin/tahoma", Endpoint: 3, Capabilities: []string{"position"}},
		{ID: "s3", Driver: "plugin/tahoma", Endpoint: 4, Capabilities: []string{"position"}},
		// Matter has nothing to show of it, so it was never on the bridge.
		{ID: "s4", Driver: "plugin/tahoma", Endpoint: 5, Capabilities: []string{"link-quality"}},
	}}
	hidden := []wire.HiddenPlugin{{Plugin: "tahoma", Shown: []string{"tahoma/s2"}}}
	var out bytes.Buffer
	printHiding(&out, list, hidden, []string{"tahoma/s3"})
	if want := "A deploy hides hardware/tahoma/s1 from Matter,"; !strings.HasPrefix(out.String(), want) {
		t.Errorf("got %q, want %q", out.String(), want)
	}
	out.Reset()
	printHiding(&out, list, hidden, []string{"tahoma/s1", "tahoma/s3"})
	if out.Len() != 0 {
		t.Errorf("with nothing new to hide: %q", out.String())
	}
}

// A check names the hardware the host has never seen, and says a deploy refuses what's no plugin's.
func TestCheckSaysWhatTheHostHasNeverSeen(t *testing.T) {
	var b strings.Builder
	printUnseen(&b, registry.Snapshot{}, []wire.DeviceDeclaration{
		{Hardware: "simulator/porch-light"}, {Hardware: "hue/0x9"},
	})
	want := "Warning: the host has never seen hardware/simulator/porch-light, which is no plugin's, so a deploy " +
		"is refused until it reports\n" +
		"Warning: the host has never seen hardware/hue/0x9, so its line waits for it to report\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}

// A check counts a home's rules and plugins in words that fit one of each, as a new home has, and
// none or several.
func TestCheckCountsWhatAHomeHas(t *testing.T) {
	var b strings.Builder
	for _, m := range []wire.Manifest{
		{Rules: []wire.RuleInfo{{Name: "porch-at-dusk"}}, Plugins: []string{"hue"}},
		{Rules: []wire.RuleInfo{{Name: "porch-at-dusk"}, {Name: "fan-when-humid"}}},
	} {
		b.WriteString(homeIsFine(m) + "\n")
	}
	testkit.Golden(t, "check-fine", []byte(b.String()))
}
