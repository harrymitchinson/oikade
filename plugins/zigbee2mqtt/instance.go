package zigbee2mqtt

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

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
)

// earlyLimit bounds the topics held for the next device list.
const earlyLimit = 4096

// defaultGetInterval paces the /get requests after a device list, so that a large network doesn't
// flood the broker, or Zigbee2MQTT's queue behind it.
const defaultGetInterval = 200 * time.Millisecond

// Instance follows one Zigbee2MQTT on the bus.
type Instance struct {
	Key       ident.ID
	BaseTopic string
	Bus       mqtt.Bus
	Sink      driver.Sink
	Now       func() time.Time
	Log       *slog.Logger
	// OnBridgeState, if set, hears <base>/bridge/state. OnListed, if set, runs after each device list
	// and whatever it resolved.
	OnBridgeState func(online bool)
	OnListed      func()
	// OnBridgeInfo, if set, hears <base>/bridge/info, which holds Zigbee2MQTT's whole configuration,
	// its network key included: read only what's needed from it, and never log it.
	OnBridgeInfo func(payload []byte)
	// getInterval is the time between /get requests. Zero is defaultGetInterval.
	getInterval time.Duration
	// requested, if set, runs when a round of /get requests ends. Tests wait for it.
	requested func()

	mu          sync.Mutex
	ctx         context.Context
	unsubscribe func()
	stopGets    context.CancelFunc
	declared    map[string]ident.ID       // IEEE address -> Device
	paired      map[string]*paired        // IEEE address -> paired device
	byName      map[string]string         // friendly name -> IEEE address
	values      map[string]map[string]any // IEEE address -> capability -> value
	offline     map[string]bool           // IEEE address -> whether its last availability was offline
	// early holds the latest message on each topic that resolves to no device, until the next device
	// list, which may be what resolves it: a broker sends retained messages in any order, and a new
	// device can report before it's listed.
	early map[string][]byte
	// kept holds what Set kept from a light that's off, until it's sent with an on. offSent is an off
	// sent to a device that it hasn't reported yet, and so not off as far as values says.
	kept    map[string]map[string]any // IEEE address -> capability -> value
	offSent map[string]bool           // IEEE address -> whether an off has gone unreported
	// sending is held while a /set is worked out and sent, so that kept values go once, and in
	// order with the writes around them.
	sending sync.Mutex
}

type paired struct {
	bindings []binding
	info     driver.Info
}

func (p *paired) binding(c string) (binding, bool) {
	idx := slices.IndexFunc(p.bindings, func(b binding) bool { return b.capability == c })
	if idx < 0 {
		return binding{}, false
	}
	return p.bindings[idx], true
}

// Start subscribes to the instance's topics.
func (i *Instance) Start(ctx context.Context) error {
	i.Log = logging.OrDiscard(i.Log)
	i.mu.Lock()
	i.ctx = ctx
	i.mu.Unlock()
	unsubscribe, err := i.Bus.Subscribe(ctx, i.BaseTopic+"/#", i.handle)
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
	// A device list taken in meanwhile starts no round.
	i.ctx = nil
	if i.stopGets != nil {
		i.stopGets()
	}
	i.mu.Unlock()
	if unsubscribe != nil {
		unsubscribe()
	}
}

// SetDevices replaces the declared devices (IEEE address -> Device) and re-reports discovery.
func (i *Instance) SetDevices(declared map[string]ident.ID) {
	i.mu.Lock()
	i.declared = maps.Clone(declared)
	emit := i.discoveryLocked()
	i.mu.Unlock()
	emit()
}

// Set publishes one /set command with every value, which Zigbee2MQTT applies together, as a light's
// state and brightness. It refuses a set of none, or one with a capability the device lacks.
//
// A value Zigbee2MQTT would take as an on, such as a brightness, isn't sent to a light that's off,
// or goes off in the set, because writing it mustn't turn the light on. Set keeps it and reports it
// as the light's. It goes with the next on, or as soon as the light is seen to come on another way.
func (i *Instance) Set(ctx context.Context, dev ident.ID, values ...contract.SetValue) error {
	if len(values) == 0 {
		return fmt.Errorf("a set of nothing for device %s", dev)
	}
	i.sending.Lock()
	defer i.sending.Unlock()
	i.mu.Lock()
	ieee := i.ieeeLocked(dev)
	command, keep, err := i.commandLocked(dev, ieee, values)
	i.mu.Unlock()
	if err != nil {
		return err
	}
	if len(command) > 0 {
		payload, err := json.Marshal(command)
		if err != nil {
			return err
		}
		// Address by IEEE: the friendly name is Zigbee2MQTT's own and may change at any time.
		if err := i.Bus.Publish(ctx, i.BaseTopic+"/"+ieee+"/set", payload, false); err != nil {
			return err
		}
	}
	now := i.Now()
	i.mu.Lock()
	updates := i.sentLocked(dev, ieee, values, keep, now)
	i.mu.Unlock()
	if len(updates) > 0 {
		i.Sink.Changed(updates...)
		i.Sink.Seen(dev, now)
	}
	return nil
}

