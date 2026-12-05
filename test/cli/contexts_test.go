package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// onLaptop runs oikade as a machine that reaches hosts only by the contexts in its config, and
// returns its stdout, with its stderr in the error if it fails.
func onLaptop(t *testing.T, config string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(oikade(t), args...)
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "OIKADE_TOKEN=")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%w: %s", err, stderr.String())
	}
	return stdout.String(), nil
}

// loginTo logs the laptop in to the host whose data is in data, as client/laptop, under context.
func loginTo(t *testing.T, config, data, context string) {
	t.Helper()
	out, err := run(t, binary(t, "oikade-host"), data, "", "add", "client/laptop", "--json", "--data-dir", data)
	if err != nil {
		t.Fatalf("oikade-host add: %v\n%s", err, out)
	}
	var added struct{ Code, Pin, Address string }
	if err := json.Unmarshal([]byte(out), &added); err != nil {
		t.Fatalf("reading oikade-host add: %v\n%s", err, out)
	}
	if out, err := onLaptop(t, config, "login", added.Address, "--pin", added.Pin, "--code", added.Code,
		"--context", context); err != nil {
		t.Fatalf("oikade login --context %s: %v\n%s", context, err, out)
	}
}

// A laptop logged in to two hosts switches back to the first with use, and status asks it, and
// removing the second leaves the first, and the second host's client.
func TestUseSwitchesBackAndRemoveDropsAContext(t *testing.T) {
	t.Parallel()
	laptop := t.TempDir()
	workshop := startHost(t, `[{"name": "kettle", "capabilities": ["on"]}]`, "--api-addr", "127.0.0.1:0")
	studio := startHost(t, `[{"name": "fountain", "capabilities": ["on"]}]`, "--api-addr", "127.0.0.1:0")
	loginTo(t, laptop, workshop, "workshop")
	loginTo(t, laptop, studio, "studio")

	asks := func(device, not string) {
		t.Helper()
		out, err := onLaptop(t, laptop, "status", "--json")
		if err != nil || !strings.Contains(out, device) || strings.Contains(out, not) {
			t.Errorf("oikade status, wanting %s: %v\n%s", device, err, out)
		}
	}
	asks("fountain", "kettle")
	if out, err := onLaptop(t, laptop, "use", "context/workshop", "--json"); err != nil ||
		out != `{"ok":true,"ref":"context/workshop"}`+"\n" {
		t.Errorf("oikade use context/workshop --json: %v\n%s", err, out)
	}
	asks("kettle", "fountain")

	if out, err := onLaptop(t, laptop, "remove", "context/studio", "--json"); err != nil ||
		out != `{"ok":true,"refs":["context/studio"]}`+"\n" {
		t.Errorf("oikade remove context/studio --json: %v\n%s", err, out)
	}
	out, err := onLaptop(t, laptop, "list", "contexts", "--json")
	var listed []struct {
		Name, Ref string
		Current   bool
	}
	if err == nil {
		err = json.Unmarshal([]byte(out), &listed)
	}
	if err != nil || len(listed) != 1 || listed[0].Ref != "context/workshop" || !listed[0].Current {
		t.Errorf("oikade list contexts --json after the remove: %v\n%s", err, out)
	}
	asks("kettle", "fountain")
	if out, err := run(t, oikade(t), studio, "", "list", "clients", "--data-dir", studio); err != nil ||
		!strings.Contains(out, "laptop") {
		t.Errorf("the studio's clients after the laptop removed its context: %v\n%s", err, out)
	}
}
