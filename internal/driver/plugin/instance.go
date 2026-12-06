// Package plugin is Oikade's decoder for plugins speaking the oikade/v1 contract
// (docs/plugin-contract.md). It checks every message against the contract and the capability
// registry, drops what doesn't fit and counts it by reason. The conformance suite uses it too.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
)

// Reasons a plugin message is rejected, as counted in Stats.
const (
	ReasonMalformed             = "malformed"
	ReasonWrongContract         = "wrong_contract"
	ReasonUnknownCapability     = "unknown_capability"
	ReasonInvalidValue          = "invalid_value"
	ReasonUndeclaredDevice      = "undeclared_device"
	ReasonUnannouncedCapability = "unannounced_capability"
	ReasonUnknownDeviceType     = "unknown_device_type"
)

// Instance follows one plugin on the bus.
type Instance struct {
	Key  ident.ID
	Root contract.Root
	Bus  mqtt.Bus
	Sink driver.Sink
	Now  func() time.Time
	Log  *slog.Logger
	// OnProblem, if set, hears the plugin's own problem start, change or clear: its one line, or empty
	// once it has cleared. A plugin that's down says nothing of its problem, so going down doesn't
	// clear one, and coming back with the same one doesn't start it again. It's called in the order
	// they happen.
	OnProblem func(problem string)

	// counting is held from computing the undeclared count until it's sent, so an older count
	// can't overtake a newer one. Take it before mu.
	counting    sync.Mutex
	mu          sync.Mutex
	unsubscribe func()
	declared    map[string]ident.ID // id -> Device
	// removed are the ids of devices you removed. A plugin that hears devices on the network can't
	// tell one from a device it hasn't been told of, so their messages are dropped but not counted.
	removed map[string]bool
	// status is nil until the plugin's status topic is seen.
	status *contract.Status
	// told is the problem OnProblem last heard.
	told string
	// announced is nil until the devices topic is seen.
	announced map[string]driver.Info
	// discovered is nil unless the plugin sends a discovered list.
	discovered []contract.DiscoveredDevice
	// undeclared is the plugin's own count, used while it sends no discovered list.
	undeclared int
	// last holds each id's latest state and availability, so they can be replayed once the id is
	// declared and announced: the hub subscribes before it declares devices, and relays rarely
	// report again.
	last     map[string]*lastSeen
	values   map[string]map[string]any // id -> capability -> value
	rejected map[string]uint64
	logged   map[string]bool // reason/id pairs already logged
	// needsSetup is the devices report's, and sessions the setup sessions running, by name.
	needsSetup bool
	sessions   map[string]chan contract.SetupStep
}

type lastSeen struct {
	state     []byte
	stateAt   time.Time
	online    bool
	hasOnline bool
	hasState  bool
}

// Stats is the plugin's health as the decoder sees it.
type Stats struct {
	// Up is true while the retained status is online with a supported contract.
	Up bool
	// Rejected counts dropped messages by reason.
	Rejected map[string]uint64
}

// Start subscribes to the plugin's topics.
func (i *Instance) Start(ctx context.Context) error {
	i.Log = logging.OrDiscard(i.Log)
	unsubscribe, err := i.Bus.Subscribe(ctx, i.Root.Filter(), i.handle)
	i.mu.Lock()
	i.unsubscribe = unsubscribe
	i.mu.Unlock()
	return err
}

// Stop unsubscribes. Devices are not reported as lost; the caller drops them.
func (i *Instance) Stop() {
	i.mu.Lock()
	unsubscribe := i.unsubscribe
	i.unsubscribe = nil
	i.mu.Unlock()
	if unsubscribe != nil {
		unsubscribe()
	}
}