// commandLocked is a set's /set command, by property, and what of the set to keep from a light
// that's off, by capability.
func (i *Instance) commandLocked(dev ident.ID, ieee string, values []contract.SetValue) (command, keep map[string]any, err error) {
	p := i.paired[ieee]
	if ieee == "" || p == nil {
		return nil, nil, fmt.Errorf("device %s is not paired with %s", dev, i.Key)
	}
	on := onIn(values)
	// A light not heard from yet may be off. One with no on can't be, nor can it be sent its value later.
	_, switched := p.binding(capability.On)
	off := switched && (on == false || on == nil && (i.values[ieee][capability.On] != true || i.offSent[ieee]))
	command, keep = make(map[string]any, len(values)), map[string]any{}
	properties := map[string]bool{}
	for _, v := range values {
		b, ok := p.binding(v.Capability)
		if !ok {
			return nil, nil, fmt.Errorf("device %s has no capability %s", dev, v.Capability)
		}
		b = b.setter()
		if properties[b.property] {
			return nil, nil, fmt.Errorf("device %s sets %s twice", dev, b.property)
		}
		properties[b.property] = true
		if b.turnsOn && off {
			keep[v.Capability] = v.Value
			continue
		}
		command[b.property] = b.encode(v.Value)
	}
	if on == true {
		for c, v := range i.kept[ieee] {
			if b, ok := p.binding(c); ok {
				if b = b.setter(); !properties[b.property] {
					command[b.property] = b.encode(v)
				}
			}
		}
	}
	return command, keep, nil
}

// sentLocked takes in a set that's been sent: what it kept, what it sent instead of a value kept,
// and an off the light hasn't reported yet. It returns the kept values that change the light's.
func (i *Instance) sentLocked(dev ident.ID, ieee string, values []contract.SetValue, keep map[string]any, now time.Time) []driver.Update {
	switch onIn(values) {
	case true:
		delete(i.kept, ieee)
		delete(i.offSent, ieee)
	case false:
		if i.offSent == nil {
			i.offSent = map[string]bool{}
		}
		i.offSent[ieee] = true
	}
	for _, v := range values {
		if _, kept := keep[v.Capability]; !kept {
			delete(i.kept[ieee], v.Capability)
		}
	}
	var updates []driver.Update
	for _, c := range slices.Sorted(maps.Keys(keep)) {
		if i.kept == nil {
			i.kept = map[string]map[string]any{}
		}
		if i.kept[ieee] == nil {
			i.kept[ieee] = map[string]any{}
		}
		i.kept[ieee][c] = keep[c]
		if u, changed := i.storeLocked(dev, ieee, c, keep[c], now); changed {
			updates = append(updates, u)
		}
	}
	if len(i.kept[ieee]) == 0 {
		delete(i.kept, ieee)
	}
	return updates
}

// onIn is a set's value of on, or nil if it has none.
func onIn(values []contract.SetValue) any {
	for _, v := range values {
		if v.Capability == capability.On {
			return v.Value
		}
	}
	return nil
}

