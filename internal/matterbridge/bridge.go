package matterbridge

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/clock"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/matter/clusters"
)

// endpoint is a Device on the bridge.
type endpoint struct {
	// key is where its writes go. It's read under the node's lock, where b.mu can't be taken.
	key       atomic.Pointer[ident.ID]
	signature string
	label     string
	absent    bool
	// product is what it's said to be, which refresh serves.
	product clusters.Product
	mapped  *Mapped
	info    *clusters.BridgedInfo
}

func (e *endpoint) device() ident.ID { return *e.key.Load() }

// Bridge keeps a Matter bridge's clusters in step with its devices. It's a driver.Sink for the
// hub's Store, and Apply sets which devices it has.
type Bridge struct {
	hub.NopSink
	// Matter is the node's bridge, to add and remove endpoints on.
	Matter *clusters.Bridge
	Store  *hub.Store
	// Writes takes writes from controllers.
	Writes *Coalescer
	// Clock times how long a move takes to settle; nil is the real clock.
	Clock clock.Clock

	mu        sync.Mutex
	endpoints map[uint16]*endpoint
	byDevice  map[ident.ID]*endpoint
}

// Changed implements driver.Sink. A device's changes in a row reach its clusters as one update, so
// a light whose white turns to a colour never shows half of each.
func (b *Bridge) Changed(changes ...driver.Update) {
	for len(changes) > 0 {
		n := 1
		for n < len(changes) && changes[n].Device == changes[0].Device {
			n++
		}
		dev, run := changes[0].Device, changes[:n]
		changes = changes[n:]
		if b.Writes != nil {
			for _, u := range run {
				b.Writes.Reported(dev, u.Capability)
				if whole := capability.PartOf(u.Capability); whole != "" {
					b.Writes.Reported(dev, whole)
				}
			}
		}
		b.mu.Lock()
		e := b.byDevice[dev]
		b.mu.Unlock()
		if e != nil {
			b.Matter.Node.Update(func() {
				for _, u := range run {
					e.mapped.Update(u.Capability, u.Value)
				}
			})
		}
	}
}

// Availability implements driver.Sink: it's the bridged device's Reachable.
func (b *Bridge) Availability(dev ident.ID, online bool) {
	b.mu.Lock()
	e := b.byDevice[dev]
	b.mu.Unlock()
	if e != nil {
		b.Matter.Node.Update(func() { e.info.SetReachable(online) })
	}
}

// Restore takes a capability's clusters back after a write that didn't happen: to the device's
// value, or to otherwise if the device hasn't reported one. Nil leaves them.
func (b *Bridge) Restore(dev ident.ID, name string, otherwise any) {
	v := otherwise
	if snap, ok := b.Store.Get(dev); ok {
		if known, has := snap.Value(name); has {
			v = known
		}
	}
	b.mu.Lock()
	e := b.byDevice[dev]
	b.mu.Unlock()
	if v != nil && b.Writes != nil {
		b.Writes.Reported(dev, name)
	}
	if e == nil {
		return
	}
	// One update, so a subscriber never sees the move cancelled without its value back.
	b.Matter.Node.Update(func() {
		// A blind that hasn't reported has no position to show: Current comes only from reports.
		if e.mapped.Cancel(name) && v == otherwise {
			return
		}
		if v != nil {
			e.mapped.Update(name, v)
		}
	})
}

// after runs f under the node's lock once d has passed on the bridge's clock, unless stop is called
// first.
func (b *Bridge) after(d time.Duration, f func()) (stop func()) {
	c := b.Clock
	if c == nil {
		c = clock.Real{}
	}
	return clock.AfterFunc(c, d, func() { b.Matter.Node.Update(f) }).Stop
}

// Apply adds, removes and rebuilds endpoints to match want, by endpoint ID. An endpoint whose
// device takes another name keeps its clusters, and one whose name takes other hardware sends its
// writes to that.
func (b *Bridge) Apply(log *slog.Logger, want map[uint16]Device) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.endpoints == nil {
		b.endpoints, b.byDevice = map[uint16]*endpoint{}, map[ident.ID]*endpoint{}
	}
	for id, e := range b.endpoints {
		if d, ok := want[id]; ok && d.Signature() == e.signature {
			if label := Label(cmp.Or(d.Label, d.Name)); label != e.label {
				e.label = label
				b.Matter.Node.Update(func() { e.info.SetLabel(label) })
				log.Info("Relabelled bridged device", "device", ident.DeviceRef(d.Key.Name), "label", label, "endpoint", id)
			}
			continue
		}
		b.Matter.RemoveDevice(id)
		delete(b.endpoints, id)
		log.Info("Removed bridged device", "device", ident.DeviceRef(e.device().Name), "endpoint", id)
	}
	// Each endpoint is brought up to date with what's wanted of it, which can change with no event.
	byDevice := map[ident.ID]*endpoint{}
	for id, e := range b.endpoints {
		d := want[id]
		e.key.Store(&d.Key)
		e.absent, e.product = d.Absent, productOf(d.Product)
		byDevice[d.Key] = e
	}
	b.byDevice = byDevice
	for _, e := range b.endpoints {
		b.refresh(e)
	}
	ids := make([]uint16, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var failed error
	for _, id := range ids {
		if b.endpoints[id] != nil {
			continue
		}
		d := want[id]
		e := &endpoint{
			signature: d.Signature(), label: Label(cmp.Or(d.Label, d.Name)), absent: d.Absent, product: productOf(d.Product),
		}
		e.key.Store(&d.Key)
		d.After = b.after
		// So the log says what a controller asked for, as well as what was written.
		d.Command = func(command string, args ...any) {
			log.Info("Took Matter command", append([]any{"device", ident.DeviceRef(e.device().Name), "command", command},
				args...)...)
		}
		d.Send = func() { b.Writes.Send(e.device()) }
		d.Gathering = func(name string) bool { return b.Writes.Gathering(e.device(), name) }
		e.mapped = Map(d, func(name string, value any) { b.Writes.Add(e.device(), name, value) })
		info, err := b.Matter.AddDeviceTypes(id, e.mapped.Types, e.label, d.uniqueID(), e.mapped.Clusters...)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("adding %s on endpoint %d: %w", d.Key, id, err))
			continue
		}
		e.info = info
		b.endpoints[id], b.byDevice[d.Key] = e, e
		// Start from the bus's state, then follow it.
		b.refresh(e)
		log.Info("Added bridged device", "device", ident.DeviceRef(d.Key.Name), "label", e.label, "endpoint", id,
			"types", len(e.mapped.Types))
	}
	return failed
}

// productOf is what a driver says a device is, as Matter has it.
func productOf(p driver.Product) clusters.Product {
	return clusters.Product{
		VendorName: p.Manufacturer, ProductName: p.Model, SerialNumber: p.SerialNumber,
		SoftwareVersion: p.FirmwareVersion, HardwareVersion: p.HardwareVersion,
	}
}

// refresh brings an endpoint's clusters up to date with the device it's for.
func (b *Bridge) refresh(e *endpoint) {
	snap, _ := b.Store.Get(e.device())
	b.Matter.Node.Update(func() {
		// What a device is, it is while it's away.
		e.info.SetProduct(e.product)
		if e.absent {
			e.info.SetReachable(false)
			return
		}
		for name, v := range snap.Values {
			e.mapped.Update(name, v)
		}
		e.info.SetReachable(snap.Online == nil || *snap.Online)
	})
}
