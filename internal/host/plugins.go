package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	pluginDriver "oikade.dev/internal/driver/plugin"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
	"oikade.dev/internal/registry"
)

// DefaultPluginSetTimeout is how long a plugin's Set may run before the plugin counts as hung.
const DefaultPluginSetTimeout = 30 * time.Second

// outsideRetry is how soon the host tries a broker again after failing to connect.
const outsideRetry = time.Minute

// sessionEndWait is how long a plugin's session gets to end by itself once its process has gone.
const sessionEndWait = time.Second

// pluginBacklog is how many messages from a plugin can wait to be taken in.
const pluginBacklog = 1024

// errPluginDown is a write to a plugin with no process to take it.
var errPluginDown = errors.New("its plugin isn't running")

// plugins runs your binary's plugins, one process each, and follows them and any outside ones. A
// plugin's messages are the oikade/v1 contract's on either path, so one decoder checks them all.
type plugins struct {
	host    *Host
	log     *slog.Logger
	socket  string
	devices *hub.Store
	known   *inventory
	// wanted is the binary to run them from and the values to run them with, latest first.
	wanted chan generation
	// refresh asks that the plugins hear of a change to the registry.
	refresh chan struct{}
	// returned says a plugin has a new process.
	returned func(driver.InstanceKey)
	// emit, if set, puts a plugin's problem in the event log.
	emit func(api.Event)

	mu      sync.Mutex
	running map[string]*hosted
	// imported are the plugins the binary in use imports, once its check has said: importsKnown.
	imported     []string
	importsKnown bool
}

// hosted is a plugin: what the host knows of it, which outlives its processes.
type hosted struct {
	name   string
	key    driver.InstanceKey
	root   contract.Root
	driver *pluginDriver.Instance
	// socket is nil for an outside plugin.
	socket *socketBus
	// listed is what it last reported, so that only a device that left and came back undoes a
	// removal. Decoding is one message at a time, so it needs no lock.
	listed map[string]bool
}

func newPlugins(h *Host, socket string, devices *hub.Store, known *inventory) *plugins {
	p := &plugins{
		host: h, log: h.Log.With("logger", "plugins"), socket: socket, devices: devices, known: known,
		wanted: make(chan generation, 1), refresh: make(chan struct{}, 1), running: map[string]*hosted{},
	}
	known.changed = append(known.changed, func() {
		select {
		case p.refresh <- struct{}{}:
		default:
		}
	})
	return p
}

func pluginKey(name string) driver.InstanceKey {
	return driver.InstanceKey{Driver: driver.Plugin, ID: key(name)}
}

// attachRecorded brings in the plugins on record, so that their devices are known, and their claims
// enforced, before any process has connected.
func (p *plugins) attachRecorded() {
	for _, d := range p.known.registry.List().Devices {
		name, ok := api.PluginOf(d)
		if ok && !d.Removed && !slices.Contains(p.host.Outside, name) {
			p.get(name)
		}
	}
}

// get returns a plugin, adding it if it's new.
func (p *plugins) get(name string) *hosted {
	p.mu.Lock()
	h, ok := p.running[name]
	p.mu.Unlock()
	if ok {
		return h
	}
	h = &hosted{
		name: name, key: pluginKey(name), root: contract.NewRoot(name),
		socket: &socketBus{log: p.log.With("plugin", name)},
	}
	p.follow(context.Background(), h, h.socket)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running[name] = h
	return h
}

// follow starts decoding a plugin from bus.
func (p *plugins) follow(ctx context.Context, h *hosted, bus mqtt.Bus) {
	h.driver = &pluginDriver.Instance{
		Key: h.key.ID, Root: h.root, Bus: pairingBus{Bus: bus, devices: h.root.Devices(), pair: func() { p.pair(h) }},
		Sink: p.devices, Now: time.Now, Log: p.log,
		OnProblem: func(problem string) {
			if p.emit != nil {
				p.emit(api.Event{
					Time: time.Now(), Type: api.EventPlugin, Ref: ident.NewRef(ident.Plugin, h.name).String(), Message: problem,
				})
			}
		},
	}
	p.known.attach(h.key)
	h.driver.SetDevices(p.onRecord(h))
	h.listed = p.removed(h)
	if err := h.driver.Start(ctx); err != nil {
		p.log.Error("Failed to follow plugin", "err", err, "plugin", h.name)
	}
}