// sendKept sends what Set kept for a light that's come on, unless an off has gone to it since. It
// runs apart from the handler that saw the light come on, which a publish mustn't block.
func (i *Instance) sendKept(dev ident.ID) {
	i.sending.Lock()
	defer i.sending.Unlock()
	i.mu.Lock()
	ctx, ieee := i.ctx, i.ieeeLocked(dev)
	p, kept := i.paired[ieee], i.kept[ieee]
	if ctx == nil || p == nil || len(kept) == 0 || i.values[ieee][capability.On] != true || i.offSent[ieee] {
		i.mu.Unlock()
		return
	}
	// Taken before it's sent, so that the light's report of it is its own.
	delete(i.kept, ieee)
	i.mu.Unlock()
	command := make(map[string]any, len(kept))
	for c, v := range kept {
		if b, ok := p.binding(c); ok {
			b = b.setter()
			command[b.property] = b.encode(v)
		}
	}
	payload, err := json.Marshal(command)
	if err == nil {
		err = i.Bus.Publish(ctx, i.BaseTopic+"/"+ieee+"/set", payload, false)
	}
	if err != nil {
		// Kept again, they go with the light's next report of on.
		i.Log.Warn("Could not send kept values to light", "device", dev, "err", err)
		i.mu.Lock()
		i.kept[ieee] = kept
		i.mu.Unlock()
	}
}

// ieeeLocked is a declared Device's IEEE address, or "".
func (i *Instance) ieeeLocked(dev ident.ID) string {
	for addr, d := range i.declared {
		if d == dev {
			return addr
		}
	}
	return ""
}

func (i *Instance) handle(m mqtt.Message) {
	rest, ok := strings.CutPrefix(m.Topic, i.BaseTopic+"/")
	if !ok {
		return
	}
	switch {
	case rest == "bridge/devices":
		i.handleDevices(m.Payload)
	case rest == "bridge/state":
		if i.OnBridgeState != nil {
			i.OnBridgeState(onlinePayload(m.Payload))
		}
	case rest == "bridge/info":
		if i.OnBridgeInfo != nil {
			i.OnBridgeInfo(m.Payload)
		}
	case strings.HasPrefix(rest, "bridge/"):
	case i.ownCommand(rest):
	case i.hold(rest, m.Payload):
	default:
		i.handleDevice(rest, m.Payload)
	}
}

// ownCommand says whether a topic is a /get or a /set sent to an IEEE address, as the plugin sends
// them: the broker echoes them back, and they mustn't be held for the next device list.
func (i *Instance) ownCommand(rest string) bool {
	ieee, ok := strings.CutSuffix(rest, "/get")
	if !ok {
		ieee, ok = strings.CutSuffix(rest, "/set")
	}
	return ok && isIEEE(ieee)
}

// isIEEE says whether s is an IEEE address as Zigbee2MQTT writes one, such as 0x00124b0000000004.
func isIEEE(s string) bool {
	hex, ok := strings.CutPrefix(s, "0x")
	return ok && len(hex) == 16 && strings.Trim(hex, "0123456789abcdef") == ""
}

// hold keeps a message that resolves to no device for the next device list, and says whether it did.
func (i *Instance) hold(rest string, payload []byte) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	name := strings.TrimSuffix(rest, "/availability")
	if _, ok := i.deviceLocked(name); ok {
		delete(i.early, rest) // This is newer, and a replay must not undo it.
		return false
	}
	if i.early == nil {
		i.early = map[string][]byte{}
	}
	if _, held := i.early[rest]; held || len(i.early) < earlyLimit {
		i.early[rest] = slices.Clone(payload)
	}
	return true
}

func (i *Instance) handleDevice(rest string, payload []byte) {
	if name, ok := strings.CutSuffix(rest, "/availability"); ok {
		i.handleAvailability(name, payload)
		return
	}
	// A friendly name set in the Zigbee2MQTT web UI may contain slashes, so any other topic is a
	// device's state if it resolves to one. Commands such as <name>/set don't.
	i.handleState(rest, payload)
}

