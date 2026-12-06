package zigbee2mqtt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/logging"
	"oikade.dev/internal/mqtt"
	"oikade.dev/sdk/plugin"
)

// DefaultBaseTopic is Zigbee2MQTT's own default mqtt.base_topic.
const DefaultBaseTopic = "zigbee2mqtt"

const (
	disconnectTimeout = 2 * time.Second
	// connectTimeout bounds reaching the broker when the plugin starts. Going on waiting would leave
	// a plugin that looks well to the host, which restarts one that gives up, with a backoff.
	connectTimeout = time.Minute
)

// errBridgeOffline is a write while Zigbee2MQTT says it's offline, which nothing would act on.
var errBridgeOffline = errors.New("zigbee2mqtt is offline")

// Config is the plugin's configuration, as a home writes it.
type Config struct {
	// Broker is the MQTT broker Zigbee2MQTT uses, as the host reaches it, such as
	// mqtt://broker:1883. With a Password, it names the user: mqtt://oikade@broker:1883.
	Broker string
	// Password is the broker's password, such as oikade.Var("BROKER_PASSWORD"). "" is none.
	Password string
	// BaseTopic is Zigbee2MQTT's mqtt.base_topic. It defaults to DefaultBaseTopic.
	BaseTopic string
}

// check says what's wrong with c, before anything connects.
func (c Config) check() error {
	if c.Broker == "" {
		return errors.New("zigbee2mqtt.Config has no Broker: set it to the broker Zigbee2MQTT uses, such as mqtt://broker:1883")
	}
	u, err := url.Parse(c.Broker)
	if err != nil || u.Host == "" || !slices.Contains([]string{"mqtt", "tcp", "mqtts", "ssl", "tls", "ws", "wss"}, u.Scheme) {
		return errors.New("zigbee2mqtt.Config's Broker isn't a broker's URL, such as mqtt://broker:1883")
	}
	if _, ok := u.User.Password(); ok {
		return errors.New("zigbee2mqtt.Config's Broker has a password in it: pass it as Password, such as an oikade.Var, so it isn't in your code")
	}
	if c.Password != "" && u.User.Username() == "" {
		return fmt.Errorf("zigbee2mqtt.Config's Broker names no user for its Password, such as mqtt://oikade@%s", u.Host)
	}
	return nil
}

// New returns the plugin's Factory, for home.Plugin. Its Config needs a Broker.
func New(c Config) plugin.Factory {
	return factory(c, slog.New(slog.NewJSONHandler(os.Stderr, nil)))
}

func factory(c Config, log *slog.Logger) plugin.Factory {
	// Space around it, as the environment can leave, is no part of a password.
	c.Password = strings.TrimSpace(c.Password)
	if c.BaseTopic == "" {
		c.BaseTopic = DefaultBaseTopic
	}
	return func(env plugin.Environment, declared []contract.DeclaredDevice) (plugin.Handler, error) {
		if err := c.check(); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(declared))
		for _, d := range declared {
			ids = append(ids, d.ID)
		}
		return &bridge{
			config: c, name: env.Root.Plugin(), declared: ids, up: true, online: map[string]bool{},
			infoHeard: make(chan struct{}), stateHeard: make(chan struct{}), infoWait: defaultInfoWait,
			connectTimeout: connectTimeout, log: log,
		}, nil
	}
}

// bridge is the plugin: it follows an Instance and reports what it hears through the SDK.
type bridge struct {
	config Config
	// name is the plugin's, as the home imports it, for setup to name.
	name string
	// declared are the devices on record, which are reported, not found, once they've left
	// Zigbee2MQTT.
	declared       []string
	connectTimeout time.Duration
	log            *slog.Logger
	instance       *Instance

	// ctx and plugin are set before anything can be heard.
	ctx    context.Context
	plugin *plugin.Plugin

	mu sync.Mutex
	// up is whether Zigbee2MQTT can be reached, and online each device's last availability. A device
	// with none is taken as online, because Zigbee2MQTT reports availability only if it's turned on.
	up     bool
	online map[string]bool
	// reported is every device reported, and whether it's found.
	reported map[string]bool
	// heard holds the values of the message being taken in, until Seen ends it.
	heard map[string]contract.State
	// info is Zigbee2MQTT's bridge/info, once infoHeard is closed, and infoWait how long to wait
	// for it.
	info      *bridgeInfo
	infoHeard chan struct{}
	infoWait  time.Duration
	// stateHeard is closed once bridge/state is first heard, which a broker may deliver after
	// bridge/info, though both are retained.
	stateHeard     chan struct{}
	stateHeardOnce sync.Once
	// connected is whether the plugin has the broker now.
	connected bool
	// reporting is held while devices are reported, so that a report with nothing to list can't
	// overtake one from a device list.
	reporting sync.Mutex
}

