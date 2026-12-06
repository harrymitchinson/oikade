package host

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"oikade.dev/internal/control"
	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/engine"
	"oikade.dev/internal/fault"
	"oikade.dev/internal/host/api"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/matter/attestation"
	"oikade.dev/internal/matter/clusters"
	"oikade.dev/internal/matter/node"
	"oikade.dev/internal/matter/setup"
	"oikade.dev/internal/matter/transport"
	"oikade.dev/internal/matterbridge"
	"oikade.dev/internal/store"
)

// DefaultMatterPort is Matter's own UDP port.
const DefaultMatterPort = transport.Port

const (
	// matterNamespace is where the store keeps the bridge's identity and fabrics.
	matterNamespace = "matter"
	identityKey     = "identity"
	fabricsKey      = "fabrics"
	// matterWriteTimeout bounds one write from a controller.
	matterWriteTimeout = 5 * time.Second
	// matterRetry is how soon a bridge that couldn't start, or take a device, tries again.
	matterRetry = time.Minute
	// matterOpenTimeout bounds oikade pair matter's wait for its window to be advertised.
	matterOpenTimeout = 10 * time.Second
)

// Matter configures the bridge a host serves.
type Matter struct {
	// Port is its UDP port. Zero is Matter's own, 5540.
	Port uint16
	// Interfaces are where it advertises over mDNS. Empty means every multicast interface.
	Interfaces []string
	// Version is the software version it reports.
	Version string
	// Retry is how soon it tries again after failing. Zero is a minute.
	Retry time.Duration
}

// identity is what makes the bridge the same bridge to a controller. Losing any of it means pairing
// again, so it's written once, before anything can be paired with it.
type identity struct {
	Passcode      uint32 `json:"passcode"`
	Discriminator uint16 `json:"discriminator"`
	UniqueID      string `json:"uniqueID"`
	// DAC and Key are its attestation certificate and private key, in PEM.
	DAC []byte `json:"dac"`
	Key []byte `json:"key"`
}

// loadIdentity reads the bridge's identity, or makes one if it never had one. An unreadable one is
// an error rather than a new one, which would quietly make every controller lose the bridge.
func loadIdentity(values *store.Namespace) (identity, error) {
	var id identity
	raw, ok, err := values.Get(identityKey)
	if err != nil {
		return id, fmt.Errorf("reading the Matter identity: %w", err)
	}
	if ok {
		if err := json.Unmarshal(raw, &id); err != nil {
			return id, fmt.Errorf("reading the Matter identity: %w", err)
		}
		return id, nil
	}
	id.Passcode, id.Discriminator = setup.Random()
	unique := make([]byte, 16)
	_, _ = rand.Read(unique)
	id.UniqueID = strings.ToUpper(hex.EncodeToString(unique))
	if id.DAC, id.Key, err = attestation.TestDACPEM(); err != nil {
		return id, err
	}
	if raw, err = json.Marshal(id); err != nil {
		return id, err
	}
	if err := values.Put(identityKey, raw); err != nil {
		return id, fmt.Errorf("saving the Matter identity: %w", err)
	}
	return id, nil
}

// fabricStore keeps the fabric table in the store. A Put is on disk when it returns, so a fabric is
// saved before commissioning is told it worked.
type fabricStore struct{ values *store.Namespace }

// Load implements fabric.Store.
func (f fabricStore) Load() ([]byte, error) {
	raw, _, err := f.values.Get(fabricsKey)
	return raw, err
}

// Save implements fabric.Store.
func (f fabricStore) Save(b []byte) error {
	if err := f.values.Put(fabricsKey, b); err != nil {
		return err
	}
	fault.Hit(fault.HostFabricsSaved)
	return nil
}

