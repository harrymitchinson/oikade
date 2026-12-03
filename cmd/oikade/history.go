package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/ident"
)

// defaultHistory is how far back oikade history looks unless --since says.
const defaultHistory = "24h"

// readingAfter is how long oikade history waits for the log's first event before it says it's
// reading: the host reads its log through, which takes a moment for one device in a full log.
const readingAfter = time.Second

func runHistory(ctx context.Context, args []string) error {
	fs := newFlags("history")
	target := addTarget(fs)
	since := fs.String("since", defaultHistory, "How far back to start: a duration, a time of day or a date and time.")
	until := fs.String("until", "", "Where to stop, as --since takes it. Now, by default.")
	asJSON := fs.Bool("json", false, "Print a line of JSON for each event, whose fields stay stable for scripts.")
	refs, err := eventRefs("history", cli.Parse(fs, args))
	if err != nil {
		return err
	}
	now := time.Now()
	filter := api.EventFilter{Refs: refStrings(refs)}
	if filter.Since, _, err = parseWhen("--since", *since, now); err != nil {
		return err
	}
	if *until != "" {
		var ofDay bool
		if filter.Until, ofDay, err = parseWhen("--until", *until, now); err != nil {
			return err
		}
		if ofDay && filter.Until.Before(filter.Since) {
			// The last time it was that time is before --since, so it's the next one that's meant.
			filter.Until = filter.Until.AddDate(0, 0, 1)
		}
		sinceGiven := false
		fs.Visit(func(f *flag.Flag) { sinceGiven = sinceGiven || f.Name == "since" })
		switch {
		case !filter.Until.Before(filter.Since):
		case sinceGiven:
			return cli.UsageErrorf("--until %s is before --since %s, so nothing is between them", *until, *since)
		default:
			return cli.UsageErrorf("--until %s is before --since, which is %s ago unless you say", *until, defaultHistory).
				WithHint("give --since WHEN too, from before --until")
		}
	}
	transport, host := target.explained()
	h := history{t: transport, host: host, filter: filter, refs: refs, asJSON: *asJSON, now: now}
	return h.print(ctx, std.out, std.err)
}

func refStrings(refs []named) []string {
	out := make([]string, 0, len(refs))
	for _, n := range refs {
		out = append(out, n.ref)
	}
	return out
}

// days is a whole number of days, which Go's durations don't take.
var days = regexp.MustCompile(`^(\d+)d$`)

// whenLayouts are the dates and times a WHEN may be, in this machine's time zone unless it says.
var whenLayouts = []string{
	"2006-01-02 15:04", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02", time.RFC3339,
}

// parseWhen reads a flag's WHEN: how long ago, as a duration (24h, 90m, 3d), a time of day (03:00),
// which is the last one, as ofDay says, or a date and time (2026-11-18 03:00), in this machine's
// time zone. Anything else is a command typed wrong, and says what it takes.
func parseWhen(name, s string, now time.Time) (at time.Time, ofDay bool, err error) {
	if m := days.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return now.AddDate(0, 0, -n), false, nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return time.Time{}, false, cli.UsageErrorf("%s %s is how long ago, so more than zero", name, s)
		}
		return now.Add(-d), false, nil
	}
	for _, layout := range []string{"15:04", "15:04:05"} {
		if at, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			y, m, d := now.Date()
			at = time.Date(y, m, d, at.Hour(), at.Minute(), at.Second(), 0, now.Location())
			if at.After(now) {
				// The last time it was that time.
				at = time.Date(y, m, d-1, at.Hour(), at.Minute(), at.Second(), 0, now.Location())
			}
			return at, true, nil
		}
	}
	for _, layout := range whenLayouts {
		if at, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return at, false, nil
		}
	}
	return time.Time{}, false, cli.UsageErrorf("%s %s isn't a time", name, s).
		WithHint("give how long ago (24h, 90m, 3d), a time of day (03:00) or a date and time (\"2026-11-18 03:00\")")
}

// history is one oikade history: what it asks the host for, and how it prints.
type history struct {
	t      api.Transport
	host   string
	filter api.EventFilter
	refs   []named
	asJSON bool
	now    time.Time
}