// SetDevices replaces the declared devices (plugin-local id -> Device) and the ids of removed ones,
// and re-reports discovery.
func (i *Instance) SetDevices(declared map[string]ident.ID, removed map[string]bool) {
	i.counting.Lock()
	defer i.counting.Unlock()
	i.mu.Lock()
	// A device that leaves, or moves to another id, starts empty where it lands, so the values it
	// had must not hold back the next report that repeats them.
	for id, dev := range i.declared {
		if declared[id] != dev {
			delete(i.values, id)
		}
	}
	i.declared, i.removed = maps.Clone(declared), maps.Clone(removed)
	emit := i.discoveryLocked()
	// Only a discovered list's count depends on what's declared.
	counted := i.discovered != nil
	undeclared := i.undeclaredLocked()
	i.mu.Unlock()
	emit()
	if counted {
		i.sendUndeclared(undeclared)
	}
}

func (i *Instance) key() driver.InstanceKey {
	return driver.InstanceKey{Driver: driver.Plugin, ID: i.Key}
}

func (i *Instance) sendUndeclared(n int) { i.Sink.Undeclared(i.key(), n) }

// DiscoveredProduct is what a plugin's discovered list says a device is, cleaned, so that a field
// that's only space is one it leaves out.
func DiscoveredProduct(d contract.DiscoveredDevice) driver.Product {
	return driver.Product{
		Manufacturer: d.Manufacturer, Model: d.Model, SerialNumber: d.SerialNumber,
		FirmwareVersion: d.FirmwareVersion, HardwareVersion: d.HardwareVersion,
	}.Clean()
}

// ReportProduct is DiscoveredProduct, for a device's report.
func ReportProduct(d contract.DeviceReport) driver.Product {
	return driver.Product{
		Manufacturer: d.Manufacturer, Model: d.Model, SerialNumber: d.SerialNumber,
		FirmwareVersion: d.FirmwareVersion, HardwareVersion: d.HardwareVersion,
	}.Clean()
}

// inventoryLocked is the discovered list for the Sink, sorted by ID, or nil.
func (i *Instance) inventoryLocked() []driver.AppDevice {
	if i.discovered == nil {
		return nil
	}
	out := make([]driver.AppDevice, 0, len(i.discovered))
	for _, d := range i.discovered {
		out = append(out, driver.AppDevice{
			ID: d.ID, Product: DiscoveredProduct(d), Capabilities: slices.Clone(d.Capabilities),
			Ranges: Ranges(d.Ranges), Gamut: capability.GamutOf(d.Gamut), DeviceType: devicetype.Type(d.DeviceType),
			Name: d.Name, Room: d.Room,
		})
	}
	slices.SortFunc(out, func(a, b driver.AppDevice) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Discovered returns a copy of the devices the plugin sees in its app, validated, and false if it
// sends no discovered list.
func (i *Instance) Discovered() ([]contract.DiscoveredDevice, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.discovered == nil {
		return nil, false
	}
	out := make([]contract.DiscoveredDevice, len(i.discovered))
	for n, d := range i.discovered {
		d.Capabilities, d.Ranges = slices.Clone(d.Capabilities), maps.Clone(d.Ranges)
		d.Gamut = contractGamut(capability.GamutOf(d.Gamut))
		out[n] = d
	}
	return out, true
}

// Announced returns what the plugin last said about each device it reported, by its ID.
func (i *Instance) Announced() map[string]driver.Info {
	i.mu.Lock()
	defer i.mu.Unlock()
	return maps.Clone(i.announced)
}

// Stats returns a snapshot of the plugin's health.
func (i *Instance) Stats() Stats {
	i.mu.Lock()
	defer i.mu.Unlock()
	return Stats{Up: i.upLocked(), Rejected: maps.Clone(i.rejected)}
}

// maxProblem is the most of a plugin's error Oikade keeps, so an error page passed on whole can't
// flood oikade status.
const maxProblem = 200

// Problem is what the plugin says is wrong with it as a whole, while its status is online: one line,
// cut to maxProblem runes.
func (i *Instance) Problem() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.problemLocked()
}

func (i *Instance) problemLocked() string {
	if !i.upLocked() {
		return ""
	}
	return oneLine(i.status.Error)
}

// oneLine is s with control characters, newlines among them, as spaces, and cut to maxProblem runes.
func oneLine(s string) string {
	s = strings.Join(strings.FieldsFunc(s, unicode.IsControl), " ")
	if r := []rune(s); len(r) > maxProblem {
		return string(r[:maxProblem-1]) + "…"
	}
	return s
}

// Forget drops what the plugin's last process announced. That process's devices are what it knew,
// and the next must say for itself: until it does, a write has nobody to take it. Devices aren't
// reported as lost, because a restart doesn't lose them.
func (i *Instance) Forget() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.announced = nil
}

