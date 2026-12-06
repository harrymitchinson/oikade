package hue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"oikade.dev/contract/v1"
	"oikade.dev/internal/capability"
	"oikade.dev/internal/color"
	"oikade.dev/sdk/plugin"
)

// errLost is a write still waiting when the session ended.
var errLost = errors.New("lost the Hue bridge before the write went")

// write is a change to one light, waiting its turn: one or more of its capabilities, sent as one
// command.
type write struct {
	device, light string
	values        map[string]any
	// done is told how the write went, or nil when a newer one took it in, unless its Set stopped
	// waiting first. It's buffered, so telling it never waits.
	done chan error
	// sending is set once the write has left the queue, and abandoned once its Set has returned
	// without it, so the writer logs how it went instead. The writer's mu guards both.
	sending, abandoned bool
}

// body is the light command. A brightness without an on leaves the light as it is: one that's off
// takes it, and comes on at it. A white goes as whole mireds, which the bridge takes, and a colour
// as the xy of its hue and saturation, to the four decimals the bridge keeps.
func (w write) body() map[string]any {
	body := map[string]any{}
	if v, ok := w.values[contract.On]; ok {
		body["on"] = map[string]any{"on": v}
	}
	if v, ok := w.values[contract.Brightness]; ok {
		body["dimming"] = map[string]any{"brightness": v}
	}
	if k, ok := w.values[contract.ColorTemperature].(float64); ok {
		body["color_temperature"] = map[string]any{"mirek": math.Round(color.Mireds(k))}
	}
	h, ok := w.values[contract.Hue].(float64)
	s, ok2 := w.values[contract.Saturation].(float64)
	if ok && ok2 {
		xy := color.HS{Hue: h, Saturation: s}.XY()
		body["color"] = map[string]any{"xy": map[string]any{"x": decimals4(xy.X), "y": decimals4(xy.Y)}}
	}
	return body
}

func decimals4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

// otherView says values set a light's colour the other way from capability c: as a white, over an
// older hue or saturation, or as a colour, over an older colour temperature.
func otherView(values map[string]any, c string) bool {
	_, white := values[contract.ColorTemperature]
	_, colour := values[contract.Hue]
	switch c {
	case contract.ColorTemperature:
		return colour
	case contract.Hue, contract.Saturation:
		return white
	}
	return false
}

// writer sends a session's writes to the bridge in the order they came, one every pace at most, as
// the bridge asks of light commands. A newer write to a light joins the one still waiting for it,
// its values over the older's, so the light ends where it was last set, in one command.
type writer struct {
	// pace is the least time between writes, and timeout bounds sending one.
	pace, timeout time.Duration
	log           *slog.Logger
	// lost ends the session, when the bridge doesn't answer a write.
	lost func(err error)

	mu      sync.Mutex
	waiting []*write
	closed  bool
	// wake is signalled when a write is added.
	wake chan struct{}
}

func newWriter(t timing, lost func(error), log *slog.Logger) *writer {
	return &writer{pace: t.pace, timeout: t.write, lost: lost, log: log, wake: make(chan struct{}, 1)}
}

// add queues a write, or joins it to the one waiting for its light, in that one's place. A light has
// one write waiting at most.
func (w *writer) add(next *write) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errLost
	}
	for i, q := range w.waiting {
		if q.light != next.light {
			continue
		}
		w.finishLocked(q, nil)
		for c, v := range q.values {
			if _, newer := next.values[c]; !newer && !otherView(next.values, c) {
				next.values[c] = v
			}
		}
		w.waiting[i] = next
		return nil
	}
	w.waiting = append(w.waiting, next)
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return nil
}

// finishLocked tells a write's Set how it went, or logs it if its Set has returned. Call with mu
// held.
func (w *writer) finishLocked(q *write, err error) {
	switch {
	case !q.abandoned:
		q.done <- err
	case errors.Is(err, errLost):
		w.log.Warn("Dropped Hue write", "err", err, "device", q.device, "values", q.values)
	case err != nil:
		w.log.Warn("Could not write to Hue light", "err", err, "device", q.device, "values", q.values)
	}
}

// abandon is a write's Set returning before it's done, which it may only while the write waits: once
// it's being sent, the bridge's answer is close.
func (w *writer) abandon(q *write) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if q.sending {
		return false
	}
	q.abandoned = true
	return true
}