var (
	_ plugin.Handler = (*bridge)(nil)
	_ plugin.Setup   = (*bridge)(nil)
)

// Serve implements plugin.Handler.
func (b *bridge) Serve(ctx context.Context, p *plugin.Plugin) error {
	b.ctx, b.plugin = ctx, p
	opts := []mqtt.Option{mqtt.WithOnDisconnect(b.connectionLost), mqtt.WithOnConnect(b.connectionMade)}
	if password := b.config.Password; password != "" {
		// Never log it.
		opts = append(opts, mqtt.WithPassword(func() (string, error) { return password, nil }))
	}
	// The connection outlives ctx, so that it can be left cleanly: a connection cut when ctx ends
	// makes everything after it wait for a reply that isn't coming, and a deploy wait with it.
	life, cut := context.WithCancel(logging.NewContext(context.WithoutCancel(ctx), b.log))
	defer cut()
	dial, cancel := context.WithTimeout(ctx, b.connectTimeout)
	defer cancel()
	connecting := context.AfterFunc(dial, cut)
	client, err := mqtt.Connect(life, b.config.Broker, clientID(), opts...)
	if !connecting() {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("could not reach the broker within %s", b.connectTimeout)
	}
	if err != nil {
		return err
	}
	defer func() {
		leaving, done := context.WithTimeout(life, disconnectTimeout)
		defer done()
		_ = client.Disconnect(leaving)
	}()
	b.instance = &Instance{
		Key:           ident.ID{Name: b.config.BaseTopic},
		BaseTopic:     b.config.BaseTopic,
		Bus:           client,
		Sink:          b,
		Now:           time.Now,
		Log:           b.log,
		OnBridgeState: b.setUp,
		OnListed:      b.publishAllAvailability,
		OnBridgeInfo:  b.heardInfo,
	}
	if err := b.instance.Start(ctx); err != nil {
		return err
	}
	go b.awaitInfo(ctx)
	<-ctx.Done()
	return nil
}

// Set implements plugin.Handler. It sends Zigbee2MQTT the whole command as one message. The result
// is reported when Zigbee2MQTT publishes it.
func (b *bridge) Set(ctx context.Context, _ *plugin.Plugin, cmd contract.SetCommand) error {
	b.mu.Lock()
	up := b.up
	b.mu.Unlock()
	if !up {
		return errBridgeOffline
	}
	return b.instance.Set(ctx, device(cmd.ID), cmd.Values...)
}

// setUp follows <base>/bridge/state, which is Zigbee2MQTT's Last Will. With no process of its own to
// watch, this is how Oikade learns Zigbee2MQTT has stopped.
func (b *bridge) setUp(up bool) {
	b.mu.Lock()
	changed := up != b.up
	b.up = up
	b.mu.Unlock()
	b.stateHeardOnce.Do(func() { close(b.stateHeard) })
	if changed {
		b.log.Info("Zigbee2MQTT changed state", "online", up)
		b.publishAllAvailability()
	}
}

// connectionLost is the broker going, which hides whatever Zigbee2MQTT says: no message could say it
// has gone. A reconnect brings the retained state back. It doesn't wait, because the MQTT client
// waits for this.
func (b *bridge) connectionLost() {
	b.mu.Lock()
	b.connected = false
	b.mu.Unlock()
	go b.setUp(false)
}

func (b *bridge) connectionMade(context.Context) {
	b.mu.Lock()
	b.connected = true
	b.mu.Unlock()
}

func (b *bridge) publishAllAvailability() {
	b.mu.Lock()
	ids := slices.Sorted(maps.Keys(b.reported))
	b.mu.Unlock()
	for _, id := range ids {
		b.publishAvailability(id)
	}
}

// publishAvailability reports a device online only if it's paired, and it and Zigbee2MQTT are up.
func (b *bridge) publishAvailability(id string) {
	b.mu.Lock()
	online, known := b.online[id]
	online = b.up && b.reported[id] && (online || !known)
	b.mu.Unlock()
	b.check(b.plugin.SetAvailability(b.ctx, id, online), "Could not report availability", id)
}

func (b *bridge) check(err error, msg, id string) {
	if err != nil && !errors.Is(err, plugin.ErrClosed) && b.ctx.Err() == nil {
		b.log.Error(msg, "device", id, "err", err)
	}
}

