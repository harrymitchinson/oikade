// Package conformance drives a plugin through every topic of the oikade/v1 contract
// (docs/plugin-contract.md) with a fake hub: an in-process broker and Oikade's own decoder.
//
// The checks run under go test (test/conformance) or the oikade-conformance command
// (cmd/oikade-conformance), so they report through T, which *testing.T satisfies.
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/driver/plugin"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/mqtt/mqtttest"
)

const (
	name = "plugin"
	// DefaultTimeout bounds every step unless Config says otherwise: a plugin has this long to
	// react.
	DefaultTimeout = 15 * time.Second
)

var root = contract.NewRoot(name)

// T is what the checks report through. *testing.T satisfies it.
type T interface {
	Helper()
	Cleanup(func())
	Error(args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Log(args ...any)
	Logf(format string, args ...any)
	Failed() bool
}

// Config says which plugin to check and how.
type Config struct {
	// Command starts the plugin. It is run without a shell, in Dir.
	Command []string
	// Dir is the plugin's working directory. Empty means the current one.
	Dir string
	// Devices is the devices.json handed to the plugin. It must declare at least one device the
	// plugin can find without real hardware or credentials.
	Devices string
	// Secrets is a directory passed as OIKADE_SECRETS_DIR. Optional.
	Secrets string
	// Plugin, if set, checks a plugin a home imports, over the host's socket rather than MQTT: Command
	// is the home's binary, and Plugin the plugin's name in it. Only what carries the messages
	// differs, so the checks are the same.
	Plugin string
	// SetupReplies answer a setup's questions and pages, in order, for a plugin that has a setup.
	// Once they run out, every answer is empty. A page's answer is its redirect's query, such as
	// "code=abc".
	SetupReplies []string
	// Timeout bounds every step. Zero means DefaultTimeout.
	Timeout time.Duration
	// Log receives the decoder's logs. The zero value discards them.
	Log *slog.Logger
}

// Check is one named part of the suite. Checks run in order, against the same plugin process,
// and each depends on the ones before it.
type Check struct {
	Name string
	Run  func(T)
}

// Suite is the fake hub: a broker, Oikade's decoder for the plugin, and the plugin process.
type Suite struct {
	ctx     context.Context
	url     string
	dir     string
	command []string
	env     []string
	wait    time.Duration
	inst    *plugin.Instance
	sink    *recorder
	devices map[string]ident.ID // id -> Device
	p       *process
	replies []string
	// t is the top-level test: plugin processes outlive the check that starts them.
	t T

	mu     sync.Mutex
	report map[string]bool // id -> found, from the raw devices topic
	// ranges and gamuts are each device's ranges and gamut in the raw devices topic, which the
	// decoder drops if they're wrong.
	ranges map[string]map[string]contract.Range
	gamuts map[string]contract.Gamut
	// online is when each id last published availability online live, not replayed from retain.
	online map[string]time.Time
	// nulls are the capabilities each id's last state has as null, which the decoder takes as no
	// value.
	nulls map[string][]string
	// liveDiscovered is the discovered list of the last devices report published live, not
	// replayed from retain, and nil if it had none.
	liveDiscovered map[string]bool
	liveReportAt   time.Time
	// needsSetup is the raw devices report's.
	needsSetup bool
}

// New starts the fake hub and the plugin for cfg, reporting setup failures and cleaning up
// through t. Run its Checks in order, then t's cleanups stop everything.
func New(t T, cfg Config) *Suite {
	t.Helper()
	if len(cfg.Command) == 0 {
		t.Fatal("no plugin command")
	}
	wait := cfg.Timeout
	if wait <= 0 {
		wait = DefaultTimeout
	}
	broker, err := mqtttest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(broker.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Suite{
		ctx: ctx, url: broker.URL, dir: cfg.Dir, command: cfg.Command, wait: wait,
		sink: newRecorder(), devices: readDeclared(t, cfg.Devices), t: t, replies: cfg.SetupReplies,
	}
	bus, err := mqtt.Connect(ctx, s.url, "conformance-hub")
	if err != nil {
		t.Fatal(err)
	}
	s.inst = &plugin.Instance{
		Key:  ident.ID{Name: name},
		Root: root, Bus: bus, Sink: s.sink, Now: time.Now, Log: cfg.Log,
	}
	if err := s.inst.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.inst.Stop)
	s.inst.SetDevices(s.devices, nil)
	if _, err := bus.Subscribe(ctx, root.Devices(), s.recordReport); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Subscribe(ctx, string(root)+"/+/availability", s.recordAvailability); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Subscribe(ctx, string(root)+"/+/state", s.recordNulls); err != nil {
		t.Fatal(err)
	}

	s.env = append(os.Environ(),
		contract.EnvMQTTURL+"="+s.url,
		contract.EnvTopic+"="+string(root),
		contract.EnvDevicesFile+"="+cfg.Devices,
	)
	if cfg.Plugin != "" {
		socket := fakeHost(ctx, t, cfg, bus)
		s.command = append(slices.Clone(cfg.Command), wire.RolePlugin, cfg.Plugin)
		s.env = append(os.Environ(), wire.SocketEnv+"="+socket)
	}
	if cfg.Secrets != "" {
		s.env = append(s.env, contract.EnvSecretsDir+"="+cfg.Secrets)
	}
	s.p = s.run()
	return s
}

// Checks returns the suite's checks in the order they must run.
func (s *Suite) Checks() []Check {
	return []Check{
		{"announces itself and every declared device", s.announces},
		{"retains what it publishes and nothing on set", s.retains},
		{"applies set commands and reports the result", s.appliesSet},
		{"applies a set of several as one, or none of it", s.appliesSetsWhole},
		{"runs its setup, twice", s.setsUp},
		{"goes offline on SIGTERM", s.stops},
		{"comes back after a restart", s.restarts},
		{"leaves a Last Will when killed", s.crashes},
	}
}

// readDeclared returns the devices file's ids, each mapped to a Device the decoder reports for.
func readDeclared(t T, file string) map[string]ident.ID {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var declared contract.DevicesFile
	err = json.Unmarshal(raw, &declared)
	if err != nil || declared.Contract != contract.Contract || len(declared.Devices) == 0 {
		t.Fatalf("%s must be a contract %d devices file with at least one device: %v", file, contract.Contract, err)
	}
	devices := map[string]ident.ID{}
	for _, d := range declared.Devices {
		devices[d.ID] = ident.ID{Name: "device-" + d.ID}
	}
	return devices
}

func (s *Suite) run() *process { return start(s.t, s.dir, s.command, s.env) }

// recordReport keeps the raw devices report, to tell the plugin's own report from the decoder's
// initial "not found".
func (s *Suite) recordReport(m mqtt.Message) {
	var msg contract.Devices
	if json.Unmarshal(m.Payload, &msg) != nil {
		return
	}
	r := map[string]bool{}
	ranges := map[string]map[string]contract.Range{}
	gamuts := map[string]contract.Gamut{}
	for _, d := range msg.Devices {
		r[d.ID] = d.Found
		if d.Found && len(d.Ranges) > 0 {
			ranges[d.ID] = d.Ranges
		}
		if d.Found && d.Gamut != nil {
			gamuts[d.ID] = *d.Gamut
		}
	}
	var discovered map[string]bool
	if msg.Discovered != nil {
		discovered = map[string]bool{}
		for _, d := range msg.Discovered {
			discovered[d.ID] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.report, s.ranges, s.gamuts = r, ranges, gamuts
	s.needsSetup = msg.NeedsSetup
	if !m.Retained {
		s.liveDiscovered, s.liveReportAt = discovered, time.Now()
	}
}

func (s *Suite) recordAvailability(m mqtt.Message) {
	id, ok := strings.CutSuffix(strings.TrimPrefix(m.Topic, string(root)+"/"), "/availability")
	if !ok || m.Retained || string(m.Payload) != contract.Online {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.online == nil {
		s.online = map[string]time.Time{}
	}
	s.online[id] = time.Now()
}

// recordNulls keeps the capabilities a device's state has as null.
func (s *Suite) recordNulls(m mqtt.Message) {
	id, ok := strings.CutSuffix(strings.TrimPrefix(m.Topic, string(root)+"/"), "/state")
	var state contract.State
	if !ok || json.Unmarshal(m.Payload, &state) != nil {
		return
	}
	var nulls []string
	for c, v := range state {
		if v == nil {
			nulls = append(nulls, c)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nulls == nil {
		s.nulls = map[string][]string{}
	}
	s.nulls[id] = nulls
}

// null is whether a device's last state has a capability as null.
func (s *Suite) null(id, c string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.nulls[id], c)
}

// reported is true once the plugin's devices report lists every declared device and the decoder
// has caught up with it.
func (s *Suite) reported() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, dev := range s.devices {
		found, listed := s.report[id]
		if !listed || s.sink.info(dev).Found != found {
			return false
		}
	}
	return s.report != nil
}

func (s *Suite) noRejections(t T) {
	t.Helper()
	if r := s.inst.Stats().Rejected; len(r) > 0 {
		t.Errorf("Oikade rejected messages from the plugin: %v", r)
	}
}

func (s *Suite) up() bool { return s.inst.Stats().Up }

func (s *Suite) announces(t T) {
	s.eventually(t, "status online with contract 1", s.up)
	s.eventually(t, "a devices report listing every declared device", s.reported)
	if problem := s.inst.Problem(); problem != "" {
		// The suite still needs a device it can use, so this only says why one might be missing.
		t.Logf("the plugin is online with a problem: %s", problem)
	}
	for id, dev := range s.devices {
		info := s.sink.info(dev)
		if !info.Found {
			if info.Error == "" {
				t.Logf("device %s is not found (no error reported)", id)
			}
			continue
		}
		if len(info.Capabilities) == 0 {
			t.Errorf("device %s is found but announces no capabilities Oikade knows", id)
		}
		if info.DeviceType != "" && !slices.Contains(info.Capabilities, capability.On) {
			t.Errorf("device %s says it's %s, but has no %s for that to describe", id, info.DeviceType, capability.On)
		}
		if lacks := devicetype.Lacks(info.DeviceType, info.Capabilities); slices.Contains(info.Capabilities, capability.On) && len(lacks) > 0 {
			t.Errorf("device %s says it's %s, but has no %s", id, info.DeviceType, strings.Join(lacks, " or "))
		}
		s.mu.Lock()
		ranges := s.ranges[id]
		gamut, hasGamut := s.gamuts[id]
		s.mu.Unlock()
		for _, c := range slices.Sorted(maps.Keys(ranges)) {
			if _, err := plugin.CheckRange(info.Capabilities, c, ranges[c]); err != nil {
				t.Errorf("device %s reports %v", id, err)
			}
		}
		if hasGamut {
			if _, err := plugin.CheckGamut(info.Capabilities, gamut); err != nil {
				t.Errorf("device %s reports %v", id, err)
			}
		}
		if info.Error != "" {
			// Found and can't be used, such as one waiting for its key: it may have no state yet.
			t.Logf("device %s is found with a problem: %s", id, info.Error)
			continue
		}
		s.eventually(t, "availability for "+id, func() bool { _, ok := s.sink.online(dev); return ok })
		s.eventually(t, "state for "+id, func() bool { return s.sink.seenAt(dev) })
		for _, c := range info.Capabilities {
			s.eventually(t, fmt.Sprintf("a value of %s for %s", c, id), func() bool {
				_, ok := s.sink.value(dev, c)
				return ok || s.null(id, c)
			})
		}
	}
	if len(s.sink.usableDevices()) == 0 {
		t.Error("the plugin found none of the declared devices it can use; the suite needs at least one")
	}
	s.noRejections(t)
}

func (s *Suite) retains(t T) {
	retained := snapshot(t, s.url)
	if st := retained[root.Status()]; !isStatus(st, contract.Online) {
		t.Errorf("status not retained as online: %s", st)
	}
	if retained[root.Devices()] == nil {
		t.Error("devices not retained")
	}
	for id, dev := range s.devices {
		if !usable(s.sink.info(dev)) {
			continue
		}
		for _, topic := range []string{root.State(id), root.Availability(id)} {
			if retained[topic] == nil {
				t.Errorf("%s not retained", topic)
			}
		}
	}
	for topic := range retained {
		if strings.HasSuffix(topic, "/set") {
			t.Errorf("%s is retained; set commands must never be", topic)
		}
	}
}

func (s *Suite) appliesSet(t T) {
	var tried int
	for id, dev := range s.devices {
		if !usable(s.sink.info(dev)) {
			continue
		}
		for _, c := range s.sink.info(dev).Capabilities {
			spec, _ := capability.Lookup(c)
			if !spec.Writable {
				continue
			}
			current, _ := s.sink.value(dev, c)
			next := toggled(within(spec, s.sink.info(dev), c), current)
			if err := s.inst.Set(s.ctx, dev, map[string]any{c: next}); err != nil {
				t.Errorf("set %s on %s: %v", c, id, err)
				continue
			}
			tried++
			// A capability that takes time, such as a blind's position, has as long as it settles.
			s.eventuallyWithin(t, max(s.wait, capability.SettleOf(c)), fmt.Sprintf("%s on %s to report %v", c, id, next), func() bool {
				v, _ := s.sink.value(dev, c)
				return v == next
			})
		}
	}
	if tried == 0 {
		t.Log("no found device announces a writable capability; set was not exercised")
	}
	s.noRejections(t)
}

// appliesSetsWhole sends each device with two or more writable capabilities a set of them all, and
// then one with a bad value, which must change nothing.
func (s *Suite) appliesSetsWhole(t T) {
	var tried int
	for id, dev := range s.devices {
		if !usable(s.sink.info(dev)) {
			continue
		}
		writable := map[string]capability.Spec{}
		for _, c := range s.sink.info(dev).Capabilities {
			if spec, _ := capability.Lookup(c); spec.Writable {
				writable[c] = spec
			}
		}
		if len(writable) < 2 {
			continue
		}
		tried++
		next := s.toggledAll(dev, writable)
		if err := s.inst.Set(s.ctx, dev, next); err != nil {
			t.Errorf("set %v on %s: %v", next, id, err)
			continue
		}
		s.reportsAll(t, id, dev, next)

		bad, invalid, ok := s.withInvalid(dev, writable)
		if !ok {
			continue
		}
		before := s.values(dev, slices.Collect(maps.Keys(writable)))
		if err := s.inst.Set(s.ctx, dev, bad); err != nil {
			t.Errorf("set %v on %s: %v", bad, id, err)
			continue
		}
		// One more set behind it shows the plugin has had the bad one.
		after := map[string]any{invalid: toggled(within(writable[invalid], s.sink.info(dev), invalid), before[invalid])}
		if err := s.inst.Set(s.ctx, dev, after); err != nil {
			t.Errorf("set %v on %s: %v", after, id, err)
			continue
		}
		s.reportsAll(t, id, dev, after)
		for c, was := range before {
			if v, _ := s.sink.value(dev, c); c != invalid && v != was {
				t.Errorf("%s on %s is %v after a set of %v; a set with a bad value must change nothing", c, id, v, bad)
			}
		}
	}
	if tried == 0 {
		t.Log("no found device announces two writable capabilities; a set of several was not exercised")
	}
	s.noRejections(t)
}

// toggledAll is a different valid value for each writable capability, within the device's range.
func (s *Suite) toggledAll(dev ident.ID, writable map[string]capability.Spec) map[string]any {
	next := map[string]any{}
	info := s.sink.info(dev)
	for c, spec := range writable {
		current, _ := s.sink.value(dev, c)
		next[c] = toggled(within(spec, info, c), current)
	}
	return next
}

// within is a capability's spec, with the range the device covers of it, so the suite sets only
// what the device can show.
func within(spec capability.Spec, info driver.Info, c string) capability.Spec {
	if r, ok := info.Ranges[c]; ok {
		spec.Min, spec.Max = r.Min, r.Max
	}
	return spec
}

// withInvalid is a set of every writable capability, one of them, invalid, out of its range or a
// name it doesn't have. ok is false if none can be: a bool can't.
func (s *Suite) withInvalid(dev ident.ID, writable map[string]capability.Spec) (set map[string]any, invalid string, ok bool) {
	set = s.toggledAll(dev, writable)
	for _, c := range slices.Sorted(maps.Keys(writable)) {
		switch spec := writable[c]; spec.Kind {
		case capability.KindName:
			set[c] = "off"
			return set, c, true
		case capability.KindNumber:
			set[c] = spec.Max + 1
			return set, c, true
		}
	}
	return nil, "", false
}

// reportsAll waits for a device to report every value of a set, for as long as the slowest settles.
func (s *Suite) reportsAll(t T, id string, dev ident.ID, set map[string]any) {
	t.Helper()
	wait := s.wait
	for c := range set {
		wait = max(wait, capability.SettleOf(c))
	}
	s.eventuallyWithin(t, wait, fmt.Sprintf("%s to report %v", id, set), func() bool {
		for c, want := range set {
			if v, _ := s.sink.value(dev, c); v != want {
				return false
			}
		}
		return true
	})
}

// values are a device's last reported values of capabilities.
func (s *Suite) values(dev ident.ID, capabilities []string) map[string]any {
	out := map[string]any{}
	for _, c := range capabilities {
		out[c], _ = s.sink.value(dev, c)
	}
	return out
}

// setsUp runs the plugin's setup, if it has one, as oikade setup would, and then again, as someone
// checking it would. Each run must end by saying how it went. The suite keeps no secrets: it says
// each one is kept.
func (s *Suite) setsUp(t T) {
	has, needs := s.inst.Setup()
	if !has {
		if s.sawNeedsSetup() {
			t.Error("the plugin says it needs setup, but its status says it has none")
		}
		t.Log("the plugin has no setup; setup was not exercised")
		return
	}
	if needs {
		t.Log("the plugin says it needs setup")
	}
	for _, session := range []string{"conformance-1", "conformance-2"} {
		s.runSetup(t, session)
	}
	if _, needs := s.inst.Setup(); needs {
		t.Log("the plugin still says it needs setup after it")
	}
	s.noRejections(t)
}

func (s *Suite) runSetup(t T, session string) {
	t.Helper()
	steps, err := s.inst.StartSetup(s.ctx, session)
	if err != nil {
		t.Fatalf("starting setup: %v", err)
	}
	replies := slices.Clone(s.replies)
	next := func() string {
		if len(replies) == 0 {
			return ""
		}
		r := replies[0]
		replies = replies[1:]
		return r
	}
	seq := 0
	for {
		var step contract.SetupStep
		var ok bool
		select {
		case step, ok = <-steps:
		case <-time.After(s.wait):
			_ = s.inst.EndSetup(s.ctx, session)
			t.Fatalf("setup %s took longer than %s to take its next step", session, s.wait)
		}
		switch {
		case !ok:
			t.Fatalf("setup %s ended without saying how it went", session)
		case step.Seq == 0:
			t.Fatalf("setup %s: %s", session, step.Done.Error) // the decoder's own: the plugin broke it
		case step.Seq != seq+1:
			t.Errorf("setup %s's step %d follows step %d; number them 1, 2, 3", session, step.Seq, seq)
		}
		seq = step.Seq
		var value string
		switch {
		case step.Done != nil:
			if step.Done.Error != "" {
				t.Errorf("setup %s failed: %s", session, step.Done.Error)
			} else {
				t.Logf("setup %s: %s", session, step.Done.Result)
			}
			return
		case step.Ask != nil, step.Open != nil:
			value = next()
		case step.Keep != nil:
		default:
			continue
		}
		if err := s.inst.ReplySetup(s.ctx, session, step.Seq, value, ""); err != nil {
			t.Fatalf("replying to setup %s: %v", session, err)
		}
	}
}

// sawNeedsSetup is whether the last devices report said the plugin needs setup.
func (s *Suite) sawNeedsSetup() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsSetup
}

func (s *Suite) stops(t T) {
	s.p.signal(t, syscall.SIGTERM)
	select {
	case <-s.p.done:
		if code := s.p.cmd.ProcessState.ExitCode(); code != 0 {
			t.Errorf("plugin exited with %d after SIGTERM, want 0", code)
		}
	case <-time.After(s.wait):
		t.Fatalf("plugin did not exit within %s of SIGTERM", s.wait)
	}
	s.eventually(t, "status offline", func() bool { return !s.up() })
	for _, dev := range s.sink.usableDevices() {
		s.eventually(t, dev.Name+" unavailable", func() bool { on, _ := s.sink.online(dev); return !on })
	}
}

func (s *Suite) restarts(t T) {
	before, discovers := s.inst.Discovered()
	since := time.Now()
	s.p = s.run()
	s.eventually(t, "status online", s.up)
	if discovers {
		s.keepsDiscoveredIDs(t, before, since)
	}
	// The decoder replays the availability retained before the restart, so only a fresh message
	// shows the plugin republishes it after a Last Will.
	for id, dev := range s.devices {
		if !usable(s.sink.info(dev)) {
			continue
		}
		s.eventually(t, id+" to republish availability online", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.online[id].After(since)
		})
		s.eventually(t, id+" available again", func() bool { on, _ := s.sink.online(dev); return on })
	}
	s.noRejections(t)
}

// keepsDiscoveredIDs checks that a devices report published after since discovers every device
// discovered before it, by the same ID: Oikade's Devices for adopted devices refer to them by it.
func (s *Suite) keepsDiscoveredIDs(t T, before []contract.DiscoveredDevice, since time.Time) {
	t.Helper()
	missing := func() []string {
		s.mu.Lock()
		defer s.mu.Unlock()
		var m []string
		for _, d := range before {
			if !s.liveReportAt.After(since) || !s.liveDiscovered[d.ID] {
				m = append(m, d.ID)
			}
		}
		return m
	}
	deadline := time.Now().Add(s.wait)
	for m := missing(); len(m) > 0; m = missing() {
		if time.Now().After(deadline) {
			t.Errorf("after a restart, the plugin no longer discovers %s within %s: "+
				"a discovered device must keep its ID until it is reset or re-paired", strings.Join(m, ", "), s.wait)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *Suite) crashes(t T) {
	s.p.signal(t, syscall.SIGKILL)
	<-s.p.done
	s.eventually(t, "the Last Will to mark the plugin offline", func() bool { return !s.up() })
	st := snapshot(t, s.url)[root.Status()]
	if !isStatus(st, contract.Offline) {
		t.Errorf("retained status after a crash = %s, want offline with contract %d", st, contract.Contract)
	}
	s.noRejections(t)
}

// isStatus reports whether payload is a status with this state and the contract version, with or
// without an error.
func isStatus(payload []byte, state string) bool {
	var s contract.Status
	return json.Unmarshal(payload, &s) == nil && s.State == state && s.Contract == contract.Contract
}

// toggled returns a different valid value for a writable capability.
func toggled(spec capability.Spec, current any) any {
	switch spec.Kind {
	case capability.KindBool:
		b, _ := current.(bool)
		return !b
	case capability.KindName:
		// The name after the current one, or the first if the current one isn't a name.
		i := slices.Index(spec.Names, fmt.Sprint(current))
		return spec.Names[(i+1)%len(spec.Names)]
	}
	// A whole number, unless a device's range is too narrow to hold one.
	mid := max(spec.Min, math.Trunc((spec.Min+spec.Max)/2))
	switch {
	case current != mid:
		return mid
	case mid == spec.Min:
		return spec.Max
	}
	return spec.Min
}

func (s *Suite) eventually(t T, what string, cond func() bool) {
	t.Helper()
	s.eventuallyWithin(t, s.wait, what, cond)
}

// eventuallyWithin is eventually, waiting up to wait.
func (s *Suite) eventuallyWithin(t T, wait time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", wait, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// snapshot returns the retained messages under the plugin's root, as a new subscriber sees them.
func snapshot(t T, url string) map[string][]byte {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := mqtt.Connect(ctx, url, fmt.Sprintf("conformance-snapshot-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	got := map[string][]byte{}
	unsubscribe, err := c.Subscribe(ctx, root.Filter(), func(m mqtt.Message) {
		if !m.Retained {
			return
		}
		mu.Lock()
		got[m.Topic] = bytes.Clone(m.Payload)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	// Retained messages arrive straight after SUBACK; give them a moment.
	time.Sleep(time.Second)
	unsubscribe()
	mu.Lock()
	defer mu.Unlock()
	return maps.Clone(got)
}

type process struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func start(t T, dir string, command, env []string) *process {
	t.Helper()
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir, cmd.Env = dir, env
	// A child the plugin leaves behind, such as go run's, can hold the output pipe open after
	// the plugin exits. Stop waiting for it rather than hang.
	cmd.WaitDelay = time.Second
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting plugin: %v", err)
	}
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()
			<-p.done
		}
		if t.Failed() {
			t.Logf("plugin output:\n%s", out.String())
		}
	})
	return p
}

func (p *process) signal(t T, sig os.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signalling plugin: %v", err)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// recorder is a driver.Sink that keeps the latest of everything.
type recorder struct {
	mu        sync.Mutex
	infos     map[ident.ID]driver.Info
	available map[ident.ID]bool
	values    map[ident.ID]map[string]any
	seen      map[ident.ID]bool
}

func newRecorder() *recorder {
	return &recorder{
		infos:     map[ident.ID]driver.Info{},
		available: map[ident.ID]bool{},
		values:    map[ident.ID]map[string]any{},
		seen:      map[ident.ID]bool{},
	}
}

func (r *recorder) Discovered(dev ident.ID, info driver.Info) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.infos[dev] = info
}

func (r *recorder) Changed(changes ...driver.Update) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range changes {
		if r.values[u.Device] == nil {
			r.values[u.Device] = map[string]any{}
		}
		if u.Value == nil {
			delete(r.values[u.Device], u.Capability)
		} else {
			r.values[u.Device][u.Capability] = u.Value
		}
	}
}

func (r *recorder) Availability(dev ident.ID, online bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.available[dev] = online
}

func (r *recorder) Seen(dev ident.ID, _ time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[dev] = true
}

func (r *recorder) Undeclared(driver.InstanceKey, int)               {}
func (r *recorder) Inventory(driver.InstanceKey, []driver.AppDevice) {}

func (r *recorder) info(dev ident.ID) driver.Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.infos[dev]
}

// usable is whether a device is found and has no problem, so it has state and can be set.
func usable(i driver.Info) bool { return i.Found && i.Error == "" }

func (r *recorder) usableDevices() []ident.ID {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ident.ID
	for d, i := range r.infos {
		if usable(i) {
			out = append(out, d)
		}
	}
	return out
}

func (r *recorder) online(dev ident.ID) (online, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	online, ok = r.available[dev]
	return online, ok
}

func (r *recorder) seenAt(dev ident.ID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[dev]
}

func (r *recorder) value(dev ident.ID, c string) (any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.values[dev][c]
	return v, ok
}