// Set publishes a /set command of one or more capabilities, for the plugin to apply as one change.
// The values must already be validated.
func (i *Instance) Set(ctx context.Context, dev ident.ID, values map[string]any) error {
	i.mu.Lock()
	var id string
	for k, d := range i.declared {
		if d == dev {
			id = k
		}
	}
	info, announced := i.announced[id]
	status := i.status
	i.mu.Unlock()
	switch {
	case id == "":
		return fmt.Errorf("device %s is not declared on plugin %s", dev, i.Key)
	case status != nil && status.Contract != contract.Contract:
		return fmt.Errorf("plugin %s speaks contract %d, not %d", i.Key, status.Contract, contract.Contract)
	case status != nil && status.State != contract.Online:
		return fmt.Errorf("plugin %s is offline", i.Key)
	case !announced || !info.Found:
		return fmt.Errorf("device %s is not found by plugin %s", dev, i.Key)
	}
	cmd := contract.SetCommand{ID: id}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(info.Capabilities, name) {
			return fmt.Errorf("device %s has no capability %s", dev, name)
		}
		cmd.Values = append(cmd.Values, contract.SetValue{Capability: name, Value: values[name]})
	}
	payload, err := cmd.Payload()
	if err != nil {
		return err
	}
	return i.Bus.Publish(ctx, i.Root.Set(id), payload, false)
}

func (i *Instance) handle(m mqtt.Message) {
	rest, ok := strings.CutPrefix(m.Topic, string(i.Root)+"/")
	if !ok {
		return
	}
	switch rest {
	case "status":
		i.handleStatus(m.Topic, m.Payload)
		return
	case "_setup/out":
		i.handleSetup(m.Topic, m.Payload, m.Retained)
		return
	case "_setup/in":
		// Our own requests.
		return
	}
	id, sub, _ := strings.Cut(rest, "/")
	if sub == "set" {
		// Our own commands.
		return
	}
	i.mu.Lock()
	wrong := i.status != nil && i.status.Contract != contract.Contract
	if wrong {
		i.rejectLocked(ReasonWrongContract, "", m.Topic)
	}
	i.mu.Unlock()
	if wrong {
		return
	}
	switch {
	case rest == "devices":
		i.handleDevices(m.Topic, m.Payload)
	case sub == "state":
		i.handleState(id, m.Topic, m.Payload)
	case sub == "availability":
		i.handleAvailability(id, m.Topic, m.Payload)
	}
	// Other topics are reserved, and ignored.
}