// Inventory implements driver.Sink: Zigbee2MQTT's list is the plugin's.
func (b *bridge) Inventory(_ driver.InstanceKey, devices []driver.AppDevice) {
	b.reporting.Lock()
	defer b.reporting.Unlock()
	reports := make([]contract.DeviceReport, 0, len(devices)+len(b.declared))
	discovered := make([]contract.DiscoveredDevice, 0, len(devices))
	paired := make(map[string]ident.ID, len(devices))
	for _, d := range devices {
		paired[d.ID] = device(d.ID)
		var ranges map[string]contract.Range
		for c, r := range d.Ranges {
			if ranges == nil {
				ranges = map[string]contract.Range{}
			}
			ranges[c] = contract.Range(r)
		}
		listed := contract.DiscoveredDevice{
			ID: d.ID, Manufacturer: d.Manufacturer, Model: d.Model, SerialNumber: d.SerialNumber,
			FirmwareVersion: d.FirmwareVersion, HardwareVersion: d.HardwareVersion, Capabilities: d.Capabilities,
			Ranges: ranges, Name: d.Name, DeviceType: string(d.DeviceType),
		}
		discovered = append(discovered, listed)
		reports = append(reports, contract.DeviceReport{
			ID: listed.ID, Found: true, Manufacturer: listed.Manufacturer, Model: listed.Model,
			SerialNumber: listed.SerialNumber, FirmwareVersion: listed.FirmwareVersion,
			HardwareVersion: listed.HardwareVersion, Capabilities: listed.Capabilities, Ranges: ranges,
			DeviceType: listed.DeviceType,
		})
	}
	for _, id := range b.declared {
		if _, ok := paired[id]; !ok {
			reports = append(reports, contract.DeviceReport{ID: id})
		}
	}
	// Each of these publishes, so the host hears the list twice when it changes. It takes that in
	// the same way both times.
	b.check(b.plugin.SetDiscovered(b.ctx, discovered), "Could not report discovered devices", "")
	b.check(b.plugin.SetDevices(b.ctx, reports, 0), "Could not report devices", "")
	b.instance.SetDevices(paired)

	b.mu.Lock()
	b.reported = make(map[string]bool, len(reports))
	for _, r := range reports {
		b.reported[r.ID] = r.Found
	}
	b.mu.Unlock()
}

// Availability implements driver.Sink.
func (b *bridge) Availability(dev ident.ID, online bool) {
	b.mu.Lock()
	b.online[dev.Name] = online
	_, reported := b.reported[dev.Name]
	b.mu.Unlock()
	if reported {
		b.publishAvailability(dev.Name)
	}
}

// Changed implements driver.Sink. Seen ends the message, and reports it whole.
func (b *bridge) Changed(changes ...driver.Update) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.heard == nil {
		b.heard = map[string]contract.State{}
	}
	for _, u := range changes {
		if b.heard[u.Device.Name] == nil {
			b.heard[u.Device.Name] = contract.State{}
		}
		b.heard[u.Device.Name][u.Capability] = u.Value
	}
}

// Seen implements driver.Sink. A message that changes nothing is published too: it's how Oikade
// knows a steady sensor is alive.
func (b *bridge) Seen(dev ident.ID, _ time.Time) {
	b.mu.Lock()
	values := b.heard[dev.Name]
	delete(b.heard, dev.Name)
	b.mu.Unlock()
	if values == nil {
		values = contract.State{}
	}
	b.check(b.plugin.ReportState(b.ctx, dev.Name, values), "Could not report state", dev.Name)
}

// Discovered implements driver.Sink. Inventory reports the same thing.
func (b *bridge) Discovered(ident.ID, driver.Info) {}

// Undeclared implements driver.Sink. Every device is reported, so none are.
func (b *bridge) Undeclared(driver.InstanceKey, int) {}

// device names a device to the Instance by its IEEE address.
func device(id string) ident.ID { return ident.ID{Name: id} }

// onlinePayload reads Zigbee2MQTT's states: {"state":"online"} from 2.x, and a bare string before.
func onlinePayload(payload []byte) bool {
	var obj struct {
		State string `json:"state"`
	}
	if json.Unmarshal(payload, &obj) == nil && obj.State != "" {
		return obj.State == "online"
	}
	return string(payload) == "online"
}

// clientID is random, so that a plugin's next process doesn't race the last one for its session.
func clientID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "oikade-zigbee2mqtt-" + hex.EncodeToString(b)
}
