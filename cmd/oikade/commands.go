package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/cli"
	"oikade.dev/internal/control"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/flow"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/ident"
)

// target says which host a command is for.
type target struct {
	fs               *flag.FlagSet
	dataDir, context *string
}

// renamed keeps a flag that has a new name, so one typed from habit says it. A boolean takes no value.
func renamed(fs *flag.FlagSet, from, to string, boolean bool) {
	refuse := func(string) error { return fmt.Errorf("--%s is --%s now", from, to) }
	if boolean {
		fs.BoolFunc(from, "", refuse)
		return
	}
	fs.Func(from, "", refuse)
}

const (
	flagDataDir = "data-dir"
	flagContext = "context"
)

func addTarget(fs *flag.FlagSet) target {
	return target{
		fs:      fs,
		dataDir: fs.String(flagDataDir, cli.DefaultDataDir, "The host's data directory, on this machine."),
		context: fs.String(flagContext, "", "The host to reach over its network API, from oikade login."),
	}
}

// transport is --context, then the socket if --data-dir is given, then the current context, then the
// socket. A host it can't reach says so in the user's words.
func (t target) transport() api.Transport {
	transport, name := t.resolve()
	return api.Explained(transport, func(err error) error { return unreachable(transport, name, err) })
}

// explained is transport, and what to call the host it reaches, from one look at the config.
func (t target) explained() (api.Transport, string) {
	transport, name := t.resolve()
	return api.Explained(transport, func(err error) error { return unreachable(transport, name, err) }), name
}