func (i *Instance) handleStatus(topic string, payload []byte) {
	var s contract.Status
	if err := json.Unmarshal(payload, &s); err != nil || (s.State != contract.Online && s.State != contract.Offline) {
		i.mu.Lock()
		i.rejectLocked(ReasonMalformed, "", topic)
		i.mu.Unlock()
		return
	}
	i.counting.Lock()
	defer i.counting.Unlock()
	i.mu.Lock()
	wasUp, was := i.upLocked(), i.problemLocked()
	i.status = &s
	up, problem := i.upLocked(), i.problemLocked()
	switch problem {
	case was:
	case "":
		i.Log.Info("Plugin no longer reports a problem", "plugin", i.Key)
	default:
		i.Log.Warn("Plugin reported a problem", "plugin", i.Key, "problem", problem)
	}
	var events []func()
	if up && problem != i.told && i.OnProblem != nil {
		i.told = problem
		events = append(events, func() { i.OnProblem(problem) })
	}
	switch {
	case s.Contract != contract.Contract:
		i.rejectLocked(ReasonWrongContract, "", topic)
		// Forget everything learned under a contract we may have misread. An empty, non-nil
		// announcement reports every device as not found.
		i.announced, i.values, i.last, i.discovered, i.undeclared = map[string]driver.Info{}, nil, nil, nil, 0
		i.needsSetup = false
		i.endSessionsLocked("the plugin speaks another contract")
		events = append(events, i.discoveryLocked(), func() {
			i.sendUndeclared(0)
			i.Sink.Inventory(i.key(), nil)
		})
		events = append(events, i.allAvailabilityLocked(false))
	case !up:
		i.endSessionsLocked("the plugin went offline")
		events = append(events, i.allAvailabilityLocked(false))
	case !wasUp:
		events = append(events, i.replayLocked())
	}
	if up && !s.Setup {
		i.endSessionsLocked("the plugin no longer has a setup")
	}
	i.mu.Unlock()
	switch {
	case wasUp && !up:
		i.Log.Info("Plugin went offline", "plugin", i.Key)
	case !wasUp && up:
		i.Log.Info("Plugin came online", "plugin", i.Key)
	}
	for _, e := range events {
		e()
	}
}

func (i *Instance) handleDevices(topic string, payload []byte) {
	var msg contract.Devices
	if err := json.Unmarshal(payload, &msg); err != nil {
		i.mu.Lock()
		i.rejectLocked(ReasonMalformed, "", topic)
		i.mu.Unlock()
		return
	}
	i.counting.Lock()
	defer i.counting.Unlock()
	i.mu.Lock()
	i.announced = map[string]driver.Info{}
	for _, d := range msg.Devices {
		if _, seen := i.announced[d.ID]; seen || !contract.ValidID(d.ID) {
			// The first entry for an ID wins. Logged once per plugin, not per id: an invalid id may
			// be anything, and new each time.
			i.rejectLocked(ReasonMalformed, "", topic)
			continue
		}
		info := driver.Info{Found: d.Found, Error: d.Error, Product: ReportProduct(d)}
		if d.Found {
			for _, c := range d.Capabilities {
				if !capability.Reportable(c) {
					i.rejectLocked(ReasonUnknownCapability, d.ID, topic)
					continue
				}
				if !slices.Contains(info.Capabilities, c) {
					info.Capabilities = append(info.Capabilities, c)
				}
			}
			info.Ranges = i.rangesLocked(d.ID, info.Capabilities, d.Ranges, topic)
			info.Gamut = i.gamutLocked(d.ID, info.Capabilities, d.Gamut, topic)
			info.DeviceType = i.deviceTypeLocked(d.ID, d.DeviceType, topic)
		}
		i.announced[d.ID] = info
	}
	i.undeclared = max(msg.Undeclared, 0)
	i.needsSetup = msg.NeedsSetup
	i.discovered = i.validDiscoveredLocked(msg.Discovered, topic)
	undeclared := i.undeclaredLocked()
	inventory := i.inventoryLocked()
	// Values of capabilities a device no longer announces must not linger.
	for id, vals := range i.values {
		maps.DeleteFunc(vals, func(c string, _ any) bool {
			return !slices.Contains(i.announced[id].Capabilities, c)
		})
	}
	emit := i.discoveryLocked()
	i.mu.Unlock()
	emit()
	i.sendUndeclared(undeclared)
	i.Sink.Inventory(i.key(), inventory)
}

func (i *Instance) handleState(id, topic string, payload []byte) {
	now := i.Now()
	i.mu.Lock()
	var state contract.State
	if err := json.Unmarshal(payload, &state); err != nil {
		i.rejectLocked(ReasonMalformed, id, topic)
		i.mu.Unlock()
		return
	}
	l := i.lastLocked(id)
	l.state, l.stateAt, l.hasState = payload, now, true
	var emit func()
	if _, ok := i.declared[id]; ok {
		emit = i.applyStateLocked(id, state, now, topic)
	} else {
		i.rejectUndeclaredLocked(id, topic)
	}
	i.mu.Unlock()
	if emit != nil {
		emit()
	}
}