// print reads the host's log and prints what passes: a line of JSON an event, or a line each under a
// heading for its day. What isn't an event goes to stderr: that it's reading, when that takes a while,
// where the log starts if that's after --since, and what an empty answer means.
func (h history) print(ctx context.Context, stdout, stderr *cli.Printer) error {
	// reading says so once, if nothing has come by then.
	var said sync.Once
	reading := time.AfterFunc(readingAfter, func() {
		said.Do(func() { stderr.Println("Reading " + logOf(h.host)) })
	})
	defer reading.Stop()
	quiet := func() {
		reading.Stop()
		said.Do(func() {})
	}

	lines := &chronicle{p: stdout, now: h.now, narrowed: len(h.refs) > 0, hold: true, fold: true}
	if h.asJSON {
		lines.json = json.NewEncoder(stdout)
	}
	var head api.EventLog
	err := api.Events(ctx, h.t, h.filter, func(log api.EventLog) error {
		head = log
		return nil
	}, func(e api.Event) error {
		quiet()
		return lines.add(e)
	})
	quiet()
	if flushed := lines.flush(); err == nil {
		err = flushed
	}
	if err != nil {
		return err
	}
	if h.asJSON {
		// A script reads stdout, and no lines is its answer.
		return nil
	}
	if lines.about == 0 {
		return h.empty(ctx, stderr, head)
	}
	if !head.Start.IsZero() && head.Start.After(h.filter.Since) {
		stderr.Println(fmt.Sprintf("The event log starts %s: nothing from before then is kept.", cli.Ago(head.Start, h.now)))
	}
	return nil
}

// logOf is what oikade history calls a host's event log.
func logOf(host string) string {
	if host == thisMachine {
		return "the event log of " + thisMachine
	}
	return host + "'s event log"
}

// empty says a history is empty, and what would fill it: nothing is on record under a ref, the log
// doesn't go back as far as was asked, or nothing happened.
func (h history) empty(ctx context.Context, stderr *cli.Printer, head api.EventLog) error {
	between := "since " + cli.Ago(h.filter.Since, h.now)
	if !h.filter.Until.IsZero() {
		between = fmt.Sprintf("from %s to %s", cli.Ago(h.filter.Since, h.now), cli.Ago(h.filter.Until, h.now))
	}
	if len(h.refs) == 0 {
		stderr.Println("No events " + between + ".")
	} else {
		stderr.Println("No events of " + strings.Join(refStrings(h.refs), ", ") + " " + between + ".")
	}
	missing := unrecorded(ctx, h.t, h.refs)
	for _, line := range missing {
		stderr.Println(line)
	}
	switch {
	case head.Start.IsZero():
		stderr.Println("The host's event log is empty: it fills as devices report and rules run.")
	case head.Start.After(h.filter.Since):
		stderr.Println(fmt.Sprintf("The event log starts %s: nothing from before then is kept.", cli.Ago(head.Start, h.now)))
	case len(missing) == 0:
		stderr.Hint("--since WHEN looks further back: the event log starts %s", cli.Ago(head.Start, h.now))
	}
	return nil
}