// pairingBus tells the host of a plugin's devices report once the decoder has taken it in. Its
// Sink can't, because the decoder holds its locks through that.
type pairingBus struct {
	mqtt.Bus
	devices string
	pair    func()
}

func (b pairingBus) Subscribe(ctx context.Context, filter string, h mqtt.Handler) (func(), error) {
	return b.Bus.Subscribe(ctx, filter, func(m mqtt.Message) {
		h(m)
		if m.Topic == b.devices {
			b.pair()
		}
	})
}

// onRecord maps a plugin's device IDs to the devices they are, and finds those you removed, from
// one read of the registry so that no ID is in neither.
func (p *plugins) onRecord(h *hosted) (map[string]ident.ID, map[string]bool) {
	devices, removed := map[string]ident.ID{}, map[string]bool{}
	driverName := instanceName(h.key)
	for _, d := range p.known.registry.List().Devices {
		switch {
		case d.Driver != driverName || d.ID == "":
		case d.Removed:
			removed[d.ID] = true
		default:
			devices[d.ID] = devKey(d)
		}
	}
	return devices, removed
}

func (p *plugins) removed(h *hosted) map[string]bool {
	_, removed := p.onRecord(h)
	return removed
}

// pair records everything a plugin reports, so a paired device is usable at once. A plugin that
// still lists a device you removed doesn't bring it back: one that left the list and returned, as a
// re-paired device does, is new.
func (p *plugins) pair(h *hosted) {
	apps := map[string]driver.AppDevice{}
	for id, info := range h.driver.Announced() {
		if info.Found {
			apps[id] = driver.AppDevice{
				ID: id, Name: id, Product: info.Product, Capabilities: info.Capabilities, Ranges: info.Ranges,
				Gamut: info.Gamut, DeviceType: info.DeviceType,
			}
		}
	}
	listed, _ := h.driver.Discovered()
	for _, d := range listed {
		app := driver.AppDevice{
			ID: d.ID, Name: d.Name, Room: d.Room, Product: pluginDriver.DiscoveredProduct(d), Capabilities: d.Capabilities,
			Ranges: pluginDriver.Ranges(d.Ranges), Gamut: capability.GamutOf(d.Gamut), DeviceType: devicetype.Type(d.DeviceType),
		}
		// What the plugin reports for a device it serves wins over its discovered list.
		if known, ok := apps[d.ID]; ok {
			app.Capabilities, app.Ranges, app.Gamut, app.DeviceType = known.Capabilities, known.Ranges, known.Gamut, known.DeviceType
			app.Product = known.Or(app.Product)
		}
		apps[d.ID] = app
	}
	removed := p.removed(h)
	seen := make(map[string]bool, len(apps))
	for _, id := range slices.Sorted(maps.Keys(apps)) {
		seen[id] = true
		if removed[id] && h.listed[id] {
			continue
		}
		if _, err := p.known.paired(h.key, apps[id], nil); err != nil {
			p.log.Error("Failed to record device", "err", err, "plugin", h.name, "id", id)
		}
	}
	h.listed = seen
	h.driver.SetDevices(p.onRecord(h))
}

// generation is a binary the plugins run from, and the values they run with, by their digest.
type generation struct {
	path, vars string
}

// use asks that the plugins run from this binary, with your values as they are now. It doesn't wait,
// so the plugins can't hold up your automations. The binary or the values changing is the one thing
// that restarts a plugin that's working.
func (p *plugins) use(path string) {
	next := generation{path: path}
	if p.host.vars != nil {
		next.vars = p.host.vars.set().digest
	}
	select {
	case <-p.wanted:
	default:
	}
	p.wanted <- next
}

// run starts the outside plugins, then keeps the imported ones running until ctx ends. A binary
// whose plugins can't be found is tried again, since nothing else would bring them back.
func (p *plugins) run(ctx context.Context) {
	go p.startOutside(ctx)
	go p.refreshing(ctx)
	var (
		current generation
		retry   <-chan time.Time
		backoff = firstBackoff
		stop    = func() {}
	)
	defer func() { stop() }()
	start := func(g generation) {
		retry = nil
		var err error
		if stop, err = p.start(ctx, g.path); err != nil {
			p.log.Error("Failed to find this binary's plugins", "err", err, "backoff", backoff.String())
			retry = time.After(backoff)
			backoff = min(backoff*2, maxBackoff)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry:
			start(current)
		case next := <-p.wanted:
			if next == current {
				continue
			}
			stop()
			stop, current, retry, backoff = func() {}, next, nil, firstBackoff
			// Unknown until its check says. With no binary there's no home yet, rather than one that
			// dropped its plugins.
			p.setImports(nil, false)
			if next.path != "" {
				start(next)
			}
		}
	}
}