func (w *writer) run(ctx context.Context, c *client) {
	var last time.Time
	for {
		w.mu.Lock()
		ready := len(w.waiting) > 0
		w.mu.Unlock()
		if !ready {
			select {
			case <-w.wake:
				continue
			case <-ctx.Done():
				return
			}
		}
		if wait := time.Until(last.Add(w.pace)); wait > 0 {
			sleep(ctx, wait)
			if ctx.Err() != nil {
				return
			}
		}
		// The head may have been replaced while the pace held it: the newest goes.
		w.mu.Lock()
		if len(w.waiting) == 0 {
			w.mu.Unlock()
			continue
		}
		next := w.waiting[0]
		w.waiting = w.waiting[1:]
		next.sending = true
		w.mu.Unlock()
		last = time.Now()
		sending, cancel := context.WithTimeout(ctx, w.timeout)
		err := c.put(sending, typeLight, next.light, next.body())
		cancel()
		var refused *apiError
		switch {
		case err != nil && ctx.Err() != nil:
			err = errLost
		case err != nil && !errors.As(err, &refused):
			// A bridge that doesn't answer a write is gone, whatever the stream says: every write
			// after it would wait as long.
			w.lost(err)
		}
		w.mu.Lock()
		w.finishLocked(next, err)
		w.mu.Unlock()
	}
}

// close ends the writer: what's waiting won't go.
func (w *writer) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	for _, q := range w.waiting {
		w.finishLocked(q, errLost)
	}
	w.waiting = nil
}

// Set implements plugin.Handler. It queues the write for its turn, as one light command, and
// returns once the bridge has taken it, before the light has changed: the event stream then shows
// it. A write still waiting for its turn after timing's set returns, and goes in its turn with any
// newer one joined to it. It fails at once while there's no session.
func (b *bridge) Set(ctx context.Context, _ *plugin.Plugin, cmd contract.SetCommand) error {
	b.mu.Lock()
	var d *device
	if b.home != nil {
		d = b.home.devices[cmd.ID]
	}
	w := b.writer
	b.mu.Unlock()
	switch {
	case w == nil:
		return fmt.Errorf("can't reach %s", b.describe())
	case d == nil:
		return fmt.Errorf("no Hue device %s", cmd.ID)
	case d.light == "":
		return fmt.Errorf("%s has no light to set", cmd.ID)
	}
	values := make(map[string]any, len(cmd.Values))
	for _, v := range cmd.Values {
		if err := sendable(cmd.ID, d.info.Capabilities, v); err != nil {
			return err
		}
		values[v.Capability] = v.Value
	}
	_, white := values[contract.ColorTemperature]
	_, hue := values[contract.Hue]
	_, saturation := values[contract.Saturation]
	switch {
	case hue != saturation:
		return fmt.Errorf("can't set a hue or a saturation alone on %s: a colour is both", cmd.ID)
	case white && hue:
		return fmt.Errorf("can't set a white and a colour at once on %s", cmd.ID)
	}
	next := &write{device: cmd.ID, light: d.light, values: values, done: make(chan error, 1)}
	if err := w.add(next); err != nil {
		return err
	}
	t := time.NewTimer(b.timing.set)
	defer t.Stop()
	select {
	case err := <-next.done:
		return err
	case <-t.C:
		if w.abandon(next) {
			return nil
		}
	case <-ctx.Done():
		if w.abandon(next) {
			return ctx.Err()
		}
	}
	// It's being sent, which timing's write bounds.
	return <-next.done
}

// sendable refuses a value the plugin can't send to a light with these capabilities.
func sendable(id string, capabilities []string, v contract.SetValue) error {
	refused := fmt.Sprintf("can't set %s to %v on %s", v.Capability, v.Value, id)
	spec, _ := capability.Lookup(v.Capability)
	switch {
	case !slices.Contains(capabilities, v.Capability):
		return fmt.Errorf("%s: it has no %s", refused, v.Capability)
	case !spec.Writable:
		return fmt.Errorf("%s: it's read only", refused)
	}
	switch value := v.Value.(type) {
	case bool:
		if spec.Kind == capability.KindBool {
			return nil
		}
	case float64:
		if spec.Kind != capability.KindNumber {
			break
		}
		if !(value >= spec.Min && value <= spec.Max) {
			return fmt.Errorf("%s: it's from %g to %g", refused, spec.Min, spec.Max)
		}
		return nil
	}
	return errors.New(refused)
}