func (i *Instance) handleDevices(payload []byte) {
	var list []bridgeDevice
	if err := json.Unmarshal(payload, &list); err != nil {
		i.Log.Error("Failed to parse Zigbee2MQTT device list", "err", err, "instance", i.Key)
		return
	}
	// Built before locking, since it reads the definitions, which come from the network.
	var inventory []driver.AppDevice
	pairedByIEEE, byName := map[string]*paired{}, map[string]string{}
	for _, d := range list {
		if d.Type == "Coordinator" || d.Definition == nil {
			continue
		}
		bs := bindings(d.Definition.Exposes)
		firmware, _ := d.SoftwareBuildID.(string)
		p := &paired{bindings: bs, info: driver.Info{
			Found: true, Manufacturer: d.Definition.Vendor, Model: d.Definition.Model,
			FirmwareVersion: firmware, DeviceType: deviceType(d.Definition.Exposes),
		}}
		for _, b := range bs {
			p.info.Capabilities = append(p.info.Capabilities, b.capability)
		}
		pairedByIEEE[d.IEEEAddress] = p
		byName[d.FriendlyName] = d.IEEEAddress
		app := driver.AppDevice{
			ID: d.IEEEAddress, Product: p.info.Product,
			Capabilities: slices.Clone(p.info.Capabilities), DeviceType: p.info.DeviceType,
		}
		// Zigbee2MQTT names a device by its IEEE address until you rename it.
		if d.FriendlyName != d.IEEEAddress {
			app.Name = d.FriendlyName
		}
		inventory = append(inventory, app)
	}
	// Added after every name, so an address wins over a friendly name that equals it.
	for ieee := range pairedByIEEE {
		byName[ieee] = ieee
	}
	i.mu.Lock()
	i.paired, i.byName = pairedByIEEE, byName
	// What a device no longer has, or a device that left, has lost its value everywhere else, so
	// its next report isn't a repeat.
	for _, m := range []map[string]map[string]any{i.values, i.kept} {
		maps.DeleteFunc(m, func(ieee string, values map[string]any) bool {
			p := i.paired[ieee]
			if p == nil {
				return true
			}
			maps.DeleteFunc(values, func(c string, _ any) bool {
				_, ok := p.binding(c)
				return !ok
			})
			return false
		})
	}
	maps.DeleteFunc(i.offSent, func(ieee string, _ bool) bool { return i.paired[ieee] == nil })
	emit := i.discoveryLocked()
	early := i.early
	i.early = nil
	i.mu.Unlock()
	emit()
	if inventory == nil {
		inventory = []driver.AppDevice{}
	}
	slices.SortFunc(inventory, func(a, b driver.AppDevice) int { return strings.Compare(a.ID, b.ID) })
	i.Sink.Inventory(driver.InstanceKey{Driver: driver.Zigbee2MQTT, ID: i.Key}, inventory)
	for _, rest := range slices.Sorted(maps.Keys(early)) {
		i.handleDevice(rest, early[rest])
	}
	i.requestState()
	if i.OnListed != nil {
		i.OnListed()
	}
}

type request struct {
	ieee, property, capability string
}