// matterBridge is the Matter bridge: it lives in the host so that nothing your code does reaches a
// controller. It's a driver.Sink, so it follows devices without your process.
type matterBridge struct {
	*matterbridge.Bridge
	log     *slog.Logger
	node    *node.Node
	port    uint16
	id      identity
	devices *hub.Store
	known   *inventory
	// options says which plugins' devices the home keeps off the bridge.
	options *homeOptions
	changes chan struct{}
	retry   time.Duration
	serving atomic.Bool
	// broken is why the bridge can never serve until someone mends its state. It's set before run,
	// and such a bridge has no node.
	broken error
	// down is why it isn't serving now, which trying again may mend.
	down atomic.Pointer[string]
	// metrics is what it exports, broken or not.
	metrics *matterMetrics
	// emit, once connected, puts the bridge's own events in the event log. paired are the fabrics
	// whose pairing is complete, by index, to tell which controller a change to the fabrics is.
	emit   atomic.Pointer[func(api.Event)]
	pairs  sync.Mutex
	paired map[uint8]bool
	// window is whether the log's last word on the commissioning window is that it opened.
	window atomic.Bool
}

// record puts one of the bridge's own events in the event log, once there's one to put it in.
func (m *matterBridge) record(message string, fabric any) {
	if emit := m.emit.Load(); emit != nil {
		(*emit)(api.Event{Time: time.Now(), Type: api.EventMatter, Message: message, Value: fabric})
	}
}

// windowChanged records the commissioning window opening or closing.
func (m *matterBridge) windowChanged(open bool) {
	m.window.Store(open)
	if open {
		m.record(api.MatterWindowOpened, nil)
		return
	}
	m.record(api.MatterWindowClosed, nil)
}

// stopped records that a window still open has closed, once the bridge has stopped for good:
// nothing can pair through it now, and the next host opens its own.
func (m *matterBridge) stopped() {
	if m.window.Load() {
		m.windowChanged(false)
	}
}

// pairedNow are the fabrics whose pairing is complete: not one a controller is still commissioning,
// which the fail-safe may yet roll back.
func (m *matterBridge) pairedNow() map[uint8]bool {
	table := m.node.Fabrics()
	pending, added, _ := table.Pending()
	now := map[uint8]bool{}
	for _, f := range table.Fabrics() {
		if !added || f.Index != pending {
			now[f.Index] = true
		}
	}
	return now
}

// fabricsChanged records each controller that has paired or left since it last looked.
func (m *matterBridge) fabricsChanged() {
	m.pairs.Lock()
	defer m.pairs.Unlock()
	was, now := m.paired, m.pairedNow()
	m.paired = now
	for _, index := range slices.Sorted(maps.Keys(now)) {
		if !was[index] {
			m.record(api.MatterControllerPaired, index)
		}
	}
	for _, index := range slices.Sorted(maps.Keys(was)) {
		if !now[index] {
			m.record(api.MatterControllerLeft, index)
		}
	}
}

// openMatter makes the bridge, serving nothing until run, with name, which the home gives, as its
// NodeLabel. State it can't read leaves it broken rather than making new state, which would quietly
// lose every controller: that's the home's Matter gone, and not worth its automations too.
func (h *Host) openMatter(data *store.Store, name string, exported *metrics.Set) *matterBridge {
	if h.Matter == nil {
		return nil
	}
	m := &matterBridge{log: h.Log.With("logger", "matter"), port: h.Matter.Port, retry: h.Matter.Retry, changes: make(chan struct{}, 1)}
	m.metrics = newMatterMetrics(exported, m)
	if m.port == 0 {
		m.port = DefaultMatterPort
	}
	if m.retry == 0 {
		m.retry = matterRetry
	}
	if err := m.open(h.Matter, name, data.Namespace(matterNamespace), data.Namespace(matterSubscriptionsNamespace)); err != nil {
		m.broken, m.node = err, nil
		m.log.Error("Matter bridge stopped", "err", err)
	}
	return m
}