// refreshing tells the decoders of changes to the registry. It's apart from run, which is busy for
// as long as a deploy stops and checks a binary.
func (p *plugins) refreshing(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.refresh:
			p.mu.Lock()
			all := slices.Collect(maps.Values(p.running))
			p.mu.Unlock()
			for _, h := range all {
				h.driver.SetDevices(p.onRecord(h))
			}
		}
	}
}

// start runs a binary's plugins, and returns how to stop them.
func (p *plugins) start(ctx context.Context, path string) (func(), error) {
	manifest, err := runCheck(ctx, path, p.host.vars, p.host.vars.current())
	if err != nil {
		return func() {}, err
	}
	p.setImports(manifest.Plugins, true)
	generation, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, name := range manifest.Plugins {
		if slices.Contains(p.host.Outside, name) {
			p.log.Info("Ignored imported plugin; an outside plugin has its name", "plugin", name)
			continue
		}
		h := p.get(name)
		running.Go(func() { p.supervise(generation, h, path) })
	}
	return func() {
		cancel()
		running.Wait()
	}, nil
}

func (p *plugins) setImports(imported []string, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.imported, p.importsKnown = imported, known
}

// imports is what the binary in use imports, and whether that's known yet.
func (p *plugins) imports() ([]string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.imported), p.importsKnown
}

// unimportedNow lists the devices of plugins the binary in use doesn't import, or nothing if that
// isn't known yet. Without safety, it doesn't look up their claims.
func (p *plugins) unimportedNow(safety bool) []api.Unimported {
	p.mu.Lock()
	imported, known := p.imported, p.importsKnown
	p.mu.Unlock()
	if !known {
		return nil
	}
	if !safety {
		return api.UnimportedOf(p.known.registry.List(), imported, p.host.Outside, nil)
	}
	return p.unimported(imported)
}

// listing is the plugins the binary in use imports and those running, each with what it says is
// wrong with it and whether it needs its setup, by name. Their devices are the caller's to add.
func (p *plugins) listing() map[string]*api.Plugin {
	p.mu.Lock()
	running := slices.Collect(maps.Values(p.running))
	var imported []string
	if p.importsKnown {
		imported = slices.Clone(p.imported)
	}
	p.mu.Unlock()
	out := map[string]*api.Plugin{}
	for _, name := range imported {
		out[name] = &api.Plugin{Name: name}
	}
	for _, h := range running {
		pl := &api.Plugin{Name: h.name, Problem: h.driver.Problem()}
		_, pl.NeedsSetup = h.driver.Setup()
		out[h.name] = pl
	}
	return out
}

// PluginStats is the health of each plugin the host means to run, as its decoder sees it, for the
// host's metrics. One only on record, which the binary in use doesn't import, isn't down.
func (p *plugins) PluginStats() map[ident.ID]pluginDriver.Stats {
	p.mu.Lock()
	running := slices.Collect(maps.Values(p.running))
	imported, known := slices.Clone(p.imported), p.importsKnown
	p.mu.Unlock()
	out := make(map[ident.ID]pluginDriver.Stats, len(running))
	for _, h := range running {
		if known && !slices.Contains(imported, h.name) && !slices.Contains(p.host.Outside, h.name) {
			continue
		}
		out[h.key.ID] = h.driver.Stats()
	}
	return out
}

// unimported lists the devices on record of plugins a version importing these wouldn't run.
func (p *plugins) unimported(imported []string) []api.Unimported {
	return api.UnimportedOf(p.known.registry.List(), imported, p.host.Outside, p.held)
}

// held says a Safety claim holds the device whose key that is.
func (p *plugins) held(device string) bool {
	_, safety := p.known.claimed(ident.ID{Name: device})
	return safety
}

func (p *plugins) heldKey(dev ident.ID) bool {
	_, safety := p.known.claimed(dev)
	return safety
}

// safetyHeld names the plugins' devices on record that a Safety claim holds, so that oikade check can
// say which devices a version that drops their plugin leaves behind under one.
func (p *plugins) safetyHeld(list registry.Snapshot) []string {
	var out []string
	for _, d := range list.Devices {
		if _, ok := api.PluginOf(d); ok && !d.Removed && p.heldKey(devKey(d)) {
			out = append(out, d.Key())
		}
	}
	return out
}