// requestState asks for each value a device can be asked for and that nothing has reported, such
// as a device that doesn't retain its state. A device Zigbee2MQTT says is offline isn't asked. It
// runs after the held messages are replayed, so a retained value is neither asked for again nor
// overwritten. A device list replaces the last round.
//
// A reply is a state message like any other, and the first value of a capability counts as no
// change, so it fires nothing a retained value wouldn't. A device that doesn't answer, such as one
// asleep, leaves its value unknown: Zigbee2MQTT says nothing, and neither does Oikade.
func (i *Instance) requestState() {
	i.mu.Lock()
	if i.stopGets != nil {
		i.stopGets()
	}
	if i.ctx == nil {
		i.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(i.ctx)
	i.stopGets = cancel
	var requests []request
	for _, ieee := range slices.Sorted(maps.Keys(i.paired)) {
		// The plugin declares every paired device as it takes in the list, before this runs.
		if _, ok := i.declared[ieee]; !ok || i.offline[ieee] {
			continue
		}
		for _, b := range i.paired[ieee].bindings {
			if b.get && !i.knownLocked(ieee, b.capability) {
				requests = append(requests, request{ieee, b.setter().property, b.capability})
			}
		}
	}
	i.mu.Unlock()
	go i.get(ctx, requests)
}

// get sends requests one interval apart, skipping any value reported meanwhile.
func (i *Instance) get(ctx context.Context, requests []request) {
	if i.requested != nil {
		defer i.requested()
	}
	interval := i.getInterval
	if interval <= 0 {
		interval = defaultGetInterval
	}
	t := time.NewTimer(interval)
	defer t.Stop()
	for _, r := range requests {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(interval)
		i.mu.Lock()
		skip := i.knownLocked(r.ieee, r.capability) || i.offline[r.ieee]
		i.mu.Unlock()
		if skip {
			continue
		}
		// Zigbee2MQTT's documented payload names one property, with an empty value. It's addressed
		// by IEEE, like a /set.
		payload, _ := json.Marshal(map[string]string{r.property: ""})
		if err := i.Bus.Publish(ctx, i.BaseTopic+"/"+r.ieee+"/get", payload, false); err != nil {
			// The broker has gone. When it's back, it replays what's retained, and the next device
			// list asks again.
			i.Log.Debug("Stopped requesting device state", "instance", i.Key, "err", err)
			return
		}
	}
}

func (i *Instance) knownLocked(ieee, c string) bool {
	_, ok := i.values[ieee][c]
	return ok
}

// discoveryLocked computes discovery events; call the returned func after unlocking.
func (i *Instance) discoveryLocked() func() {
	type found struct {
		dev  ident.ID
		info driver.Info
	}
	events := make([]found, 0, len(i.declared))
	for ieee, dev := range i.declared {
		info := driver.Info{}
		if p, ok := i.paired[ieee]; ok {
			info = p.info
		}
		events = append(events, found{dev, info})
	}
	undeclared := 0
	for ieee := range i.paired {
		if _, ok := i.declared[ieee]; !ok {
			undeclared++
		}
	}
	known := i.paired != nil
	return func() {
		for _, e := range events {
			i.Sink.Discovered(e.dev, e.info)
		}
		if known {
			i.Sink.Undeclared(driver.InstanceKey{Driver: driver.Zigbee2MQTT, ID: i.Key}, undeclared)
		}
	}
}

func (i *Instance) handleAvailability(name string, payload []byte) {
	online := onlinePayload(payload)
	i.mu.Lock()
	dev, ok := i.deviceLocked(name)
	if ok {
		if i.offline == nil {
			i.offline = map[string]bool{}
		}
		i.offline[i.byName[name]] = !online
	}
	i.mu.Unlock()
	if ok {
		i.Sink.Availability(dev, online)
	}
}

func (i *Instance) handleState(name string, payload []byte) {
	now := i.Now()
	dev, updates, comesOn, ok := i.takeState(name, payload, now)
	if !ok {
		return
	}
	if len(updates) > 0 {
		i.Sink.Changed(updates...)
	}
	i.Sink.Seen(dev, now)
	if comesOn {
		go i.sendKept(dev)
	}
}

// takeState decodes a state payload for the device it names, keeps its values, and returns what
// changed, and whether it's a light that's on with values kept to send it. It says false for a
// topic that isn't a device's state, or a payload that isn't an object.
func (i *Instance) takeState(name string, payload []byte, now time.Time) (dev ident.ID, updates []driver.Update, comesOn, ok bool) {
	i.mu.Lock()
	// Deferred, so that a payload that panics in decoding can't leave every later message waiting.
	defer i.mu.Unlock()
	// Most topics under the base, such as <name>/set, aren't a device's state: resolve before
	// decoding.
	dev, ok = i.deviceLocked(name)
	var state map[string]any
	if !ok || json.Unmarshal(payload, &state) != nil {
		return ident.ID{}, nil, false, false
	}
	ieee := i.byName[name]
	kept := i.kept[ieee]
	var on any
	for _, b := range i.paired[ieee].bindings {
		raw, ok := state[b.property]
		if !ok {
			continue
		}
		v, err := b.decode(raw)
		if err != nil {
			i.Log.Debug("Ignored invalid value", "device", dev, "capability", b.capability, "err", err)
			continue
		}
		if b.capability == capability.On {
			on = v
		}
		// The light still has the value from before it went off, and will until the kept one is sent.
		if _, ok := kept[b.capability]; ok {
			continue
		}
		if u, changed := i.storeLocked(dev, ieee, b.capability, v, now); changed {
			updates = append(updates, u)
		}
	}
	if on == false {
		delete(i.offSent, ieee)
	}
	return dev, updates, on == true && len(kept) > 0 && !i.offSent[ieee], true
}

// storeLocked keeps a device's value, and returns the update if it's changed.
func (i *Instance) storeLocked(dev ident.ID, ieee, c string, v any, now time.Time) (driver.Update, bool) {
	if i.values == nil {
		i.values = map[string]map[string]any{}
	}
	if i.values[ieee] == nil {
		i.values[ieee] = map[string]any{}
	}
	prev, had := i.values[ieee][c]
	if had && prev == v {
		return driver.Update{}, false
	}
	i.values[ieee][c] = v
	return driver.Update{Device: dev, Capability: c, Value: v, Previous: prev, Time: now}, true
}

// deviceLocked resolves a friendly name or IEEE address to a declared, paired Device.
func (i *Instance) deviceLocked(name string) (ident.ID, bool) {
	ieee, ok := i.byName[name]
	if !ok {
		return ident.ID{}, false
	}
	dev, ok := i.declared[ieee]
	return dev, ok
}