// open loads the bridge's identity and fabrics.
func (m *matterBridge) open(c *Matter, name string, values, subscriptions *store.Namespace) error {
	var err error
	if m.id, err = loadIdentity(values); err != nil {
		return err
	}
	creds, err := attestation.WithDAC(m.id.DAC, m.id.Key)
	if err != nil {
		return fmt.Errorf("reading the Matter attestation: %w", err)
	}
	cfg := node.Config{
		Fabrics: fabricStore{values}, Setup: node.Setup{Passcode: m.id.Passcode, Discriminator: m.id.Discriminator},
		Attestation: creds, Port: m.port, DeviceName: name, Interfaces: c.Interfaces, Observer: m.metrics, Log: m.log,
		Subscriptions: subscriptionStore{subscriptions},
		WindowChanged: m.windowChanged, FabricsChanged: m.fabricsChanged,
		Listening: func() {
			m.serving.Store(true)
			m.down.Store(nil)
			m.log.Info("Started Matter bridge", "port", m.port, "fabrics", m.node.Fabrics().Count())
		},
	}
	cfg.Info.UniqueID = m.id.UniqueID
	cfg.Info.VendorName, cfg.Info.ProductName, cfg.Info.NodeLabel = "Oikade", "Oikade bridge", name
	cfg.Info.SoftwareVersion, cfg.Info.SoftwareVersionString = 1, c.Version
	if m.node, err = node.New(cfg); err != nil {
		return fmt.Errorf("opening the Matter bridge: %w", err)
	}
	m.Bridge = &matterbridge.Bridge{Matter: m.node.Bridge()}
	m.paired = m.pairedNow()
	return nil
}

// rename renames the bridge in place, as the home now names it. A controller reads its new name
// from Basic Information, and a new commissioning window advertises it.
func (m *matterBridge) rename(name string) {
	if m.working() && m.node.Rename(name) {
		m.log.Info("Renamed Matter bridge", "name", name)
	}
}

// working is whether the bridge has a node to serve, so that there's anything to connect or run.
func (m *matterBridge) working() bool { return m != nil && m.broken == nil }

// connect gives the bridge what it needs of the host, which needs the bridge to exist first.
func (m *matterBridge) connect(devices *hub.Store, known *inventory, options *homeOptions, eng *engine.Engine,
	setter driver.Setter, emit func(api.Event),
) {
	m.devices, m.known, m.options, m.Store = devices, known, options, devices
	m.emit.Store(&emit)
	known.changed = append(known.changed, m.changed)
	options.rehidden = m.changed
	m.Writes = &matterbridge.Coalescer{
		Setter: &matterWrites{
			engine: eng, devices: devices, setter: setter, restore: m.Restore, took: m.metrics.writes, emit: emit,
		},
		Current: func(dev ident.ID, name string) (any, bool) {
			snap, ok := devices.Get(dev)
			if !ok {
				return nil, false
			}
			return snap.Value(name)
		},
		Timeout: matterWriteTimeout,
	}
}

// sendGathering sends every controller's write still gathering, as the host stops.
func (m *matterBridge) sendGathering() {
	if m.working() && m.Writes != nil {
		m.Writes.SendAll()
	}
}

// gathering says whether a controller's write has yet to reach its device.
func (m *matterBridge) gathering() bool { return m.working() && m.Writes != nil && m.Writes.Busy() }

// changed asks run to look at the devices again. It doesn't block.
func (m *matterBridge) changed() {
	select {
	case m.changes <- struct{}{}:
	default:
	}
}

// Discovered implements driver.Sink: a device's first report makes it reachable.
func (m *matterBridge) Discovered(ident.ID, driver.Info) { m.changed() }

// Reassigned implements hub.Reassigner: a device's state changed with no driver event.
func (m *matterBridge) Reassigned(ident.ID) { m.changed() }