// startOutside follows the plugins that run as processes of their own.
func (p *plugins) startOutside(ctx context.Context) {
	if len(p.host.Outside) == 0 {
		return
	}
	var bus *mqtt.Client
	for {
		var err error
		if bus, err = mqtt.Connect(ctx, p.host.Broker, "oikade-host"); err == nil {
			break
		}
		p.log.Error("Failed to connect to the broker", "err", err, "broker", redacted(p.host.Broker), "retry", outsideRetry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(outsideRetry):
		}
	}
	for _, name := range p.host.Outside {
		h := &hosted{name: name, key: pluginKey(name), root: contract.NewRoot(name)}
		p.follow(ctx, h, bus)
		p.mu.Lock()
		p.running[name] = h
		p.mu.Unlock()
	}
}

// supervise keeps a plugin's process running until ctx ends. A plugin's failures are its own.
func (p *plugins) supervise(ctx context.Context, h *hosted, path string) {
	log := p.log.With("plugin", h.name)
	backoff := firstBackoff
	for ctx.Err() == nil {
		began := time.Now()
		err := p.runProcess(logging.NewContext(ctx, log), h, path)
		h.socket.end()
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) >= stableAfter {
			backoff = firstBackoff
		}
		log.Info("Restarting plugin process", "reason", reason(err), "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (p *plugins) runProcess(ctx context.Context, h *hosted, path string) error {
	log := logging.FromContext(ctx)
	cmd := exec.Command(path, wire.RolePlugin, h.name)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	env, err := p.host.processEnv(p.socket)
	if err != nil {
		return err
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return err
	}
	log.Info("Started plugin process", "pid", cmd.Process.Pid)
	_, err = p.host.watch(ctx, cmd, "plugin", h.socket.ping, nil)
	return err
}

// serve is a plugin's session, from its hello until it goes.
func (p *plugins) serve(conn *wire.Conn, hello wire.Message) {
	p.mu.Lock()
	h, ok := p.running[hello.Plugin]
	p.mu.Unlock()
	if !ok || h.socket == nil {
		p.log.Info("Refused plugin", "plugin", hello.Plugin)
		_ = conn.Write(wire.Message{Type: wire.TypeRejected, Error: fmt.Sprintf("no plugin %q here", hello.Plugin)})
		return
	}
	sess := &pluginSession{conn: conn, pong: time.Now(), finished: make(chan struct{})}
	defer close(sess.finished)
	if !h.socket.attach(sess) {
		p.log.Info("Refused plugin; one is already connected", "plugin", hello.Plugin)
		_ = conn.Write(wire.Message{Type: wire.TypeRejected, Error: "this plugin is already connected"})
		return
	}
	defer func() {
		h.socket.detach(h.root)
		h.driver.Forget()
		p.devices.Unfound(h.key)
	}()
	p.returned(h.key)
	err := conn.Write(wire.Message{
		Type: wire.TypeWelcome, Version: wire.Version, Topic: string(h.root), Declared: p.declared(h),
		SetTimeout: p.host.PluginSetTimeout,
	})
	if err != nil {
		return
	}
	p.log.Info("Connected plugin", "plugin", h.name)
	// Taking a report in waits for the disk, which pongs mustn't, so it runs apart, in order.
	work := make(chan wire.Message, pluginBacklog)
	var working sync.WaitGroup
	working.Go(func() {
		for m := range work {
			if strings.HasPrefix(m.Topic, string(h.root)+"/") {
				h.socket.deliver(mqtt.Message{Topic: m.Topic, Payload: m.Data, Retained: m.Retain})
			}
		}
	})
	for {
		m, err := conn.Read()
		if err != nil {
			// What it said before it went comes first, its going offline included.
			close(work)
			working.Wait()
			p.log.Info("Disconnected plugin", "plugin", h.name, "reason", err.Error())
			return
		}
		switch m.Type {
		case wire.TypePong:
			h.socket.pong(sess)
		case wire.TypePublish:
			work <- m
		}
	}
}

// declared is what a plugin's Factory gets.
func (p *plugins) declared(h *hosted) []contract.DeclaredDevice {
	driverName := instanceName(h.key)
	var out []contract.DeclaredDevice
	for _, d := range p.known.registry.List().Devices {
		if d.Driver == driverName && !d.Removed && d.ID != "" {
			name := cmp.Or(ident.Slug(ident.Device, d.AppName), ident.Slug(ident.Device, d.ID), string(ident.Device))
			out = append(out, contract.DeclaredDevice{ID: d.ID, Name: name, DisplayName: cmp.Or(d.Label, d.AppName, name),
				Room: d.Room})
		}
	}
	return out
}

func (p *plugins) Set(ctx context.Context, instance driver.InstanceKey, dev ident.ID, writes []driver.Write) error {
	p.mu.Lock()
	h := p.running[instance.Name]
	p.mu.Unlock()
	if h == nil || h.driver == nil {
		return fmt.Errorf("device %s: %w", dev.Name, errPluginDown)
	}
	return h.driver.Set(ctx, dev, driver.Values(writes))
}

// pluginSession is a connected plugin process.
type pluginSession struct {
	conn     *wire.Conn
	pong     time.Time
	finished chan struct{}
}

// socketBus is a plugin's messages on the host's socket, as a Bus for the decoder. There's nothing
// to retain: a process announces everything when it connects, and the decoder keeps what it heard.
type socketBus struct {
	log *slog.Logger

	mu      sync.Mutex
	handler mqtt.Handler
	session *pluginSession
}

// Publish implements mqtt.Bus. With no process there's nobody to take a command, which is an error
// the writer sees, not a message lost.
func (b *socketBus) Publish(_ context.Context, topic string, payload []byte, retain bool) error {
	b.mu.Lock()
	sess := b.session
	b.mu.Unlock()
	if sess == nil {
		return errPluginDown
	}
	return sess.conn.Write(wire.Message{Type: wire.TypePublish, Topic: topic, Data: payload, Retain: retain})
}

// Subscribe implements mqtt.Bus. The decoder is its one subscriber, to everything.
func (b *socketBus) Subscribe(_ context.Context, _ string, h mqtt.Handler) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handler = h
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.handler = nil
	}, nil
}