// unrecorded says which of the refs asked for name nothing the host has on record, a line each with
// the command that lists what it has. A host that can't say leaves them out.
func unrecorded(ctx context.Context, t api.Transport, refs []named) []string {
	if len(refs) == 0 {
		return nil
	}
	resp, err := api.Call(ctx, t, api.Request{Type: api.TypeStatus})
	if err != nil || resp.Error != "" || resp.Status == nil {
		return nil
	}
	st := resp.Status
	device := func(name string) (api.Device, bool) {
		i := slices.IndexFunc(st.Devices, func(d api.Device) bool { return d.Hardware == name })
		if i < 0 {
			return api.Device{}, false
		}
		return st.Devices[i], true
	}
	has := func(d api.Device, name string) bool {
		return slices.ContainsFunc(d.Capabilities, func(c api.Capability) bool { return c.Name == name })
	}
	// With no process and no rules, the host can't say what the rules are.
	rulesKnown := st.Home.Process || len(st.Rules) > 0
	var out []string
	for _, n := range refs {
		switch n.kind {
		case ident.Device:
			d, ok := device(n.parts[0])
			switch {
			case !ok && !strings.Contains(n.parts[0], "/"):
				out = append(out, fmt.Sprintf("There's no %s on record. A device's ref is its hardware's, such as "+
					"hardware/hue/0x2: oikade list devices shows each one's.", ident.DeviceRef(n.parts[0])))
			case !ok:
				out = append(out, fmt.Sprintf("There's no %s on record: oikade list devices lists them.",
					ident.DeviceRef(n.parts[0])))
			case len(n.parts) > 1 && !has(d, n.parts[1]):
				out = append(out, fmt.Sprintf("%s has no %s: oikade status %s lists what it has.",
					ident.DeviceRef(n.parts[0]), n.parts[1], ident.DeviceRef(n.parts[0])))
			}
		case ident.Room:
			room := ident.NewRef(ident.Room, n.parts[0])
			in := func(d api.Device) bool { return d.Room == n.parts[0] }
			switch {
			case !slices.ContainsFunc(st.Devices, in):
				out = append(out, fmt.Sprintf("No device is in %s: oikade status shows each device's room.", room))
			case len(n.parts) > 1 && !slices.ContainsFunc(st.Devices, func(d api.Device) bool {
				return in(d) && has(d, n.parts[1])
			}):
				out = append(out, fmt.Sprintf("No device in %s has %s: oikade status shows what each has.", room, n.parts[1]))
			}
		case ident.Case, ident.Flow:
			if rulesKnown && !slices.ContainsFunc(st.Rules, func(r api.Rule) bool { return r.Ref == n.ref }) {
				out = append(out, fmt.Sprintf("There's no %s in the running version: oikade status lists its rules.", n.ref))
			}
		}
	}
	return out
}

// chronicle prints events a line each, as tail does, under a heading for each day they're from.
type chronicle struct {
	p   *cli.Printer
	now time.Time
	// narrowed is whether the events were asked for by ref. The home's own, a deploy or your
	// automations connecting, come anyway, as they're often the reason, and print dimmed.
	narrowed bool
	// hold keeps the home's own back until there's an event of what was asked for, so that an answer
	// with none is empty rather than a list of deploys.
	hold bool
	held []api.Event
	// json, if set, prints each event as a line of JSON instead, with no headings.
	json *json.Encoder
	// day is the heading the last line is under, and about how many events of what was asked for
	// have printed. A tail of what's happening now starts under today's, unsaid.
	day   string
	about int
	// fold holds lines back while a change could join them, to print a run of changes to one
	// reading as one line. rows are the lines held, oldest first, and open the runs among them a
	// change could still join, by their reading's ref.
	fold bool
	rows []*run
	open map[string]*run
}

// foldGap is how long a reading may go without a change and still fold into one line with the
// changes before it.
const foldGap = 10 * time.Minute

// homes says an event is the home's own, which comes whatever was asked for.
func homes(e api.Event) bool { return e.Type == api.EventProcess || e.Type == api.EventDeploy }

func (c *chronicle) add(e api.Event) error {
	own := c.narrowed && homes(e)
	if own && c.hold && c.about == 0 {
		c.held = append(c.held, e)
		return nil
	}
	if !own {
		c.about++
	}
	for _, earlier := range c.held {
		if err := c.line(earlier, true); err != nil {
			return err
		}
	}
	c.held = nil
	return c.line(e, own)
}

func (c *chronicle) line(e api.Event, own bool) error {
	switch {
	case c.json != nil:
		return c.json.Encode(e)
	case c.fold:
		c.gather(e, own)
		return c.printClosed()
	}
	return c.printRun(&run{first: e, last: e, own: own, n: 1})
}

