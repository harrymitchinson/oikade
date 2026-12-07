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

// settle is how long a light is given to report a write it's been sent. Until then, what it reports
// may be from before it took the write.
const settle = 10 * time.Second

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
	// afterFunc runs f once d has passed. Nil is time.AfterFunc.
	afterFunc func(d time.Duration, f func())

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
	// kept holds what Set kept from a light that's off, until the light reports it once it's sent,
	// or settle has passed. offSent is when an off went to a device that hasn't reported it yet, and
	// so isn't off as far as values says.
	kept    map[string]map[string]keptValue // IEEE address -> capability -> value
	offSent map[string]time.Time            // IEEE address -> when an off went unreported
	// sending is held while a /set is worked out and sent, so that kept values go once, and in
	// order with the writes around them. reporting is held while values are taken in and reported,
	// so that the Sink hears them in the order they were taken. Neither is taken while the other is
	// held, except sending then reporting.
	sending, reporting sync.Mutex
}

type keptValue struct {
	value any
	// back is the value as the light reports it once it has it.
	back any
	// sent is when the value went to the light, zero until it has.
	sent time.Time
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
// state and brightness. It refuses a set of none, one with a capability the device lacks, a hue or a
// saturation alone, and a white with a colour: the engine and the Matter bridge send a light's colour
// as one or the other.
//
// A light's brightness, white or colour isn't sent to a light that's off, or goes off in the set:
// writing a brightness mustn't turn the light on, and a light that's off doesn't take a white or a
// colour. Set keeps it and reports it as the light will once it has it. It goes with the next on,
// or as soon as the light is seen to come on another way.
func (i *Instance) Set(ctx context.Context, dev ident.ID, values ...contract.SetValue) error {
	if len(values) == 0 {
		return fmt.Errorf("a set of nothing for device %s", dev)
	}
	i.sending.Lock()
	defer i.sending.Unlock()
	now := i.Now()
	i.mu.Lock()
	ieee := i.ieeeLocked(dev)
	payload, keep, err := i.commandLocked(dev, ieee, values, now)
	offBefore, wasOff := i.offSent[ieee]
	off := err == nil && onIn(values) == false
	if off {
		// Before it's sent, so that the light's report of it can't come first.
		if i.offSent == nil {
			i.offSent = map[string]time.Time{}
		}
		i.offSent[ieee] = now
	}
	i.mu.Unlock()
	if err != nil {
		return err
	}
	if payload != nil {
		// Address by IEEE: the friendly name is Zigbee2MQTT's own and may change at any time.
		if err := i.Bus.Publish(ctx, i.BaseTopic+"/"+ieee+"/set", payload, false); err != nil {
			i.mu.Lock()
			switch {
			case !off:
			case wasOff:
				i.offSent[ieee] = offBefore
			default:
				delete(i.offSent, ieee)
			}
			i.mu.Unlock()
			return err
		}
	}
	i.reporting.Lock()
	defer i.reporting.Unlock()
	i.mu.Lock()
	updates := i.sentLocked(dev, ieee, values, keep, now)
	i.mu.Unlock()
	if len(updates) > 0 {
		i.Sink.Changed(updates...)
		i.Sink.Seen(dev, now)
	}
	return nil
}

// commandLocked is a set's /set payload, nil if there's nothing to send, and what of the set to keep
// from a light that's off, by capability.
func (i *Instance) commandLocked(dev ident.ID, ieee string, values []contract.SetValue, now time.Time) (payload []byte, keep map[string]any, err error) {
	p := i.paired[ieee]
	if ieee == "" || p == nil {
		return nil, nil, fmt.Errorf("device %s is not paired with %s", dev, i.Key)
	}
	if err := p.check(dev, values); err != nil {
		return nil, nil, err
	}
	on := onIn(values)
	// A light not heard from yet may be off. One with no on can't be, nor can it be sent its value later.
	_, switched := p.binding(capability.On)
	off := switched && (on == false || on == nil && (i.values[ieee][capability.On] != true || i.offPendingLocked(ieee, now)))
	send, keep := make(map[string]any, len(values)), map[string]any{}
	for _, v := range values {
		if b, _ := p.binding(v.Capability); b.whenOn && off {
			keep[v.Capability] = v.Value
		} else {
			send[v.Capability] = v.Value
		}
	}
	// A light coming on in a colour has no white.
	if _, ok := keep[capability.Hue]; ok {
		if _, ok := p.binding(capability.ColorTemperature); ok {
			keep[capability.ColorTemperature] = nil
		}
	}
	if on == true {
		for c, v := range i.unsentLocked(ieee) {
			if !replacedBy(c, values) {
				send[c] = v
			}
		}
	}
	command := p.command(send)
	if len(command) == 0 {
		return nil, keep, nil
	}
	payload, err = json.Marshal(command)
	return payload, keep, err
}

// check refuses a set the device can't take: a capability it lacks, a property twice, a hue or a
// saturation alone, or a white with a colour.
func (p *paired) check(dev ident.ID, values []contract.SetValue) error {
	properties, parts := map[string]bool{}, map[string]bool{}
	for _, v := range values {
		b, ok := p.binding(v.Capability)
		if !ok {
			return fmt.Errorf("device %s has no capability %s", dev, v.Capability)
		}
		b = b.setter()
		// A light's hue and saturation are one property, its color.
		if b.color != "" {
			if parts[v.Capability] {
				return fmt.Errorf("device %s sets %s twice", dev, v.Capability)
			}
			parts[v.Capability] = true
			continue
		}
		if properties[b.property] {
			return fmt.Errorf("device %s sets %s twice", dev, b.property)
		}
		properties[b.property] = true
	}
	switch {
	case len(parts) == 0:
	case !parts[capability.Hue] || !parts[capability.Saturation]:
		return fmt.Errorf("can't set a hue or a saturation alone on device %s: a colour is both", dev)
	case slices.ContainsFunc(values, func(v contract.SetValue) bool { return v.Capability == capability.ColorTemperature }):
		return fmt.Errorf("can't set a white and a colour at once on device %s", dev)
	}
	return nil
}

// command is values as a /set sends them, by property: a light's hue and saturation as its one
// color. A nil, the white of a light kept in a colour, goes as nothing.
func (p *paired) command(values map[string]any) map[string]any {
	command := make(map[string]any, len(values))
	for c, v := range values {
		b, ok := p.binding(c)
		if !ok || v == nil {
			continue
		}
		b = b.setter()
		switch {
		case b.color == "":
			command[b.property] = b.encode(v)
		case c == capability.Hue:
			if s, ok := values[capability.Saturation]; ok {
				command[b.property] = b.encodeColor(capability.Float(v), capability.Float(s))
			}
		}
	}
	return command
}

// readBack is values as the light reports them once it has them, read from the /set that sends them,
// so that its report isn't a change: a brightness of 40 is 40.2, from the 102 it's sent.
func (p *paired) readBack(values map[string]any) map[string]any {
	back := maps.Clone(values)
	if p == nil {
		return back
	}
	payload, err := json.Marshal(p.command(values))
	var state map[string]any
	if err != nil || json.Unmarshal(payload, &state) != nil {
		return back
	}
	for c := range values {
		b, _ := p.binding(c)
		if raw, ok := state[b.setter().property]; ok {
			if v, err := b.decode(raw); err == nil {
				back[c] = v
			}
		}
	}
	return back
}

// replacedBy says whether a set replaces a value kept for c: it has c, or, for a part of a light's
// colour, any part, so that the light comes on in the last white or colour written.
func replacedBy(c string, values []contract.SetValue) bool {
	return slices.ContainsFunc(values, func(v contract.SetValue) bool {
		return v.Capability == c || capability.PartOf(c) != "" && capability.PartOf(v.Capability) == capability.PartOf(c)
	})
}

// sentLocked takes in a set that's been sent: what it kept, what it sent instead of a value kept,
// and an on. It returns the kept values that change the light's.
func (i *Instance) sentLocked(dev ident.ID, ieee string, values []contract.SetValue, keep map[string]any, now time.Time) []driver.Update {
	on := onIn(values)
	if on == true {
		delete(i.offSent, ieee)
	}
	for c, k := range i.kept[ieee] {
		switch {
		case replacedBy(c, values):
			delete(i.kept[ieee], c)
		case on == true && k.sent.IsZero():
			k.sent = now
			i.kept[ieee][c] = k
		}
	}
	var updates []driver.Update
	back := i.paired[ieee].readBack(keep)
	for _, c := range slices.Sorted(maps.Keys(keep)) {
		if i.kept == nil {
			i.kept = map[string]map[string]keptValue{}
		}
		if i.kept[ieee] == nil {
			i.kept[ieee] = map[string]keptValue{}
		}
		i.kept[ieee][c] = keptValue{value: keep[c], back: back[c]}
		if u, changed := i.storeLocked(dev, ieee, c, back[c], now); changed {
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

// unsentLocked is what's kept for a light and not yet sent, by capability.
func (i *Instance) unsentLocked(ieee string) map[string]any {
	var unsent map[string]any
	for c, k := range i.kept[ieee] {
		if k.sent.IsZero() {
			if unsent == nil {
				unsent = map[string]any{}
			}
			unsent[c] = k.value
		}
	}
	return unsent
}

// offPendingLocked says whether an off went to a device too recently for its report not to have come.
func (i *Instance) offPendingLocked(ieee string, now time.Time) bool {
	sent, ok := i.offSent[ieee]
	return ok && now.Sub(sent) < settle
}

// sendKept sends what Set kept for a light that's come on. If an off has gone to it that it hasn't
// reported, it tries again once the off has had time to be. It runs apart from the handler that saw
// the light come on, which a publish mustn't block.
func (i *Instance) sendKept(dev ident.ID) {
	i.sending.Lock()
	defer i.sending.Unlock()
	now := i.Now()
	i.mu.Lock()
	ctx, ieee := i.ctx, i.ieeeLocked(dev)
	p, unsent := i.paired[ieee], i.unsentLocked(ieee)
	if ctx == nil || p == nil || len(unsent) == 0 || i.values[ieee][capability.On] != true {
		i.mu.Unlock()
		return
	}
	if i.offPendingLocked(ieee, now) {
		wait := settle - now.Sub(i.offSent[ieee])
		i.mu.Unlock()
		after := i.afterFunc
		if after == nil {
			after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
		}
		after(wait, func() { i.sendKept(dev) })
		return
	}
	for c := range unsent {
		k := i.kept[ieee][c]
		k.sent = now
		i.kept[ieee][c] = k
	}
	i.mu.Unlock()
	command := p.command(unsent)
	if len(command) == 0 {
		return
	}
	payload, err := json.Marshal(command)
	if err == nil {
		err = i.Bus.Publish(ctx, i.BaseTopic+"/"+ieee+"/set", payload, false)
	}
	if err == nil || ctx.Err() != nil {
		return
	}
	// Unsent again, they go with the light's next report of on.
	i.Log.Warn("Could not send kept values to light", "device", dev, "err", err)
	i.mu.Lock()
	for c := range unsent {
		if k, ok := i.kept[ieee][c]; ok && k.sent.Equal(now) {
			k.sent = time.Time{}
			i.kept[ieee][c] = k
		}
	}
	i.mu.Unlock()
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
			if b.covers != nil {
				if p.info.Ranges == nil {
					p.info.Ranges = map[string]capability.Range{}
				}
				p.info.Ranges[b.capability] = *b.covers
			}
		}
		pairedByIEEE[d.IEEEAddress] = p
		byName[d.FriendlyName] = d.IEEEAddress
		app := driver.AppDevice{
			ID: d.IEEEAddress, Product: p.info.Product,
			Capabilities: slices.Clone(p.info.Capabilities), Ranges: maps.Clone(p.info.Ranges), DeviceType: p.info.DeviceType,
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
	prune(i.values, i.paired)
	prune(i.kept, i.paired)
	maps.DeleteFunc(i.offSent, func(ieee string, _ time.Time) bool { return i.paired[ieee] == nil })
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

// prune drops what's held for a device that's left, or for a capability it no longer has.
func prune[V any](m map[string]map[string]V, paired map[string]*paired) {
	maps.DeleteFunc(m, func(ieee string, values map[string]V) bool {
		p := paired[ieee]
		if p == nil {
			return true
		}
		maps.DeleteFunc(values, func(c string, _ V) bool {
			_, ok := p.binding(c)
			return !ok
		})
		return false
	})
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
		asked := map[string]bool{}
		for _, b := range i.paired[ieee].bindings {
			// A light's hue and saturation come in one reply.
			if property := b.setter().property; b.get && !asked[property] && !i.knownLocked(ieee, b.capability) {
				asked[property] = true
				requests = append(requests, request{ieee, property, b.capability})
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
	i.reporting.Lock()
	now := i.Now()
	dev, updates, comesOn, ok := i.takeState(name, payload, now)
	if ok {
		if len(updates) > 0 {
			i.Sink.Changed(updates...)
		}
		i.Sink.Seen(dev, now)
	}
	i.reporting.Unlock()
	if comesOn {
		go i.sendKept(dev)
	}
}

// takeState decodes a state payload for the device it names, keeps its values, and returns what
// changed, and whether it's a light that's on with kept values to send it. It says false for a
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
	p, kept := i.paired[ieee], i.kept[ieee]
	mode, hasMode := state["color_mode"].(string)
	_, colour := p.binding(capability.Hue)
	var on any
	for _, b := range p.bindings {
		var v any
		inMode := b.mode == "" || mode == b.mode
		switch {
		case !inMode && hasMode:
			// In another mode, the light hasn't the value now.
		case !inMode && colour:
			// With no mode, a colour light's color_temp may be one it isn't showing, so a white kept
			// for it is the light's only until it's sent.
			if k, ok := kept[b.capability]; ok && !k.sent.IsZero() {
				delete(kept, b.capability)
				if u, changed := i.storeLocked(dev, ieee, b.capability, nil, now); changed {
					updates = append(updates, u)
				}
			}
			continue
		default:
			raw, ok := state[b.property]
			if !ok {
				continue
			}
			d, err := b.decode(raw)
			if err != nil {
				i.Log.Debug("Ignored invalid value", "device", dev, "capability", b.capability, "err", err)
				continue
			}
			v = d
		}
		if b.capability == capability.On {
			on = v
		}
		// Until the light has taken a kept value, it reports the value from before.
		if k, ok := kept[b.capability]; ok {
			if k.sent.IsZero() || !sameValue(v, k.back) && now.Sub(k.sent) < settle {
				continue
			}
			delete(kept, b.capability)
		}
		if u, changed := i.storeLocked(dev, ieee, b.capability, v, now); changed {
			updates = append(updates, u)
		}
	}
	if len(kept) == 0 {
		delete(i.kept, ieee)
	}
	if on == false {
		delete(i.offSent, ieee)
	}
	return dev, updates, on == true && len(i.unsentLocked(ieee)) > 0, true
}

// storeLocked keeps a device's value, and returns the update if it's changed. A nil v is a value
// the device doesn't have now, which is kept too, so that it isn't asked for.
func (i *Instance) storeLocked(dev ident.ID, ieee, c string, v any, now time.Time) (driver.Update, bool) {
	if i.values == nil {
		i.values = map[string]map[string]any{}
	}
	if i.values[ieee] == nil {
		i.values[ieee] = map[string]any{}
	}
	prev, had := i.values[ieee][c]
	i.values[ieee][c] = v
	if had && prev == v || !had && v == nil {
		return driver.Update{}, false
	}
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