func (i *Instance) handleAvailability(id, topic string, payload []byte) {
	state := string(payload)
	i.mu.Lock()
	if state != contract.Online && state != contract.Offline {
		i.rejectLocked(ReasonMalformed, id, topic)
		i.mu.Unlock()
		return
	}
	l := i.lastLocked(id)
	l.online, l.hasOnline = state == contract.Online, true
	dev, declared := i.declared[id]
	if !declared {
		i.rejectUndeclaredLocked(id, topic)
	}
	// A device can't be online while its plugin is known to be down.
	online := l.online && (i.status == nil || i.upLocked())
	i.mu.Unlock()
	if declared {
		i.Sink.Availability(dev, online)
	}
}

// applyStateLocked diffs a state object against the last values and returns the events to send
// after unlocking. A null drops a value, and a value left out stays. topic is empty for replays,
// which neither count rejections again nor log.
func (i *Instance) applyStateLocked(id string, state contract.State, at time.Time, topic string) func() {
	dev := i.declared[id]
	info, announced := i.announced[id]
	if !announced {
		// Wait for the devices topic; the state is replayed when it arrives.
		return nil
	}
	var updates []driver.Update
	for _, name := range slices.Sorted(maps.Keys(state)) {
		if !capability.Reportable(name) {
			i.rejectLocked(ReasonUnknownCapability, id, topic)
			continue
		}
		if !slices.Contains(info.Capabilities, name) {
			i.rejectLocked(ReasonUnannouncedCapability, id, topic)
			continue
		}
		var v any
		if state[name] != nil {
			var err error
			if v, err = capability.Validate(name, state[name]); err != nil {
				i.rejectLocked(ReasonInvalidValue, id, topic)
				continue
			}
		}
		if i.values == nil {
			i.values = map[string]map[string]any{}
		}
		if i.values[id] == nil {
			i.values[id] = map[string]any{}
		}
		prev, had := i.values[id][name]
		if !driver.Differs(prev, had, v) {
			continue
		}
		if v == nil {
			delete(i.values[id], name)
		} else {
			i.values[id][name] = v
		}
		updates = append(updates, driver.Update{Device: dev, Capability: name, Value: v, Previous: prev, Time: at})
	}
	return func() {
		i.Sink.Seen(dev, at)
		if len(updates) > 0 {
			i.Sink.Changed(updates...)
		}
	}
}

// replayLocked re-applies the last state and availability of every declared device.
func (i *Instance) replayLocked() func() {
	var events []func()
	for _, id := range slices.Sorted(maps.Keys(i.declared)) {
		l := i.last[id]
		if l == nil {
			continue
		}
		if l.hasOnline {
			dev, online := i.declared[id], l.online && (i.status == nil || i.upLocked())
			events = append(events, func() { i.Sink.Availability(dev, online) })
		}
		if l.hasState {
			var state contract.State
			if json.Unmarshal(l.state, &state) == nil {
				if e := i.applyStateLocked(id, state, l.stateAt, ""); e != nil {
					events = append(events, e)
				}
			}
		}
	}
	return func() {
		for _, e := range events {
			e()
		}
	}
}

// discoveryLocked computes discovery events, followed by replays; call the returned func after
// unlocking. Until the devices topic is seen there is nothing to report, so devices stay waiting.
func (i *Instance) discoveryLocked() func() {
	type found struct {
		dev  ident.ID
		info driver.Info
	}
	var events []found
	if i.announced != nil {
		for id, dev := range i.declared {
			events = append(events, found{dev, i.announced[id]})
		}
	}
	replay := i.replayLocked()
	return func() {
		for _, e := range events {
			i.Sink.Discovered(e.dev, e.info)
		}
		replay()
	}
}