// gather adds an event to the rows: a change to a number joins its reading's open run, or starts
// one. A run goes on while each change comes within foldGap of the one before, on the same day.
// Anything else of that capability ends it, as does its device going offline, coming back or being
// forgotten, and a write, a rule's run or a signal changing ends every run, since any reading might
// be why, so each shows what it read last before it.
func (c *chronicle) gather(e api.Event, own bool) {
	if c.open == nil {
		c.open = map[string]*run{}
	}
	for ref, r := range c.open {
		if e.Time.Sub(r.last.Time) > foldGap || cli.Day(e.Time, c.now) != cli.Day(r.first.Time, c.now) {
			c.end(ref)
		}
	}
	if v, ok := e.Value.(float64); ok && e.Type == api.EventChange {
		if r := c.open[e.Ref]; r != nil {
			r.last, r.n = e, r.n+1
			r.low, r.high = min(r.low, v), max(r.high, v)
			return
		}
		device := e.Device
		if device == "" {
			device = strings.TrimSuffix(e.Ref, "/"+e.Capability)
		}
		r := &run{first: e, last: e, device: device, low: v, high: v, n: 1}
		c.open[e.Ref] = r
		c.rows = append(c.rows, r)
		return
	}
	for ref, r := range c.open {
		switch e.Type {
		case api.EventWrite, api.EventRule, api.EventSignal:
			c.end(ref)
		case api.EventAvailability, api.EventForget:
			if r.device == e.Ref || e.Device != "" && r.device == e.Device {
				c.end(ref)
			}
		}
	}
	c.end(e.Ref)
	c.rows = append(c.rows, &run{first: e, last: e, own: own, n: 1, closed: true})
}

// end closes the run of a reading's ref, if one is open.
func (c *chronicle) end(ref string) {
	if r := c.open[ref]; r != nil {
		r.closed = true
		delete(c.open, ref)
	}
}

// printClosed prints the rows up to the first a change could still join.
func (c *chronicle) printClosed() error {
	for len(c.rows) > 0 && c.rows[0].closed {
		if err := c.printRun(c.rows[0]); err != nil {
			return err
		}
		c.rows = c.rows[1:]
	}
	return nil
}

// flush prints the rows fold still holds, once there are no more events.
func (c *chronicle) flush() error {
	for ref := range c.open {
		c.end(ref)
	}
	return c.printClosed()
}

// printRun prints a row: an event, or a run of changes as one line, under its day's heading if the
// last line wasn't.
func (c *chronicle) printRun(r *run) error {
	var line string
	switch {
	case r.n > 1:
		line = runLine(c.p, r)
	case r.own:
		line = c.p.Dim(eventLine(cli.Plain(io.Discard, 0), r.first))
	default:
		line = eventLine(c.p, r.first)
	}
	if day := cli.Day(r.first.Time, c.now); day != c.day {
		if _, err := fmt.Fprintln(c.p, c.p.Bold(day)); err != nil {
			return err
		}
		c.day = day
	}
	_, err := fmt.Fprintln(c.p, line)
	return err
}

// run is what a line stands for: an event, or a run of changes to one reading, a number. closed is
// whether nothing more can join it.
type run struct {
	first, last api.Event
	own, closed bool
	// device is the reading's device, as its key or its ref, and low and high the least and most it
	// read.
	device    string
	low, high float64
	n         int
}

// runLine is a run of changes as one line: when it went from and to, the reading's ref, the least
// and most it read and how many changes, and what it was before and last, dimmed.
func runLine(p *cli.Printer, r *run) string {
	name := r.first.Capability
	read := valueText(name, r.high)
	if r.low != r.high {
		read = strconv.FormatFloat(r.low, 'f', -1, 64) + "–" + read
	}
	cause := "last " + valueText(name, r.last.Value)
	if r.first.Previous != nil {
		cause = "was " + valueText(name, r.first.Previous) + ", " + cause
	}
	return strings.Join([]string{
		r.first.Time.Local().Format("15:04:05") + "–" + r.last.Time.Local().Format("15:04:05"),
		r.first.Ref, fmt.Sprintf("%s, %d changes", read, r.n), p.Dim(cause),
	}, "  ")
}

// following is what oikade tail says once the host is listening, so a quiet house doesn't look hung.
func following(host string, refs []named) string {
	switch {
	case len(refs) > 0:
		return "Following " + strings.Join(refStrings(refs), ", ") + " on " + host
	case host == thisMachine:
		return "Following the events of " + thisMachine
	}
	return "Following " + host + "'s events"
}
