package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/testkit"
)

// thursday is now, in these tests: the afternoon of Thursday 19 November 2026, on this machine.
var thursday = time.Date(2026, 11, 19, 14, 0, 0, 0, time.Local)

// A WHEN is how long ago, a time of day, which is the last one, or a date and time. Anything else is
// a command typed wrong.
func TestWhenTakesADurationATimeOfDayOrADateAndTime(t *testing.T) {
	local := func(y int, m time.Month, d, h, mi, s int) time.Time {
		return time.Date(y, m, d, h, mi, s, 0, time.Local)
	}
	for s, want := range map[string]time.Time{
		"24h":                  thursday.Add(-24 * time.Hour),
		"90m":                  thursday.Add(-90 * time.Minute),
		"1h30m":                thursday.Add(-90 * time.Minute),
		"3d":                   local(2026, 11, 16, 14, 0, 0),
		"03:00":                local(2026, 11, 19, 3, 0, 0),
		"14:00":                thursday,
		"03:00:30":             local(2026, 11, 19, 3, 0, 30),
		"15:00":                local(2026, 11, 18, 15, 0, 0), // not yet today, so yesterday's
		"2026-11-18 03:00":     local(2026, 11, 18, 3, 0, 0),
		"2026-11-18 03:00:05":  local(2026, 11, 18, 3, 0, 5),
		"2026-11-18T03:00":     local(2026, 11, 18, 3, 0, 0),
		"2026-11-18":           local(2026, 11, 18, 0, 0, 0),
		"2026-11-18T03:00:00Z": time.Date(2026, 11, 18, 3, 0, 0, 0, time.UTC),
	} {
		got, ofDay, err := parseWhen("--since", s, thursday)
		if err != nil || !got.Equal(want) || ofDay != (len(s) > 2 && s[2] == ':') {
			t.Errorf("%q is %s, of a day %t, %v, want %s", s, got, ofDay, err, want)
		}
	}
	for _, s := range []string{
		"", "yesterday", "0h", "-2h", "0d", "25:00", "3 days", "2026-13-01", "18/11/2026", "3", "noon", "03:00 2026-11-18",
	} {
		_, _, err := parseWhen("--since", s, thursday)
		if e, ok := errors.AsType[*cli.Error](err); !ok || !e.Usage || !strings.HasPrefix(e.Message, "--since "+s) {
			t.Errorf("%q: %v, want it refused as --since typed wrong", s, err)
		}
	}
	for _, args := range [][]string{
		{"history", "--since", "tomorrow"}, {"history", "--until", "later"}, {"tail", "--since", "soon"},
		{"history", "--since", "2h", "--until", "3h"},
	} {
		if _, errs, code := runOikade(t, cli.Plain, args...); code != cli.ExitUsage || !strings.HasPrefix(errs, "Error: --") {
			t.Errorf("oikade %s exits %d: %s", strings.Join(args, " "), code, errs)
		}
	}
	// An --until before a --since nobody gave says what that --since is, and what to do.
	_, errs, code := runOikade(t, cli.Plain, "history", "--until", "3d")
	if code != cli.ExitUsage || !strings.Contains(errs, "--until 3d is before --since, which is 24h ago unless you say") ||
		!strings.Contains(errs, "Hint: give --since WHEN too") {
		t.Errorf("oikade history --until 3d exits %d: %s", code, errs)
	}
}

// An --until time of day is the last one, as --since's is, unless that's before --since: then it's
// the next one, so that a morning and an afternoon are one day's window.
func TestUntilATimeOfDayComesAfterSince(t *testing.T) {
	for _, c := range []struct{ since, until string }{{"10:00", "16:00"}, {"22:00", "23:30"}, {"23:00", "01:00"}} {
		dir, queries := aHost(t, api.EventLog{}, nil, api.Status{})
		_, errs, code := runOikade(t, cli.Plain, "history", "--json", "--data-dir", dir,
			"--since", c.since, "--until", c.until)
		if code != 0 {
			t.Fatalf("from %s to %s exits %d: %s", c.since, c.until, code, errs)
		}
		q, err := url.ParseQuery(queries()[0])
		if err != nil {
			t.Fatal(err)
		}
		f, err := api.ParseEventFilter(q)
		if err != nil {
			t.Fatal(err)
		}
		// Whatever the time is now, it's those times of day, the second less than a day after the first,
		// and the first already been.
		if f.Since.Local().Format("15:04") != c.since || f.Until.Local().Format("15:04") != c.until ||
			!f.Until.After(f.Since) || f.Until.Sub(f.Since) > 25*time.Hour || f.Since.After(time.Now()) {
			t.Errorf("from %s to %s asked for %s to %s", c.since, c.until, f.Since.Local(), f.Until.Local())
		}
	}
}