// validDiscoveredLocked drops discovered devices with an invalid or repeated ID, and capabilities
// not in the registry, counting each as rejected. It keeps nil apart from empty.
func (i *Instance) validDiscoveredLocked(discovered []contract.DiscoveredDevice, topic string) []contract.DiscoveredDevice {
	if discovered == nil {
		return nil
	}
	valid := make([]contract.DiscoveredDevice, 0, len(discovered))
	seen := map[string]bool{}
	for _, d := range discovered {
		if !contract.ValidID(d.ID) || seen[d.ID] {
			// Logged once per plugin, not per id: an invalid id may be anything, and new each time.
			i.rejectLocked(ReasonMalformed, "", topic)
			continue
		}
		seen[d.ID] = true
		var caps []string
		for _, c := range d.Capabilities {
			if !capability.Reportable(c) {
				i.rejectLocked(ReasonUnknownCapability, d.ID, topic)
				continue
			}
			if !slices.Contains(caps, c) {
				caps = append(caps, c)
			}
		}
		d.Capabilities = caps
		d.Ranges = contractRanges(i.rangesLocked(d.ID, caps, d.Ranges, topic))
		d.Gamut = contractGamut(i.gamutLocked(d.ID, caps, d.Gamut, topic))
		d.DeviceType = string(i.deviceTypeLocked(d.ID, d.DeviceType, topic))
		valid = append(valid, d)
	}
	return valid
}

// rangesLocked are the ranges a device may have, counting each other as rejected and dropping it, so
// the device covers that capability's whole range.
func (i *Instance) rangesLocked(id string, capabilities []string, ranges map[string]contract.Range, topic string) map[string]capability.Range {
	var out map[string]capability.Range
	for _, name := range slices.Sorted(maps.Keys(ranges)) {
		if reason, err := CheckRange(capabilities, name, ranges[name]); err != nil {
			i.rejectLocked(reason, id, topic)
			continue
		}
		if out == nil {
			out = map[string]capability.Range{}
		}
		out[name] = capability.Range(ranges[name])
	}
	return out
}

// CheckRange says why a device with these capabilities can't report r as its range of one, and the
// reason Oikade counts it under: a capability Oikade doesn't know or the device lacks, one that isn't
// a number, or a range that's empty or reaches past the capability's own.
func CheckRange(capabilities []string, name string, r contract.Range) (reason string, err error) {
	switch _, known := capability.Lookup(name); {
	case !known:
		return ReasonUnknownCapability, fmt.Errorf("a range of %s, which Oikade doesn't know", name)
	case !slices.Contains(capabilities, name):
		return ReasonUnannouncedCapability, fmt.Errorf("a range of %s, which it doesn't announce", name)
	}
	if err := capability.CheckRange(name, capability.Range(r)); err != nil {
		return ReasonInvalidValue, err
	}
	return "", nil
}

// Ranges are a device's ranges as Oikade keeps them.
func Ranges(ranges map[string]contract.Range) map[string]capability.Range {
	if ranges == nil {
		return nil
	}
	out := make(map[string]capability.Range, len(ranges))
	for name, r := range ranges {
		out[name] = capability.Range(r)
	}
	return out
}

func contractRanges(ranges map[string]capability.Range) map[string]contract.Range {
	if ranges == nil {
		return nil
	}
	out := make(map[string]contract.Range, len(ranges))
	for name, r := range ranges {
		out[name] = contract.Range(r)
	}
	return out
}

// gamutLocked is the gamut a device may have, or the zero Gamut, counting any other as rejected, so
// the device's colours aren't fitted.
func (i *Instance) gamutLocked(id string, capabilities []string, g *contract.Gamut, topic string) color.Gamut {
	if g == nil {
		return color.Gamut{}
	}
	if reason, err := CheckGamut(capabilities, *g); err != nil {
		i.rejectLocked(reason, id, topic)
		return color.Gamut{}
	}
	return capability.GamutOf(g)
}

