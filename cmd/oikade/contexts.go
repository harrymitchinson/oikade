package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/host/api"
)

// tokenEnv is the variable with the token of a context saved without one, as CI's is.
const tokenEnv = "OIKADE_TOKEN"

// clientConfig is oikade's own settings: the hosts it has logged in to. It holds tokens,
// so only its owner may read it.
type clientConfig struct {
	// Current is the context commands use when they're given none.
	Current  string                 `json:"current,omitempty"`
	Contexts map[string]hostContext `json:"contexts,omitempty"`
}

// hostContext is one host's network API, as a login found it.
type hostContext struct {
	Address string `json:"address"`
	Pin     string `json:"pin"`
	// Token is empty for a context whose token comes from OIKADE_TOKEN.
	Token string `json:"token,omitempty"`
}

func configPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "oikade", "config.json"), nil
}

// loadConfig reads the config, which is empty if there's none. One that others can read is refused,
// as it may hold tokens that are as good as a login on the host.
func loadConfig() (clientConfig, error) {
	var cfg clientConfig
	path, err := configPath()
	if err != nil {
		return cfg, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return cfg, cli.Errorf("%s can be read by others, and holds tokens", path).WithHint("chmod 600 %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, cli.Wrap(err, "your contexts, in %s, aren't JSON oikade can read", path).
			WithHint("fix or delete it, and oikade login again")
	}
	return cfg, nil
}

// saveConfig writes the config whole, with mode 0600, so a crash leaves the old one or the new.
func saveConfig(cfg clientConfig) error {
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// The rename too, or a crash could lose a login whose code is spent.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// remote is a context's transport. One saved with no token, as CI's is, takes OIKADE_TOKEN, so a
// token meant for one host never goes to another.
func remote(c hostContext) api.Remote {
	token := c.Token
	if token == "" {
		token = os.Getenv(tokenEnv)
	}
	return api.Remote{Address: c.Address, Pin: c.Pin, Token: token}
}

// failing is a transport that can't be made, which says why when it's used.
type failing struct{ err error }

func (f failing) Dial(context.Context) (net.Conn, error) { return nil, f.err }

// runLogin trusts a host's network API by its pin, and saves it as the current context.
func runLogin(ctx context.Context, args []string) error {
	flags := newFlags("login")
	pin := flags.String("pin", "", "The host's pin, from oikade-host add.")
	code := flags.String("code", "",
		"The code from oikade-host add. Without one, the token comes from "+tokenEnv+".")
	name := flags.String("context", "", "What to call this host. Defaults to its name.")
	words := cli.Parse(flags, args)
	if len(words) != 1 || *pin == "" {
		return cli.UsageErrorf("oikade login takes the host's address and --pin").
			WithHint("oikade-host add client/NAME, on the host's machine, prints the line to run")
	}
	address := api.Address(words[0])
	if *name == "" {
		*name, _, _ = net.SplitHostPort(address)
	}
	// Read first: a code works once, so nothing after it may fail for want of a config.
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if old, ok := cfg.Contexts[*name]; ok && old.Address != address {
		return fmt.Errorf("there's already a context called %s, for %s: give this one another with --context",
			*name, old.Address)
	}
	saved := hostContext{Address: address, Pin: *pin}
	who := ""
	if *code != "" {
		resp, err := api.Call(ctx, api.Remote{Address: address, Pin: *pin}, api.Request{Type: api.TypeLogin, Code: *code})
		if err != nil {
			return err
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		saved.Token, who = resp.Token, resp.Client
	} else {
		if os.Getenv(tokenEnv) == "" {
			return fmt.Errorf("oikade login needs --code, or a token in %s", tokenEnv)
		}
		// Checked now, rather than at the first command.
		resp, err := api.Call(ctx, remote(saved), api.Request{Type: api.TypeInfo})
		if err != nil {
			return err
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
	}
	if cfg.Contexts == nil {
		cfg.Contexts = map[string]hostContext{}
	}
	cfg.Contexts[*name], cfg.Current = saved, *name
	if err := saveConfig(cfg); err != nil {
		if saved.Token == "" {
			return err
		}
		// The code is used up, so the token is all there is: say it rather than lose it.
		return fmt.Errorf("saving the login: %w. Your token for %s is %s: keep it in %s, "+
			"then run oikade login %s --pin %s", err, address, saved.Token, tokenEnv, address, *pin)
	}
	switch who {
	case "":
		fmt.Printf("Logged in to %s, with the token in %s. Commands use it as %s.\n", address, tokenEnv,
			contextRef(*name))
	default:
		fmt.Printf("Logged in to %s as %s. Commands use it as %s, unless you give --data-dir.\n", address, who,
			contextRef(*name))
	}
	return nil
}

// contextKind starts a context's ref, as in context/lab. A context is this machine's, not the host's,
// and its name is whatever oikade login was given, so it isn't one of ident's kinds, and its ref is
// its name as it was given, as --context and oikade list contexts have it.
const contextKind = "context"

// verbUse makes a context the current one.
const verbUse = "use"

func contextRef(name string) string { return contextKind + "/" + name }

// contextOf is the name of the context arg names by its ref, and false if arg isn't a context's ref.
func contextOf(arg string) (string, bool, error) {
	rest, ok := strings.CutPrefix(arg, contextKind+"/")
	if !ok {
		return "", false, nil
	}
	if rest == "" {
		return "", true, cli.UsageErrorf("%s isn't a context's ref: give one as context/NAME, as oikade list contexts "+
			"shows it", arg)
	}
	return rest, true, nil
}

// noContexts is the error for contexts this machine hasn't saved, and what became of the rest.
func noContexts(names []string, so string) error {
	refs := make([]string, len(names))
	for i, n := range names {
		refs[i] = contextRef(n)
	}
	msg := fmt.Sprintf("there's no %s on this machine", andList(refs))
	if so != "" {
		msg += ", so " + so
	}
	return cli.Errorf("%s", msg).WithHint("oikade list contexts lists them")
}

// hostless refuses --context and --data-dir for a command about this machine's contexts, which asks no
// host.
func hostless(flags *flag.FlagSet, what string) error {
	var target string
	flags.Visit(func(f *flag.Flag) {
		if f.Name == flagContext || f.Name == flagDataDir {
			target = f.Name
		}
	})
	if target != "" {
		return cli.UsageErrorf("--%s picks a host, and %s asks none", target, what)
	}
	return nil
}

// runUse makes a context the current one, which commands use when they're given no --context.
func runUse(_ context.Context, args []string) error {
	flags := newFlags(verbUse)
	asJSON := flags.Bool("json", false, "Print JSON, whose fields stay stable for scripts.")
	words := cli.Parse(flags, args)
	if len(words) != 1 {
		return cli.UsageErrorf("oikade use takes one context, such as context/lab")
	}
	name, ok, err := contextOf(words[0])
	switch {
	case err != nil:
		return err
	case !ok && !strings.Contains(words[0], "/"):
		return cli.UsageErrorf("oikade use takes context/NAME, not %s", words[0]).
			WithHint("oikade use context/%s", words[0])
	case !ok:
		return cli.UsageErrorf("oikade use takes context/NAME, not %s", words[0]).
			WithHint("oikade list contexts lists them")
	}
	ref := contextRef(name)
	cfg, err := loadConfig()
	if err != nil {
		return failedJSON(*asJSON, ref, err)
	}
	c, ok := cfg.Contexts[name]
	if !ok {
		return failedJSON(*asJSON, ref, noContexts([]string{name}, ""))
	}
	was := cfg.Current
	if was != name {
		cfg.Current = name
		if err := saveConfig(cfg); err != nil {
			return failedJSON(*asJSON, ref, err)
		}
	}
	warning := ""
	if c.Token == "" && os.Getenv(tokenEnv) == "" {
		warning = fmt.Sprintf("%s takes its token from %s, which isn't set, so the host refuses commands until it is",
			ref, tokenEnv)
	}
	switch {
	case *asJSON:
		return printJSON(std.out, changedJSON{OK: true, Ref: ref, Warning: warning})
	case was == name:
		std.out.Printf("Commands already use %s, at %s\n", ref, c.Address)
	default:
		std.out.Done("Commands use %s now, at %s, unless you give --context or --data-dir", ref, c.Address)
	}
	if warning != "" {
		std.err.Warn("%s", warning)
	}
	return nil
}

// removeContexts deletes contexts from this machine's config, and says what commands use now.
func removeContexts(names []string, asJSON bool) error {
	refs := make([]string, len(names))
	for i, n := range names {
		refs[i] = contextRef(n)
	}
	failed := func(err error) error {
		if asJSON {
			_ = printJSON(std.out, refsJSON{OK: false, Error: err.Error(), Refs: []string{}})
		}
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return failed(err)
	}
	var missing []string
	for _, n := range names {
		if _, ok := cfg.Contexts[n]; !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return failed(noContexts(missing, "nothing was removed"))
	}
	current := ""
	for _, n := range names {
		delete(cfg.Contexts, n)
		if cfg.Current == n {
			current, cfg.Current = n, ""
		}
	}
	if err := saveConfig(cfg); err != nil {
		return failed(err)
	}
	if asJSON {
		return printJSON(std.out, refsJSON{OK: true, Refs: refs})
	}
	printRemovedContexts(std.out, std.err, refs, current, len(cfg.Contexts) > 0)
	return nil
}

// printRemovedContexts says remove took refs off this machine and left the host alone, and, if one
// was current, where commands go now. others says some contexts are left.
func printRemovedContexts(out, stderr *cli.Printer, refs []string, current string, others bool) {
	for _, ref := range refs {
		out.Done("Removed %s from this machine, not its client from the host", ref)
	}
	if current != "" {
		out.Printf("%s was current, so commands go to this machine's host now\n", contextRef(current))
		if others {
			stderr.Hint("oikade use context/NAME picks another, as oikade list contexts names them")
		}
	}
	stderr.Hint("oikade remove client/NAME removes a client from the host, and its token stops working")
}