// history, tail and status take what they're about by its ref, a device by its hardware's, and the
// Matter bridge as matter. What isn't one, or has no events, is a command typed wrong.
func TestHistoryTakesRefs(t *testing.T) {
	want := []string{
		"hardware/hue/0x2", "hardware/hue/0x2/on", "matter", "device/shed-fan", "room/hall", "room/hall/on",
		"case/hue/0x2/on/dusk", "flow/morning", "plugin/overkiz",
	}
	got, err := eventRefs("history", want)
	if err != nil || !slices.Equal(refStrings(got), want) {
		t.Errorf("refs %q, %v, want %q", refStrings(got), err, want)
	}
	for arg, want := range map[string]string{
		"secret/token":      "isn't a ref",
		"client/laptop":     "client/laptop has no events",
		"group/lamps":       "group/lamps has no events",
		"porch-light":       "isn't a ref: a device's is its hardware's, such as hardware/hue/0x2",
		"command":           "isn't a ref: a device's is its hardware's",
		"hardware/hue":      "isn't a ref",
		"Porch Light":       "isn't a ref",
		"lamp/porch":        "isn't a ref",
		"flow/morning/late": "isn't a ref",
	} {
		_, err := eventRefs("history", []string{arg})
		if e, ok := errors.AsType[*cli.Error](err); !ok || !e.Usage || !strings.Contains(e.Message, want) {
			t.Errorf("%s: %v, want %q, as a command typed wrong", arg, err, want)
		}
	}
	for _, command := range []string{"history", "tail"} {
		if _, errs, code := runOikade(t, cli.Plain, command, "client/laptop"); code != cli.ExitUsage ||
			!strings.Contains(errs, "Hint: oikade "+command+" takes a device") {
			t.Errorf("oikade %s client/laptop exits %d: %s", command, code, errs)
		}
	}
}

// aHost is a host whose event log is log and events, sent whatever a request narrows it to, whose
// status is st, and whose tail ends at once. asked is the queries of the requests for its log.
func aHost(t *testing.T, log api.EventLog, events []api.Event, st api.Status) (dir string, asked func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "oik") //nolint:usetesting // a Unix socket's path has to fit in about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, api.SocketName))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var queries []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api.Prefix+"/events", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", api.StreamContentType)
		out := json.NewEncoder(w)
		_ = out.Encode(log)
		for _, e := range events {
			_ = out.Encode(e)
		}
		_ = out.Encode(api.LogEnd(""))
	})
	mux.HandleFunc("GET "+api.Prefix+"/tail", func(w http.ResponseWriter, _ *http.Request) {
		// Listening, and then gone, as a host that stops is.
		w.Header().Set("Content-Type", api.StreamContentType)
		_ = json.NewEncoder(w).Encode(api.Event{})
	})
	mux.HandleFunc("GET "+api.Prefix+"/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", api.ContentType)
		_ = json.NewEncoder(w).Encode(api.Response{Status: &st})
	})
	host := &http.Server{Handler: mux}
	go func() { _ = host.Serve(l) }()
	t.Cleanup(func() { _ = host.Close() })
	return dir, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(queries)
	}
}

// aNight is what the porch light did overnight, as the host sends a history of it: a deploy the
// evening before, the dusk case turning it on, a controller turning it off, the light dropping off
// and coming back, and the morning flow.
func aNight() []api.Event {
	at := func(day, h, m, s int) time.Time { return time.Date(2026, 11, day, h, m, s, 0, time.Local) }
	const light, on, brightness = "hardware/hue/0x2", "on", "brightness"
	wrote := func(t time.Time, name string, value any, by string) api.Event {
		return api.Event{Time: t, Type: api.EventWrite, Ref: light + "/" + name, Capability: name, Value: value, By: by}
	}
	changed := func(t time.Time, name string, value, previous any) api.Event {
		return api.Event{
			Time: t, Type: api.EventChange, Ref: light + "/" + name, Capability: name, Value: value, Previous: previous,
		}
	}
	went := func(t time.Time, message, why string) api.Event {
		return api.Event{Time: t, Type: api.EventAvailability, Ref: light, Message: message, Result: why}
	}
	return []api.Event{
		{Time: at(18, 16, 20, 3), Type: api.EventDeploy, Message: "f113018fb81c06e4d5fa3500102bfbc4"},
		{Time: at(18, 16, 20, 4), Type: api.EventProcess, Message: "connected"},
		wrote(at(18, 16, 41, 0), on, true, "case/hue/0x2/on/dusk"),
		changed(at(18, 16, 41, 1), on, true, false),
		wrote(at(18, 23, 5, 12), on, false, "matter"),
		changed(at(18, 23, 5, 12), on, false, true),
		went(at(19, 3, 0, 40), api.AvailabilityOffline, "no answer on the LAN"),
		went(at(19, 3, 2, 9), api.AvailabilityOnline, ""),
		wrote(at(19, 7, 0, 0), brightness, 40.0, "flow/morning"),
		changed(at(19, 7, 0, 1), brightness, 40.0, 100.0),
		{Time: at(19, 9, 30, 0), Type: api.EventProcess, Message: "disconnected"},
	}
}

