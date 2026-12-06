package host

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/hub"
	"oikade.dev/internal/ident"
)

// SimulatedDevice is a device with no hardware behind it, from the file --simulate names.
type SimulatedDevice struct {
	Name         string   `json:"name"`
	Room         string   `json:"room,omitempty"`
	Capabilities []string `json:"capabilities"`
	// Values are its first values, by capability.
	Values map[string]any `json:"values,omitempty"`
	// Control arbitrates capabilities, as a Device's spec does.
	Control []control.Entry `json:"control,omitempty"`
}

func ReadSimulated(path string) ([]SimulatedDevice, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var devices []SimulatedDevice
	if err := json.Unmarshal(raw, &devices); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return devices, nil
}

// simInstance is the driver instance simulated devices belong to. A simulated device's name in the
// file is its ID, and its name in its app.
var simInstance = driver.Simulator

// simulator is a driver with no hardware: writes take effect at once, and lines of JSON on its
// input change a device as if from outside.
type simulator struct {
	store *hub.Store
	known *inventory
	log   *slog.Logger
	mu    sync.Mutex
}

type simChange struct {
	Device     string           `json:"device"`
	Capability string           `json:"capability"`
	Value      any              `json:"value"`
	Online     *bool            `json:"online,omitempty"`
	Pair       *SimulatedDevice `json:"pair,omitempty"`
}

// start reports the devices, and with them everything the registry says it has here.
func (s *simulator) start(devices []SimulatedDevice) error {
	s.known.attach(simInstance)
	for _, d := range devices {
		if err := s.pair(d); err != nil {
			return err
		}
	}
	return nil
}

func (s *simulator) pair(d SimulatedDevice) error {
	dev, err := s.known.paired(simInstance, driver.AppDevice{
		ID: d.Name, Name: d.Name, Room: d.Room, Capabilities: d.Capabilities,
	}, d.Control)
	if err != nil {
		return fmt.Errorf("device %s: %w", d.Name, err)
	}
	if len(d.Values) > 0 {
		if err := s.report(dev, d.Values); err != nil {
			return fmt.Errorf("device %s: %w", d.Name, err)
		}
	}
	s.store.Discovered(dev, driver.Info{Found: true, Capabilities: d.Capabilities})
	return nil
}

func (s *simulator) read(r io.Reader) {
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		var c simChange
		if err := json.Unmarshal(lines.Bytes(), &c); err != nil {
			s.log.Error("Ignored unreadable simulated change", "err", err)
			continue
		}
		if c.Pair != nil {
			if err := s.pair(*c.Pair); err != nil {
				s.log.Error("Ignored simulated device", "err", err, "device", c.Pair.Name)
			}
			continue
		}
		dev, ok := s.known.key(simInstance, c.Device)
		if !ok {
			s.log.Info("Ignored simulated change to a device not on record", "device", c.Device)
			continue
		}
		if c.Online != nil {
			s.store.Availability(dev, *c.Online)
			if c.Capability == "" {
				continue
			}
		}
		if err := s.report(dev, map[string]any{c.Capability: c.Value}); err != nil {
			s.log.Error("Ignored simulated change", "err", err, "device", c.Device, "capability", c.Capability)
		}
	}
}

// report is the device reporting values, as one report. One that's invalid refuses them all.
func (s *simulator) report(dev ident.ID, values map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.store.Get(dev)
	if !ok {
		return fmt.Errorf("unknown device %s", ident.DeviceRef(dev.Name))
	}
	values, err := capability.LightReport(snap.Info.Capabilities, values)
	if err != nil {
		return err
	}
	valid := make(map[string]any, len(values))
	for name, value := range values {
		if value == nil {
			valid[name] = nil
			continue
		}
		v, err := capability.Validate(name, value)
		if err != nil {
			return err
		}
		valid[name] = v
	}
	now := time.Now()
	s.store.Seen(dev, now)
	var changes []driver.Update
	for _, name := range slices.Sorted(maps.Keys(valid)) {
		if previous, known := snap.Values[name]; driver.Differs(previous, known, valid[name]) {
			changes = append(changes, driver.Update{Device: dev, Capability: name, Value: valid[name], Previous: snap.Values[name], Time: now})
		}
	}
	if len(changes) > 0 {
		s.store.Changed(changes...)
	}
	return nil
}

// Set implements driver.Setter: the device takes the set as one change, and reports it as one.
func (s *simulator) Set(_ context.Context, dev ident.ID, writes ...driver.Write) error {
	values := driver.Values(writes)
	if err := s.report(dev, values); err != nil {
		return err
	}
	s.log.Info("Wrote simulated device", "device", ident.DeviceRef(dev.Name), "values", values)
	return nil
}