// want is what should be on the bridge. A device on record stays there while its driver is away, so
// controllers don't see it vanish, and only removed ones, and those the home hides from Matter, are
// left out. A hidden one keeps its endpoint on record, so it comes back as the same
// device if it's shown again.
func (m *matterBridge) want() map[uint16]matterbridge.Device {
	out := map[uint16]matterbridge.Device{}
	hidden := m.options.hiddenFromMatter()
	for _, d := range m.known.registry.List().Devices {
		if !api.Bridgeable(d) || api.HiddenFromMatter(hidden, d) {
			continue
		}
		dev := devKey(d)
		snap, live := m.devices.Get(dev)
		out[d.Endpoint] = matterbridge.Device{
			Key: dev, Endpoint: d.Endpoint, Name: cmp.Or(d.AppName, d.ID), Label: d.Label, Capabilities: d.Capabilities,
			Type: devicetype.OnOffOf(d.DeviceType, d.DriverDeviceType, d.Capabilities),
			// An endpoint stays with its hardware, so a controller keeps its device through a rename.
			Unique:  matterbridge.UniqueID(m.id.UniqueID + "/" + strconv.Itoa(int(d.Endpoint))),
			Absent:  !live || !snap.Discovered,
			Product: d.Product,
			Ranges:  d.Ranges,
			Gamut:   d.Gamut,
		}
	}
	return out
}

// apply brings the bridge up to date, and says when to try again if it couldn't.
func (m *matterBridge) apply() <-chan time.Time {
	if err := m.Apply(m.log, m.want()); err != nil {
		m.log.Error("Failed to update the Matter bridge", "err", err)
		return time.After(matterRetry)
	}
	return nil
}

func (m *matterBridge) run(ctx context.Context) {
	m.Writes.Start(logging.NewContext(ctx, m.log))
	retry := m.apply()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.serve(ctx)
	}()
	for {
		select {
		case <-done:
			return
		case <-m.changes:
			retry = m.apply()
		case <-retry:
			retry = m.apply()
		}
	}
}

// serve runs the node, and starts it again whenever it stops. A port that's taken, or an interface
// that isn't up yet, is worth saying loudly and not worth stopping a home for: automations don't
// need the bridge.
func (m *matterBridge) serve(ctx context.Context) {
	for {
		err := m.node.Run(ctx)
		m.serving.Store(false)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the node stopped")
		}
		why := err.Error()
		m.down.Store(&why)
		m.log.Error("Matter bridge stopped", "err", err, "retry", m.retry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.retry):
		}
	}
}

// matterWrites is how a controller's write reaches a device: through arbitration. The write doesn't
// wait for your process, and a Safety claim refuses it, because a valve shouldn't open for the
// moment it takes to write it back.
type matterWrites struct {
	engine  *engine.Engine
	devices *hub.Store
	setter  driver.Setter
	// restore takes the clusters back after a write that didn't happen.
	restore func(dev ident.ID, name string, otherwise any)
	// took, if set, hears how long each write that reached its driver took.
	took *metrics.PrometheusHistogram
	// emit, if set, puts a refused write in the event log.
	emit func(api.Event)
}