func (b *socketBus) deliver(m mqtt.Message) {
	b.mu.Lock()
	h := b.handler
	b.mu.Unlock()
	if h != nil {
		h(m)
	}
}

func (b *socketBus) attach(sess *pluginSession) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != nil {
		return false
	}
	b.session = sess
	return true
}

// detach ends a session. Its process can't say so itself after a crash, so this does what a Last
// Will does.
func (b *socketBus) detach(root contract.Root) {
	b.mu.Lock()
	b.session = nil
	b.mu.Unlock()
	offline, _ := json.Marshal(contract.Status{State: contract.Offline, Contract: contract.Contract})
	b.deliver(mqtt.Message{Topic: root.Status(), Payload: offline, Retained: true})
}

// end returns once the session, if there is one, has gone, so the next process starts after the last
// one's offline. The process has already gone, so the session reads what it said and then the end of
// the socket. Closing it first would lose the end of that, and is only for a socket something else
// has kept open.
func (b *socketBus) end() {
	b.mu.Lock()
	sess := b.session
	b.mu.Unlock()
	if sess == nil {
		return
	}
	select {
	case <-sess.finished:
	case <-time.After(sessionEndWait):
		_ = sess.conn.Close()
		<-sess.finished
	}
}

func (b *socketBus) ping(id uint64) (time.Time, bool) {
	b.mu.Lock()
	sess := b.session
	var last time.Time
	if sess != nil {
		last = sess.pong
	}
	b.mu.Unlock()
	if sess == nil {
		return time.Time{}, false
	}
	if err := sess.conn.Write(wire.Message{Type: wire.TypePing, ID: id}); err != nil {
		b.log.Debug("Failed to ping plugin", "err", err)
	}
	return last, true
}

func (b *socketBus) pong(sess *pluginSession) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sess.pong = time.Now()
}

// routedSetter sends a write to the driver its device belongs to.
type routedSetter struct {
	devices   *hub.Store
	simulated driver.Setter
	plugins   *plugins
	// writing counts the writes under way, which the host lets finish when it stops.
	writing *atomic.Int64
}

// Set implements driver.Setter.
func (r routedSetter) Set(ctx context.Context, dev ident.ID, writes ...driver.Write) error {
	r.writing.Add(1)
	defer r.writing.Add(-1)
	if snap, ok := r.devices.Get(dev); ok && snap.Instance.Driver == driver.Plugin {
		return r.plugins.Set(ctx, snap.Instance, dev, writes)
	}
	return r.simulated.Set(ctx, dev, writes...)
}