// aNoisyEvening is a pool's water temperature sitting between 8.9 and 9°C, among other events: runs
// of its changes folded, and ended by a gap, a write, a rule's write to another device, its device
// going offline and midnight.
func aNoisyEvening() []api.Event {
	at := func(day, h, m, s int) time.Time { return time.Date(2026, 11, day, h, m, s, 0, time.Local) }
	const pump, lamp, sensor = "ewelink-lan/1002a9b9e2", "hue/0x2", "hue/0x5"
	changed := func(t time.Time, device, name string, value, previous any) api.Event {
		return api.Event{Time: t, Type: api.EventChange, Device: device, Ref: "hardware/" + device + "/" + name,
			Capability: name, Value: value, Previous: previous}
	}
	wrote := func(t time.Time, device, name string, value any, by string) api.Event {
		return api.Event{Time: t, Type: api.EventWrite, Device: device, Ref: "hardware/" + device + "/" + name,
			Capability: name, Value: value, By: by}
	}
	water := func(t time.Time, value, previous float64) api.Event {
		return changed(t, pump, "temperature", value, previous)
	}
	went := func(t time.Time, message string) api.Event {
		return api.Event{Time: t, Type: api.EventAvailability, Device: pump, Ref: "hardware/" + pump, Message: message}
	}
	return []api.Event{
		water(at(18, 20, 23, 59), 9, 8.9),
		water(at(18, 20, 24, 4), 8.9, 9),
		water(at(18, 20, 24, 9), 9, 8.9),
		changed(at(18, 20, 24, 10), sensor, "temperature", 21.06, 21.1),
		water(at(18, 20, 24, 14), 8.9, 9),
		changed(at(18, 20, 24, 25), sensor, "occupied", true, false),
		water(at(18, 20, 24, 39), 9, 8.9),
		changed(at(18, 20, 24, 50), sensor, "occupied", false, true),
		water(at(18, 20, 25, 14), 8.9, 9),
		// Over foldGap since the last.
		water(at(18, 20, 40, 0), 9, 8.9),
		water(at(18, 20, 41, 0), 8.9, 9),
		changed(at(18, 21, 0, 0), lamp, "brightness", 40.0, 100.0),
		changed(at(18, 21, 0, 30), lamp, "brightness", 45.0, 40.0),
		wrote(at(18, 21, 1, 0), lamp, "brightness", 60.0, "flow/evening"),
		changed(at(18, 21, 1, 1), lamp, "brightness", 60.0, 45.0),
		water(at(18, 22, 0, 0), 9, 8.9),
		water(at(18, 22, 1, 0), 8.9, 9),
		wrote(at(18, 22, 1, 30), lamp, "on", true, "case/hue/0x2/on/evening"),
		changed(at(18, 22, 1, 31), lamp, "on", true, false),
		water(at(18, 22, 2, 0), 9, 8.9),
		water(at(18, 22, 3, 0), 8.9, 9),
		water(at(18, 23, 50, 0), 9, 8.9),
		water(at(18, 23, 51, 0), 8.9, 9),
		went(at(18, 23, 52, 0), api.AvailabilityOffline),
		went(at(18, 23, 53, 0), api.AvailabilityOnline),
		water(at(18, 23, 54, 0), 9, 8.9),
		water(at(18, 23, 58, 0), 8.9, 9),
		water(at(19, 0, 2, 0), 9, 8.9),
		water(at(19, 0, 3, 0), 8.9, 9),
	}
}