// Set implements driver.Setter. A write a Safety claim refuses is left out, and the rest go as one
// set, with a light's colour as its parts. It returns a Refused for each one left out, joined with
// the set's error.
func (w *matterWrites) Set(ctx context.Context, dev ident.ID, writes ...driver.Write) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start := time.Now()
	var refusals []error
	set := make([]driver.Write, 0, len(writes))
	for _, wr := range writes {
		holder, wants := heldAtSafety(w.engine, w.devices, dev, wr.Capability, wr.Value)
		if holder == "" {
			set = append(set, driver.Write{Capability: wr.Capability, Value: wr.Value, By: control.SourceMatter})
			continue
		}
		w.restore(dev, wr.Capability, wants)
		refused := &driver.Refused{Capability: wr.Capability, Holder: control.SourceRef(holder).String(), Level: control.NameSafety}
		if w.emit != nil {
			w.emit(api.Event{
				Time: time.Now(), Type: api.EventRefused, Device: dev.Name, Capability: wr.Capability, Value: wr.Value,
				Message: refused.Error(),
			})
		}
		refusals = append(refusals, refused)
	}
	if len(set) == 0 {
		return errors.Join(refusals...)
	}
	snap, ok := w.devices.Get(dev)
	if ok && (snap.Online == nil || *snap.Online) {
		for _, wr := range set {
			w.engine.MatterWrote(dev, wr.Capability, wr.Value)
		}
	}
	parts, err := engine.Expand(dev, snap.Info.Capabilities, set)
	if err == nil {
		err = w.setter.Set(ctx, dev, parts...)
	}
	if err != nil {
		for _, wr := range set {
			w.engine.ForgetMatterWrite(dev, wr.Capability)
			w.restore(dev, wr.Capability, nil)
		}
		return errors.Join(append(refusals, err)...)
	}
	// Only writes that worked: one refused at Safety takes no time, and one that timed out says how
	// long the timeout is.
	if w.took != nil {
		w.took.UpdateDuration(start)
	}
	return errors.Join(refusals...)
}

// matter answers oikade status matter.
func (s *apiServer) matter() api.Response {
	m := s.bridge
	if m == nil {
		return api.Response{Error: "this host has Matter turned off"}
	}
	out := &api.Matter{Port: m.port, Fabrics: []api.Fabric{}}
	if !m.working() {
		out.Problem = m.broken.Error()
		return api.Response{Matter: out}
	}
	if why := m.down.Load(); why != nil {
		out.Problem = *why
	}
	payload := m.node.Payload()
	var err error
	if out.ManualCode, err = payload.ManualCode(); err != nil {
		return api.Response{Error: err.Error()}
	}
	if out.QRCode, err = payload.QRCode(); err != nil {
		return api.Response{Error: err.Error()}
	}
	out.Serving, out.Passcode, out.Window = m.serving.Load(), m.id.Passcode, m.node.WindowOpen()
	for _, f := range m.node.Fabrics().Fabrics() {
		out.Fabrics = append(out.Fabrics, api.Fabric{Index: f.Index, VendorID: f.VendorID, Label: f.Label})
	}
	return api.Response{Matter: out}
}

// matterOpen answers oikade pair matter: it opens the bridge's commissioning window, with its own
// code while nothing is paired, and a code made for the window once something is.
func (s *apiServer) matterOpen(req api.Request) api.Response {
	m := s.bridge
	switch {
	case m == nil:
		return api.Response{Error: "this host has Matter turned off"}
	case !m.working():
		return api.Response{Error: "the Matter bridge is down: " + m.broken.Error()}
	case !m.serving.Load():
		return api.Response{Error: "the Matter bridge is down, so it can't pair: oikade status matter says why"}
	}
	timeout := node.DefaultWindowTimeout
	if req.WindowSeconds != 0 {
		timeout = time.Duration(req.WindowSeconds) * time.Second
	}
	// Advertising takes about a second, unless a hook ahead of it is stuck.
	ctx, cancel := context.WithTimeout(s.ctx, matterOpenTimeout)
	defer cancel()
	w, err := m.node.OpenWindow(ctx, timeout)
	if errors.Is(err, clusters.ErrWindowBusy) {
		return api.Response{Error: "a controller is pairing with the bridge, or sharing it, now: try again once it's done"}
	}
	if err != nil {
		return api.Response{Error: err.Error()}
	}
	out := &api.MatterWindow{Passcode: w.Payload.Passcode, Fresh: w.Fresh, Expires: w.Closes}
	if out.ManualCode, err = w.Payload.ManualCode(); err != nil {
		return api.Response{Error: err.Error()}
	}
	if out.QRCode, err = w.Payload.QRCode(); err != nil {
		return api.Response{Error: err.Error()}
	}
	return api.Response{MatterWindow: out}
}