func isDNS(err error) bool {
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

// unreachable is err, from dialing t, in the user's words, if it's one that a host out of reach
// gives. Anything else, such as a cancel, is as it was.
func unreachable(t api.Transport, name string, err error) error {
	if _, ok := errors.AsType[*cli.Error](err); ok {
		return err
	}
	switch t := t.(type) {
	case api.Local:
		socket := filepath.Join(t.DataDir, api.SocketName)
		switch {
		case errors.Is(err, os.ErrPermission):
			return cli.Wrap(err, "you may not reach %s: its socket, %s, is the host's user's", thisMachine, socket).
				WithHint("run it with sudo, or pass --context NAME for a host you've logged in to")
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
			return cli.Wrap(err, "no host is running on this machine with its data in %s", t.DataDir).
				WithHint("start one with oikade-host, pass --data-dir DIR for another, " +
					"or --context NAME for a host you've logged in to")
		}
	case api.Remote:
		if errors.Is(err, api.ErrOtherHost) {
			return cli.Wrap(err, "%s, at %s, isn't the host you logged in to: its key has another pin", name, t.Address).
				WithHint("oikade login it again, with the pin oikade-host add prints on it")
		}
		if _, isNet := errors.AsType[*net.OpError](err); isNet || isDNS(err) {
			return cli.Wrap(err, "couldn't reach %s, at %s", name, t.Address).
				WithHint("check the host is running there with --api-addr, and that this machine can reach it")
		}
	}
	return err
}

// thisMachine is what a command calls the host on this machine's socket.
const thisMachine = "this machine's host"

// resolve is transport, and what to call the host it reaches: its context's name, or thisMachine.
func (t target) resolve() (api.Transport, string) {
	given := false
	t.fs.Visit(func(f *flag.Flag) { given = given || f.Name == flagDataDir })
	if given && *t.context == "" {
		return api.Local{DataDir: *t.dataDir}, thisMachine
	}
	cfg, err := loadConfig()
	if err != nil {
		if *t.context != "" {
			return failing{err}, *t.context
		}
		// Asked for nothing, so this machine's host, but a broken config is still worth hearing about.
		_, _ = fmt.Fprintln(os.Stderr, "Warning: not using any context:", err)
		return api.Local{DataDir: *t.dataDir}, thisMachine
	}
	name := *t.context
	if name == "" {
		name = cfg.Current
	}
	if name == "" {
		return api.Local{DataDir: *t.dataDir}, thisMachine
	}
	c, ok := cfg.Contexts[name]
	if !ok {
		return failing{fmt.Errorf("there's no context called %s: oikade login makes one", name)}, name
	}
	return remote(c), name
}

func runTail(ctx context.Context, args []string) error {
	fs := newFlags("tail")
	target := addTarget(fs)
	since := fs.String("since", "", "Print the events from then first: a duration, a time of day or a date and time.")
	asJSON := fs.Bool("json", false, "Print a line of JSON for each event, whose fields stay stable for scripts.")
	refs, err := eventRefs("tail", cli.Parse(fs, args))
	if err != nil {
		return err
	}
	now := time.Now()
	filter := api.EventFilter{Refs: refStrings(refs)}
	if *since != "" {
		if filter.Since, _, err = parseWhen("--since", *since, now); err != nil {
			return err
		}
	}
	transport, host := target.explained()
	return tail(ctx, transport, host, filter, refs, *asJSON, now, std.out, std.err)
}

// tail follows a host's events onto stdout, those of refs if there are any, after the log's from
// filter.Since if it has one. It says on stderr once it's following, so that a quiet house doesn't
// look hung.
func tail(ctx context.Context, t api.Transport, host string, filter api.EventFilter, refs []named, asJSON bool,
	now time.Time, stdout, stderr io.Writer,
) error {
	opened := func() {
		_, _ = fmt.Fprintln(stderr, following(host, refs))
		// A ref that names nothing would otherwise follow in silence for good.
		for _, missing := range unrecorded(ctx, t, refs) {
			_, _ = fmt.Fprintln(stderr, missing)
		}
	}
	lines := &chronicle{p: printerOf(stdout), now: now, narrowed: len(refs) > 0}
	if asJSON {
		lines.json = json.NewEncoder(stdout)
	}
	if filter.Since.IsZero() {
		// What's happening now needs no heading to say it's today.
		lines.day = cli.Day(now, now)
	}
	return api.Tail(ctx, t, filter, opened, lines.add)
}

// eventLine is an event as tail prints it: its time, the ref of what it's about, what happened, and
// its cause, dimmed: "14:02:07  hardware/ewelink/1000a1b2c3/on  true  was false".
func eventLine(p *cli.Printer, e api.Event) string {
	what, cause := describe(e)
	line := []string{e.Time.Local().Format("15:04:05")}
	if e.Ref != "" {
		line = append(line, e.Ref)
	}
	line = append(line, what)
	if cause != "" {
		line = append(line, p.Dim(cause))
	}
	return strings.Join(line, "  ")
}

// describe is what an event says happened, and what caused it, if it says.
func describe(e api.Event) (what, cause string) {
	value := func(v any) string { return or(valueText(e.Capability, v), "nothing") }
	switch e.Type {
	case api.EventChange:
		if e.Previous != nil {
			cause = "was " + value(e.Previous)
		}
		if e.Value == nil {
			return "unknown", cause
		}
		return value(e.Value), cause
	case api.EventRule:
		return runResult(e.Result), ""
	case api.EventPause:
		return e.Message, ""
	case api.EventWrite:
		if e.By != "" {
			cause = "by " + e.By
		}
		return "wrote " + value(e.Value), cause
	case api.EventRefused:
		return "refused a Matter write of " + value(e.Value), e.Message
	case api.EventDeploy:
		return "deployed version " + cli.ShortVersion(e.Message), ""
	case api.EventAvailability:
		if e.Message == api.AvailabilityOnline {
			return "came back online", e.Result
		}
		return "went offline", e.Result
	case api.EventPlugin:
		if e.Message == "" {
			return "no longer has a problem", ""
		}
		return "has a problem: " + e.Message, ""
	case api.EventMatter:
		if e.Value != nil {
			cause = "fabric " + valueText("", e.Value)
		}
		return e.Message, cause
	case api.EventSignal:
		if e.Previous != nil {
			cause = "was " + value(e.Previous)
		}
		return value(e.Value), cause
	case api.EventForget:
		return "forgotten", ""
	case api.EventCall:
		if e.Result != "" {
			return "called " + e.Message + " and it failed", e.Result
		}
		if e.Value != nil {
			cause = "got " + callResult(e.Value)
		}
		return "called " + e.Message, cause
	case api.EventProcess:
		return "automations " + e.Message, ""
	}
	// An event of a type this oikade doesn't know, which a host may have kept from before.
	return e.Type, e.Message
}

// callResult is what a flow's outside call returned, on one line: a value as it is, and anything
// with parts as JSON.
func callResult(v any) string {
	switch v.(type) {
	case bool, string, float64:
		return valueText("", v)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// runResult is how a rule's run ended, in words.
func runResult(result string) string {
	switch result {
	case engine.ResultSucceeded:
		return "ran"
	case engine.ResultFailed:
		return "ran and failed"
	case engine.ResultCancelled:
		return "was cancelled"
	case engine.ResultBusy:
		return "didn't run: it was still running"
	case engine.ResultConditionFalse:
		return "didn't run: its condition was false"
	case engine.ResultConditionError:
		return "didn't run: its condition couldn't be read"
	case engine.ResultMissed:
		return "missed its time"
	case flow.ResultGaveUp:
		return "gave up: it woke too late to carry on"
	case flow.ResultDropped:
		return "was dropped: its code changed under it"
	}
	return strings.ReplaceAll(result, "_", " ")
}

func runSet(ctx context.Context, args []string) error {
	fs := newFlags("set")
	target := addTarget(fs)
	asJSON := fs.Bool("json", false, "Print JSON, whose fields stay stable for scripts.")
	words := cli.Parse(fs, args)
	if len(words) > 0 && strings.HasPrefix(words[0], "secret/") {
		return cli.UsageErrorf("oikade set takes a capability's ref and its value, and a secret is one of your values now").
			WithHint("%s", valuesHint)
	}
	var device, name string
	var err error
	switch {
	case len(words) == 2:
		if device, name, err = capabilityOf(words[0]); err != nil {
			return err
		}
	case len(words) == 3 && strings.HasPrefix(words[0], string(ident.Hardware)+"/") && !strings.Contains(words[1], "/"):
		return cli.UsageErrorf("oikade set takes a capability's ref and its value").
			WithHint("oikade set %s/%s %s", words[0], words[1], words[2])
	default:
		return cli.UsageErrorf("oikade set takes a capability's ref and its value")
	}
	value, err := valueOf(device, name, words[1])
	if err != nil {
		return err
	}
	ref := ident.CapabilityRef(device, name)
	_, _ = fmt.Fprintf(os.Stderr, "Setting %s to %v\n", ref, value)
	resp, err := api.Call(ctx, target.transport(), api.Request{
		Type: api.TypeSet, Device: device, Capability: name, Value: value,
	})
	if err != nil {
		return failedJSON(*asJSON, ref.String(), err)
	}
	said := outcome(device, name, value, resp.Outcome)
	if resp.Error == "" && resp.Outcome != nil && !took(name, *resp.Outcome, value) {
		// Something holds it at another value, so the set didn't do what was asked.
		resp.Error = said
	}
	if resp.Error != "" && resp.Outcome != nil {
		// Held elsewhere, or by a Safety rule, which the host refused the set for: say what lets go.
		if *asJSON {
			_ = finished(resp, ref.String(), true, "", false)
		}
		return cli.Errorf("%s", resp.Error).WithHint("%s", heldHint(ref.String(), *resp.Outcome))
	}
	// A value that hasn't answered isn't a change, so it gets no ✓, and isn't a failure either.
	return finished(resp, ref.String(), *asJSON, said, resp.Outcome != nil)
}

// heldHint says what lets go of a capability something holds at another value: pausing the rule
// that holds it, its release for a Safety claim, which a pause keeps, or waiting out its limits.
func heldHint(ref string, c api.Capability) string {
	for _, claim := range c.Claims {
		if !claim.Winner {
			continue
		}
		if k, _, err := ident.ParseRef(claim.Source); err == nil && (k == ident.Case || k == ident.Flow) {
			if claim.Level == "Safety" {
				return fmt.Sprintf("a Safety claim ends only when its rule releases it, as a pause keeps it: "+
					"oikade status %s says what it's waiting for", claim.Source)
			}
			return fmt.Sprintf("oikade pause %s lets go of it until you resume it", claim.Source)
		}
	}
	// A device's range and gamut don't let go.
	if c.Limit != "" && c.Limit != control.RangeMin.String() && c.Limit != control.RangeMax.String() &&
		c.Limit != control.Gamut.String() {
		return fmt.Sprintf("its limits let go when they're done: oikade status %s says when", ref)
	}
	return fmt.Sprintf("oikade status %s says why", ref)
}

// stuck is whether a capability took the value asked of it, or the driver's rounding of it.
func stuck(name string, got, asked any) bool {
	return fmt.Sprint(got) == fmt.Sprint(asked) || rounded(name, got, asked)
}

// took is whether a set left a capability where it asked, as far as the device goes: at the value,
// the driver's rounding of it, the end of the device's range on the value's side, or, for a colour,
// the nearest the light shows.
func took(name string, c api.Capability, asked any) bool {
	if stuck(name, c.Value, asked) {
		return true
	}
	if shown, ok := colorValue(c.Value); ok && !shown.White && c.Limit == control.Gamut.String() {
		return true
	}
	got, ok := ranged(name, c.Value)
	a, ok2 := ranged(name, asked)
	switch {
	case !ok || !ok2:
		return false
	case c.Limit == control.RangeMax.String():
		return a > got
	case c.Limit == control.RangeMin.String():
		return a < got
	}
	return false
}

// ranged is a value as the number a device's range holds: for a colour, a white's kelvin.
func ranged(name string, v any) (float64, bool) {
	if name == capability.Color {
		c, ok := colorValue(v)
		return c.Kelvin, ok && c.White
	}
	f, ok := v.(float64)
	return f, ok
}

// colorValue reads a colour as the host sends it, White(2700) or HS(230, 70).
func colorValue(v any) (capability.LightColor, bool) {
	s, _ := v.(string)
	c, err := capability.ParseColor(s)
	return c, err == nil
}

// outcome says what a set left the capability at, and why, rather than what it asked for.
func outcome(device, name string, asked any, c *api.Capability) string {
	if c == nil {
		return fmt.Sprintf("%s hasn't answered yet: oikade status %s shows it when it does",
			ident.CapabilityRef(device, name), ident.DeviceRef(device))
	}
	is := fmt.Sprintf("%s is %v", ident.CapabilityRef(device, name), or(valueText(name, c.Value), "-"))
	if !stuck(name, c.Value, asked) {
		is += ", not " + valueText(name, asked)
	}
	switch c.Level {
	case "":
		if l := limited(*c); l != "" {
			return is + ": " + l
		}
		return is
	case control.NameNone:
		if l := limited(*c); l != "" {
			return is + ": " + nothingSets + ", " + l
		}
		return is + ": " + nothingSets
	}
	for _, claim := range c.Claims {
		if claim.Winner {
			is += fmt.Sprintf(": %s holds it", lineName(claim))
			if claim.Expires != nil {
				is += " until " + claim.Expires.Local().Format("15:04")
			}
			if l := limited(*c); l != "" {
				is += ", " + l
			}
			return is
		}
	}
	is += ": no line applies, so its Default wins"
	if l := limited(*c); l != "" {
		is += ", " + l
	}
	return is
}

// rounded reports whether a number the device reported is the one asked for, as a driver rounds it:
// brightness 33 comes back as 33.1. A colour is near the one asked, or, asked a white, that white as
// a light without colour temperature shows it.
func rounded(name string, reported, asked any) bool {
	if name == capability.Color {
		r, ok := colorValue(reported)
		a, ok2 := colorValue(asked)
		shown := capability.ForLight([]string{capability.Hue}, a)
		return ok && ok2 && (capability.NearColor(r, a) || capability.NearColor(r, shown))
	}
	r, ok := reported.(float64)
	a, ok2 := asked.(float64)
	return ok && ok2 && capability.Near(name, r, a)
}

// parseValue reads a value from the command line: a bool, a number or a string. valueOf checks it
// suits the capability, as the host does again.
func parseValue(s string) any {
	switch s {
	case "true", "on":
		return true
	case "false", "off":
		return false
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n
	}
	return s
}

func runPause(ctx context.Context, args []string, pause bool) error {
	name, kind, did := "resume", api.TypeResume, "Resumed"
	if pause {
		name, kind, did = "pause", api.TypePause, "Paused"
	}
	fs := newFlags(name)
	target := addTarget(fs)
	asJSON := fs.Bool("json", false, "Print JSON, whose fields stay stable for scripts.")
	allow := fs.Bool("allow-safety", false,
		"Pause a safety line, a case above its decision's override line. Its claims stay.")
	words := cli.Parse(fs, args)
	if len(words) == 3 {
		if n, err := parseNamed(words[0]); err == nil && n.kind == ident.Device && len(n.parts) == 1 {
			ref := ident.CaseRef(n.parts[0], words[1], words[2])
			if _, _, err := ident.ParseRef(ref.String()); err != nil {
				return err
			}
			return cli.UsageErrorf("a case is one ref: oikade %s %s", name, ref)
		}
	}
	if len(words) != 1 {
		return cli.UsageErrorf("oikade %s takes one rule's ref, a case's, such as case/hue/0x2/on/night, "+
			"a flow's, such as flow/morning, or a scene's, such as scene/film", name)
	}
	rule := words[0]
	if err := ruleOf(name, rule); err != nil {
		return err
	}
	resp, err := api.Call(ctx, target.transport(), api.Request{Type: kind, Rule: rule, AllowSafety: *allow})
	if !strings.Contains(rule, "/") {
		// A rule's name on its own is a command typed wrong, whether or not the host is there to
		// answer it with the rule's ref, as it does when one has that name.
		why := fmt.Sprintf("%s isn't a rule's ref: oikade %s takes a case's, case/PLUGIN/ID/CAPABILITY/CASE, "+
			"a flow's, flow/FLOW, or a scene's, scene/SCENE", rule, name)
		if err == nil && resp.Error != "" {
			why = resp.Error
		}
		return failedJSON(*asJSON, rule, cli.UsageErrorf("%s", why))
	}
	if err != nil {
		return failedJSON(*asJSON, rule, err)
	}
	if resp.NeedsAllowSafety {
		fmt.Fprintln(os.Stderr, "Pass --allow-safety to pause it anyway.")
	}
	return finished(resp, rule, *asJSON, paused(did, rule, resp), true)
}

// paused says what a pause or a resume did to the rule's claims.
func paused(did, rule string, resp api.Response) string {
	what := rule
	if len(resp.In) > 0 {
		what += ", in " + andList(resp.In)
	}
	if did != "Paused" {
		return fmt.Sprintf("%s %s: it runs again, and claims as it does", did, what)
	}
	message := fmt.Sprintf("%s %s. It had no claims to end", did, what)
	if len(resp.Ended) > 0 {
		message = fmt.Sprintf("%s %s, and ended its claims on %s", did, what, strings.Join(resp.Ended, ", "))
	}
	if len(resp.Kept) > 0 {
		message += fmt.Sprintf(". It keeps its Safety claims on %s, which only a release ends", strings.Join(resp.Kept, ", "))
	}
	return message
}

// printerOf is w as a printer: w itself if it's one, or a plain one, as a test's buffer is.
func printerOf(w io.Writer) *cli.Printer {
	if p, ok := w.(*cli.Printer); ok {
		return p
	}
	return cli.Plain(w, 0)
}

// changedJSON is what a verb that changes one thing prints under --json: whether it did, and why not,
// the ref it acted on, and what became of it. forget and remove, which take several, print refsJSON.
type changedJSON struct {
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Warning string            `json:"warning,omitempty"`
	Ref     string            `json:"ref"`
	Outcome *api.Capability   `json:"outcome,omitempty"`
	Ended   []string          `json:"ended,omitempty"`
	Kept    []string          `json:"kept,omitempty"`
	Window  *api.MatterWindow `json:"window,omitempty"`
	Result  string            `json:"result,omitempty"`
}

// failedJSON prints that a verb that changes ref failed, under --json, as when the host is out of
// reach, and returns err.
func failedJSON(asJSON bool, ref string, err error) error {
	if asJSON {
		_ = printJSON(std.out, changedJSON{Error: err.Error(), Ref: ref})
	}
	return err
}

// finished prints how a request to change ref ended: its JSON, or message, on a ✓ line if it changed
// something.
func finished(resp api.Response, ref string, asJSON bool, message string, changed bool) error {
	if asJSON {
		out := changedJSON{
			OK: resp.Error == "", Error: resp.Error, Warning: resp.Warning, Ref: ref,
			Outcome: resp.Outcome, Ended: resp.Ended, Kept: resp.Kept,
		}
		if err := printJSON(std.out, out); err != nil {
			return err
		}
	} else {
		switch {
		case resp.Error != "":
		case changed:
			std.out.Done("%s", message)
		default:
			std.out.Println(message)
		}
		if resp.Warning != "" {
			std.err.Warn("%s", resp.Warning)
		}
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}