// CheckGamut says why a device with these capabilities can't report g as its gamut, and the reason
// Oikade counts it under: a device without hue, or a point outside 0 to 1, or points that make no
// triangle.
func CheckGamut(capabilities []string, g contract.Gamut) (reason string, err error) {
	if !slices.Contains(capabilities, capability.Hue) {
		return ReasonUnannouncedCapability, fmt.Errorf("a gamut, but it doesn't announce %s", capability.Hue)
	}
	if err := capability.CheckGamut(capability.GamutOf(&g)); err != nil {
		return ReasonInvalidValue, err
	}
	return "", nil
}

func contractGamut(g color.Gamut) *contract.Gamut {
	if g.IsZero() {
		return nil
	}
	return &contract.Gamut{Red: contract.XY(g.Red), Green: contract.XY(g.Green), Blue: contract.XY(g.Blue)}
}

// deviceTypeLocked is a device type the contract allows, or empty, counting any other as rejected.
// The device itself stays: only what it is falls back to what its capabilities say.
func (i *Instance) deviceTypeLocked(id, t, topic string) devicetype.Type {
	if !contract.ValidDeviceType(t) {
		i.rejectLocked(ReasonUnknownDeviceType, id, topic)
		return ""
	}
	return devicetype.Type(t)
}

// undeclaredLocked counts the discovered devices neither declared nor removed, or returns the
// plugin's own count if it sends no discovered list.
func (i *Instance) undeclaredLocked() int {
	if i.discovered == nil {
		return i.undeclared
	}
	n := 0
	for _, d := range i.discovered {
		if _, ok := i.declared[d.ID]; !ok && !i.removed[d.ID] {
			n++
		}
	}
	return n
}

func (i *Instance) allAvailabilityLocked(online bool) func() {
	devs := slices.Collect(maps.Values(i.declared))
	return func() {
		for _, d := range devs {
			i.Sink.Availability(d, online)
		}
	}
}

func (i *Instance) upLocked() bool {
	return i.status != nil && i.status.State == contract.Online && i.status.Contract == contract.Contract
}

// maxUnseen bounds what's kept per ID that no Device has, since anything on the broker can publish
// under the plugin's root with an ID it makes up: the latest state and availability of that many,
// and the rejections logged for that many reason and ID pairs.
const maxUnseen = 1024

// lastLocked is where id's latest state and availability go. Past maxUnseen IDs, an undeclared
// one's are kept nowhere.
func (i *Instance) lastLocked(id string) *lastSeen {
	if i.last == nil {
		i.last = map[string]*lastSeen{}
	}
	if i.last[id] == nil {
		if _, declared := i.declared[id]; !declared && len(i.last) >= maxUnseen+len(i.declared) {
			return &lastSeen{}
		}
		i.last[id] = &lastSeen{}
	}
	return i.last[id]
}

// rejectUndeclaredLocked rejects a message for an id no Device has, unless it's a removed device's,
// or no devices have been declared yet.
func (i *Instance) rejectUndeclaredLocked(id, topic string) {
	if i.declared != nil && !i.removed[id] {
		i.rejectLocked(ReasonUndeclaredDevice, id, topic)
	}
}

// rejectLocked counts a dropped message and logs the first one per reason and id, or past
// maxUnseen pairs, per reason. An empty topic marks a replay, which was counted when it first
// arrived.
func (i *Instance) rejectLocked(reason, id, topic string) {
	if topic == "" {
		return
	}
	if i.rejected == nil {
		i.rejected, i.logged = map[string]uint64{}, map[string]bool{}
	}
	i.rejected[reason]++
	k := reason + "/" + id
	if !i.logged[k] && len(i.logged) >= maxUnseen {
		k = reason + "/"
	}
	if !i.logged[k] {
		i.logged[k] = true
		i.Log.Info("Rejected plugin message", "plugin", i.Key, "reason", reason, "topic", topic)
	}
}
