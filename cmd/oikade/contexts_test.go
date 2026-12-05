package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/testkit"
)

func TestConfigIsPrivate(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := clientConfig{Current: "pi", Contexts: map[string]hostContext{
		"pi": {Address: "pi:8443", Pin: "sha256:00", Token: "oik_x"},
	}}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	path, _ := configPath()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("the config's mode is %o", mode)
	}
	if got, err := loadConfig(); err != nil || got.Contexts["pi"].Token != "oik_x" {
		t.Errorf("reading it back: %+v, %v", got, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "can be read by others") ||
		!strings.Contains(err.(*cli.Error).Hint, "chmod 600") {
		t.Errorf("a config others can read: %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".config-*")); len(leftovers) != 0 {
		t.Errorf("left %v behind", leftovers)
	}
}

func TestTargetChoosesTheHost(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(tokenEnv, "")
	pick := func(args ...string) api.Transport {
		fs := flag.NewFlagSet("status", flag.ContinueOnError)
		target := addTarget(fs)
		cli.Parse(fs, args)
		return api.Unexplained(target.transport())
	}
	if _, ok := pick().(api.Local); !ok {
		t.Error("with no config, a command should use this machine")
	}
	if err := saveConfig(clientConfig{Current: "pi", Contexts: map[string]hostContext{
		"pi":  {Address: "pi:8443", Pin: "sha256:01", Token: "oik_pi"},
		"lab": {Address: "lab:8443", Pin: "sha256:02"},
	}}); err != nil {
		t.Fatal(err)
	}
	if r, ok := pick().(api.Remote); !ok || r.Address != "pi:8443" || r.Token != "oik_pi" {
		t.Errorf("the current context: %#v", pick())
	}
	if r, ok := pick("--context", "lab").(api.Remote); !ok || r.Address != "lab:8443" {
		t.Errorf("--context: %#v", pick("--context", "lab"))
	}
	if _, ok := pick("--data-dir", "/var/lib/oikade").(api.Local); !ok {
		t.Error("--data-dir should mean this machine")
	}
	if _, ok := pick("--context", "nowhere").(failing); !ok {
		t.Error("an unknown context should fail")
	}
	t.Setenv(tokenEnv, "oik_ci")
	if r, _ := pick("--context", "lab").(api.Remote); r.Token != "oik_ci" {
		t.Errorf("a context with no token should take %s: %#v", tokenEnv, r)
	}
	if r, _ := pick().(api.Remote); r.Token != "oik_pi" {
		t.Errorf("%s went to a host with its own token: %#v", tokenEnv, r)
	}
}

// saveContexts saves home, current, lab and ci, in a config of the test's own.
func saveContexts(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(tokenEnv, "")
	if err := saveConfig(clientConfig{Current: "home", Contexts: map[string]hostContext{
		"home": {Address: "europa.local:8443", Pin: "sha256:9f2c41d0a7b3e8f6", Token: "oik_x"},
		"lab":  {Address: "10.0.0.4:8443", Pin: "sha256:0b7d5e2a91c4f3e8", Token: "oik_y"},
		"ci":   {Address: "10.0.0.5:8443", Pin: "sha256:1c8e6f3b02d5a4f9"},
	}}); err != nil {
		t.Fatal(err)
	}
}

// use makes a context current, and remove takes contexts off this machine, but none it doesn't have,
// and says that the host keeps their clients and where commands go now, plain and styled.
func TestUseAndRemoveContexts(t *testing.T) {
	for name, printer := range printers {
		saveContexts(t)
		var b bytes.Buffer
		for _, args := range []string{
			"use context/lab", "use context/lab", "use context/ci", "use context/lab", "use context/nowhere",
			"remove context/nowhere context/home",
			"remove context/lab", "list contexts", "remove context/home context/ci", "list contexts",
		} {
			out, errs, code := runOikade(t, printer, strings.Fields(args)...)
			_, _ = fmt.Fprintf(&b, "$ oikade %s\n%s--- stderr\n%sexit %d\n\n", args, out, errs, code)
		}
		testkit.Golden(t, "use-remove-contexts-"+name, b.Bytes())
	}
}

// use --json says the context it made current, and remove --json the contexts it removed, and each
// says how it failed in the same shape.
func TestUseAndRemoveContextsJSON(t *testing.T) {
	saveContexts(t)
	for _, step := range []struct {
		args, out string
		code      int
	}{
		{"use context/lab --json", `{"ok":true,"ref":"context/lab"}`, 0},
		{"use context/nowhere --json", `{"ok":false,"error":"there's no context/nowhere on this machine",` +
			`"ref":"context/nowhere"}`, 1},
		{"remove context/nowhere context/ci --json", `{"ok":false,"error":"there's no context/nowhere on this ` +
			`machine, so nothing was removed","refs":[]}`, 1},
		{"remove context/lab context/ci context/lab --json", `{"ok":true,"refs":["context/lab","context/ci"]}`, 0},
	} {
		out, errs, code := runOikade(t, cli.Plain, strings.Fields(step.args)...)
		if out != step.out+"\n" || code != step.code {
			t.Errorf("oikade %s exits %d:\n%s%s\nwant %d and %s", step.args, code, out, errs, step.code, step.out)
		}
	}
	cfg, err := loadConfig()
	if err != nil || cfg.Current != "" || len(cfg.Contexts) != 1 || cfg.Contexts["home"].Token != "oik_x" {
		t.Errorf("after removing the current context: %+v, %v", cfg, err)
	}
}

// use takes one context's ref, and remove takes contexts or clients but not both, and neither picks a
// host for a context. Each is a command typed wrong, which exits 2 and changes nothing.
func TestUseAndRemoveTakeAContext(t *testing.T) {
	saveContexts(t)
	var b bytes.Buffer
	for _, args := range []string{
		"use", "use lab", "use client/lab", "use context/lab context/ci", "use context/", "use context/lab --context ci",
		"remove context/", "remove client/old-laptop context/lab", "remove context/lab --context ci",
		"remove context/lab --data-dir /x", "status context/lab", "forget context/lab", "context use lab", "logout",
	} {
		_, errs, code := runOikade(t, cli.Plain, strings.Fields(args)...)
		_, _ = fmt.Fprintf(&b, "$ oikade %s\n%sexit %d\n\n", args, errs, code)
		if code != cli.ExitUsage {
			t.Errorf("oikade %s exits %d", args, code)
		}
	}
	testkit.Golden(t, "use-remove-usage-plain", b.Bytes())
	if cfg, err := loadConfig(); err != nil || cfg.Current != "home" || len(cfg.Contexts) != 3 {
		t.Errorf("a command typed wrong changed the contexts: %+v, %v", cfg, err)
	}
}

// A context's name is whatever oikade login was given, and its ref is that name, as oikade list contexts
// shows it, after context/.
func TestAContextsRefReadsBack(t *testing.T) {
	for _, name := range []string{"lab", "pi.home", "fe80::1%en0", "a/b", "50%25", "Mon Labo"} {
		got, ok, err := contextOf(contextRef(name))
		if !ok || err != nil || got != name || contextRef(name) != "context/"+name {
			t.Errorf("%q's ref, %s, reads back as %q, %v, %v", name, contextRef(name), got, ok, err)
		}
	}
	if _, ok, _ := contextOf("client/lab"); ok {
		t.Error("client/lab read as a context")
	}
}
