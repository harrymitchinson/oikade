// Package engine runs rules and arbitrates capabilities. A hold keeps a capability at a value while
// its window, when or budget says so. A flow runs when its trigger fires and its condition holds.
package engine

import (
	"time"

	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/ident"
)

// Compiled is a validated rule, ready to run.
type Compiled struct {
	Key        ident.ID
	Generation int64
	Mode       Mode
	// changes are the rule's change triggers, and timers its at and sun triggers.
	changes []Change
	timers  []timeTrigger
	// StartingDeadline is how late a missed timer may still fire on startup.
	StartingDeadline time.Duration
	// Since is when a missed timer was last accounted for.
	Since time.Time
	// sinceLoad makes Since the time of the first Load, for a rule with no Since of its own.
	sinceLoad bool
	// condition is nil when there is none.
	condition Condition
	body      Body
	// hold is nil for a flow.
	hold *hold
}

type action struct {
	device     string
	room       string
	capability string
	// types limits a room's set to devices of these types. None means every device.
	types []devicetype.Type
	value any
	delay time.Duration
	// release names the Rule a release action releases.
	release string
	// claimFor, until and priority shape a set on an arbitrated capability as a claim.
	claimFor time.Duration
	until    Until
	priority Priority
	// sets are a step of several sets, made as one.
	sets []action
}

// matches reports whether a capability change to value on a device, currently in room and of types,
// triggers the Rule. room is empty when the device has none. A change to no value triggers nothing.
func (c *Compiled) matches(device, room string, types []devicetype.Type, name string, value any) bool {
	if value == nil {
		return false
	}
	for _, t := range c.changes {
		if t.Signal != "" || t.Capability != name || t.To != nil && t.To != value {
			continue
		}
		if (t.Device != "" && t.Device == device) || (t.Room != "" && t.Room == room && devicetype.Any(types, t.DeviceTypes)) {
			return true
		}
	}
	return false
}

// matchesSignal reports whether a signal's change to value triggers the Rule.
func (c *Compiled) matchesSignal(name string, value bool) bool {
	for _, t := range c.changes {
		if t.Signal == name && (t.To == nil || t.To == value) {
			return true
		}
	}
	return false
}

// eval evaluates the condition. No condition means true.
func (c *Compiled) eval(vars Vars) (bool, error) {
	if c.condition == nil {
		return true, nil
	}
	return c.condition(vars)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