// oikade history prints each line once nothing more can fold into it, not when the log ends, so a
// long history starts at once.
func TestHistoryPrintsALineOnceItsRunEnds(t *testing.T) {
	var out bytes.Buffer
	lines := &chronicle{p: cli.Plain(&out, 80), now: thursday, fold: true}
	events := aNoisyEvening()
	for _, e := range events[:11] {
		if err := lines.add(e); err != nil {
			t.Fatal(err)
		}
	}
	// The first run ended at the gap before 20:40, and the second may yet go on.
	want := "Wed 18 Nov, yesterday\n" +
		"20:23:59–20:25:14  hardware/ewelink-lan/1002a9b9e2/temperature  8.9–9°C, 6 changes  was 8.9°C, last 8.9°C\n" +
		"20:24:10  hardware/hue/0x5/temperature  21.06°C  was 21.1°C\n" +
		"20:24:25  hardware/hue/0x5/occupied  true  was false\n" +
		"20:24:50  hardware/hue/0x5/occupied  false  was true\n"
	if out.String() != want {
		t.Errorf("printed:\n%s\nwant:\n%s", out.String(), want)
	}
	last := "20:40:00–20:41:00  hardware/ewelink-lan/1002a9b9e2/temperature  8.9–9°C, 2 changes  was 8.9°C, last 8.9°C\n"
	if err := lines.flush(); err != nil || out.String() != want+last {
		t.Errorf("after flush, %v:\n%s", err, out.String())
	}
}

// oikade history prints a line an event under a heading for each day, with the home's own dimmed
// when it's of some refs, says where the log starts if that's after --since, and, with nothing to
// show, says so and what would fill it.
func TestHistoryLooksTheSame(t *testing.T) {
	porch := []named{{ref: "hardware/hue/0x2", kind: "device", parts: []string{"hue/0x2"}}}
	typo := []named{{ref: "hardware/hue/0x20", kind: "device", parts: []string{"hue/0x20"}}}
	flow := []named{{ref: "flow/evening", kind: "flow", parts: []string{"evening"}}}
	since, longAgo, anHourAgo := thursday.Add(-24*time.Hour), thursday.Add(-264*time.Hour), thursday.Add(-time.Hour)
	st := api.Status{
		Devices: []api.Device{{Hardware: "hue/0x2", Ref: "hardware/hue/0x2", Room: "porch",
			Capabilities: []api.Capability{{Name: "on"}}}},
		Rules: []api.Rule{{Name: "morning", Ref: "flow/morning"}},
	}
	started := api.EventLog{Start: since.Add(-72 * time.Hour)}
	for _, c := range []struct {
		name   string
		h      history
		log    api.EventLog
		events []api.Event
	}{
		{"device", history{refs: porch, filter: api.EventFilter{Since: since}}, started, aNight()},
		{"everything", history{filter: api.EventFilter{Since: since}}, started, aNight()},
		{"folds", history{filter: api.EventFilter{Since: since}}, started, aNoisyEvening()},
		{"log-starts-later", history{refs: porch, filter: api.EventFilter{Since: longAgo}}, started, aNight()},
		// Only the home's own events came, so there's nothing of the device to show.
		{"empty-typo", history{refs: typo, filter: api.EventFilter{Since: since}}, started, aNight()[:2]},
		{"empty-rule", history{refs: flow, filter: api.EventFilter{Since: since, Until: anHourAgo}}, started, nil},
		{"empty-on-record", history{refs: porch, filter: api.EventFilter{Since: longAgo}}, started, nil},
		{"empty-quiet", history{refs: porch, filter: api.EventFilter{Since: since}}, started, nil},
		{"empty-log", history{filter: api.EventFilter{Since: since}}, api.EventLog{}, nil},
	} {
		dir, _ := aHost(t, c.log, c.events, st)
		for name, printer := range printers {
			for _, width := range []int{80, 120} {
				var out, errs bytes.Buffer
				h := c.h
				h.t, h.host, h.now = api.Local{DataDir: dir}, thisMachine, thursday
				if err := h.print(t.Context(), printer(&out, width), printer(&errs, width)); err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				out.WriteString("--- stderr\n")
				out.Write(errs.Bytes())
				testkit.Golden(t, fmt.Sprintf("history-%s-%s-%d", c.name, name, width), out.Bytes())
			}
		}
	}
}

// history --json is a line of JSON an event, as the host sent it, and no lines for none. It asks the
// host for what it was asked for.
func TestHistoryAsJSONIsALineAnEvent(t *testing.T) {
	dir, asked := aHost(t, api.EventLog{}, aNight(), api.Status{})
	out, errs, code := runOikade(t, cli.Plain, "history", "hardware/hue/0x2", "flow/morning",
		"--since", "2026-11-18 16:00", "--until", "2026-11-19 12:00", "--json", "--data-dir", dir)
	if code != 0 || errs != "" {
		t.Fatalf("exit %d: %s", code, errs)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(aNight()) {
		t.Fatalf("%d lines for %d events:\n%s", len(lines), len(aNight()), out)
	}
	for i, line := range lines {
		var e api.Event
		want := aNight()[i]
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Type != want.Type || !e.Time.Equal(want.Time) {
			t.Errorf("line %d is %s, %v, want event %+v", i, line, err, want)
		}
	}
	// Nothing folds.
	dir, _ = aHost(t, api.EventLog{}, aNoisyEvening(), api.Status{})
	out, _, _ = runOikade(t, cli.Plain, "history", "--json", "--data-dir", dir)
	if n := strings.Count(out, "\n"); n != len(aNoisyEvening()) {
		t.Errorf("%d lines of JSON for %d events", n, len(aNoisyEvening()))
	}
	from := time.Date(2026, 11, 18, 16, 0, 0, 0, time.Local)
	want := api.EventFilter{
		Since: from, Until: from.Add(20 * time.Hour), Refs: []string{"hardware/hue/0x2", "flow/morning"},
	}.Query().Encode()
	if got := asked(); len(got) != 1 || got[0] != want {
		t.Errorf("it asked the host for %q, want %q", got, want)
	}

	dir, _ = aHost(t, api.EventLog{}, nil, api.Status{})
	out, errs, code = runOikade(t, cli.Plain, "history", "--json", "--data-dir", dir)
	if code != 0 || out != "" || errs != "" {
		t.Errorf("an empty history as JSON: exit %d, stdout %q, stderr %q", code, out, errs)
	}
	// Only the home's own events came, so there's nothing of the device, and nothing to print.
	dir, _ = aHost(t, api.EventLog{}, aNight()[:2], api.Status{})
	out, errs, code = runOikade(t, cli.Plain, "history", "hardware/hue/0x20", "--json", "--data-dir", dir)
	if code != 0 || out != "" || errs != "" {
		t.Errorf("a history of nothing as JSON: exit %d, stdout %q, stderr %q", code, out, errs)
	}
}

// A tail of something the host has no record of says so once it's following, rather than follow in
// silence for good. One of something it has says nothing more.
func TestTailSaysARefNamesNothing(t *testing.T) {
	st := api.Status{Home: api.Home{Process: true}, Devices: []api.Device{{Hardware: "hue/0x2", Ref: "hardware/hue/0x2",
		Room: "porch"}}}
	dir, _ := aHost(t, api.EventLog{}, nil, st)
	_, errs, _ := runOikade(t, cli.Plain, "tail", "hardware/hue/0x20", "room/porch", "flow/morning", "--data-dir", dir)
	want := "Following hardware/hue/0x20, room/porch, flow/morning on this machine's host\n" +
		"There's no hardware/hue/0x20 on record: oikade list devices lists them.\n" +
		"There's no flow/morning in the running version: oikade status lists its rules.\n"
	if !strings.HasPrefix(errs, want) {
		t.Errorf("stderr:\n%s\nwant it to start:\n%s", errs, want)
	}
	_, errs, _ = runOikade(t, cli.Plain, "tail", "hardware/hue/0x2", "--data-dir", dir)
	if !strings.HasPrefix(errs, "Following hardware/hue/0x2 on this machine's host\nError: ") {
		t.Errorf("stderr of a tail of a device on record:\n%s", errs)
	}
}

// oikade tail prints every change as it comes, folding none.
func TestTailFoldsNothing(t *testing.T) {
	var out bytes.Buffer
	lines := &chronicle{p: cli.Plain(&out, 80), now: thursday}
	for _, e := range aNoisyEvening() {
		if err := lines.add(e); err != nil {
			t.Fatal(err)
		}
	}
	// A heading for each of the two days.
	if n := strings.Count(out.String(), "\n"); n != len(aNoisyEvening())+2 {
		t.Errorf("%d lines for %d events:\n%s", n, len(aNoisyEvening()), out.String())
	}
}

// oikade tail prints the past it asked for under its days' headings, and what happens now under none.
func TestTailPrintsItsPastUnderItsDays(t *testing.T) {
	night := aNight()
	now := night[len(night)-1].Time.Add(time.Hour)
	for name, c := range map[string]struct {
		since  time.Time
		events []api.Event
	}{"past": {now.Add(-48 * time.Hour), night}, "now": {time.Time{}, night[len(night)-3:]}} {
		for mode, printer := range printers {
			var out bytes.Buffer
			lines := &chronicle{p: printer(&out, 80), now: now, narrowed: true}
			if c.since.IsZero() {
				lines.day = cli.Day(now, now)
			}
			for _, e := range c.events {
				if err := lines.add(e); err != nil {
					t.Fatal(err)
				}
			}
			testkit.Golden(t, "tail-"+name+"-"+mode, out.Bytes())
		}
	}
}
