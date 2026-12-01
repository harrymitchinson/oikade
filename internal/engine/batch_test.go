package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"oikade.dev/internal/capability"
	"oikade.dev/internal/control"
	"oikade.dev/internal/ident"
)

var hallLight = ident.ID{Name: "hall-light"}

// hallLightRig is the hall light with its on and brightness arbitrated, off at 100.
func hallLightRig(t *testing.T, rules ...*Compiled) *rig {
	t.Helper()
	return startRigWith(t, rigOptions{
		now: local("2026-10-21 20:00 BST"),
		values: map[string]map[string]any{
			"hall-motion": {capability.Occupied: false},
			"hall-light":  {capability.On: false, capability.Brightness: 100.0},
		},
		control: map[string][]control.Entry{"hall-light": {
			entry(capability.On, "false", control.NameOverride, "1h"),
			entry(capability.Brightness, "100", control.NameOverride, "1h"),
		}},
	}, rules...)
}

func (r *rig) sets() string {
	r.setter.mu.Lock()
	defer r.setter.mu.Unlock()
	return fmt.Sprint(r.setter.sets)
}

// Two holds on the hall light's on and its brightness start in one look, and reach it as one set.
func TestOneLooksClaimsOnADeviceAreOneSet(t *testing.T) {
	motion := isTrue("hall-motion", capability.Occupied)
	r := hallLightRig(t,
		holdRule(t, "hall-on", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: motion}),
		holdRule(t, "hall-dim", Hold{Device: "hall-light", Capability: capability.Brightness, Value: 40.0, When: motion}),
	)
	r.change("hall-motion", capability.Occupied, true)
	if got, want := r.sets(), "[[{hall-light brightness 40} {hall-light on true}]]"; got != want {
		t.Errorf("sets %s, want %s", got, want)
	}
	if by := r.setter.writers(); len(by) != 2 || by[0] != "Rule/hall-dim" || by[1] != "Rule/hall-on" {
		t.Errorf("the writes are by %q, want each by its own rule", by)
	}
}

// Two claims made apart are two sets, and ending at one instant they're one.
func TestClaimsThatEndAtOneInstantAreOneSet(t *testing.T) {
	r := hallLightRig(t)
	ends := r.clock.Now().Add(time.Hour)
	for _, c := range []struct {
		name  string
		value float64
	}{{capability.On, 1}, {capability.Brightness, 40}} {
		claim := control.Claim{Source: "Rule/film", Level: control.Normal, Value: c.value, Expires: ends}
		if _, err := r.e.Claim(t.Context(), hallLight, c.name, claim); err != nil {
			t.Fatal(err)
		}
		r.settle()
	}
	r.at("2026-10-21 21:00 BST")
	want := "[[{hall-light on true}] [{hall-light brightness 40}] [{hall-light brightness 100} {hall-light on false}]]"
	if got := r.sets(); got != want {
		t.Errorf("sets %s, want %s", got, want)
	}
}

// A batch that claims what a capability already is sends only what changes.
func TestASetCarriesOnlyWhatChanged(t *testing.T) {
	r := hallLightRig(t)
	_, err := r.e.Claims(t.Context(), []ClaimChange{
		{Device: hallLight, Capability: capability.On, Claim: &control.Claim{Source: "Rule/evening", Level: control.Normal, Value: 1}},
		{Device: hallLight, Capability: capability.Brightness, Claim: &control.Claim{Source: "Rule/evening", Level: control.Normal, Value: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.settle()
	if got, want := r.sets(), "[[{hall-light on true}]]"; got != want {
		t.Errorf("sets %s, want %s", got, want)
	}
}

// A claim made and ended in one batch settles before anything's written: the device never takes
// the value it held for no time.
func TestABatchSettlesBeforeItWrites(t *testing.T) {
	r := hallLightRig(t)
	claim := control.Claim{Source: "Rule/blink", Level: control.Normal, Value: 1}
	_, err := r.e.Claims(t.Context(), []ClaimChange{
		{Device: hallLight, Capability: capability.On, Claim: &claim},
		{Device: hallLight, Capability: capability.On, Source: claim.Source},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.settle()
	if got := r.sets(); got != "[]" {
		t.Errorf("sets %s, want none", got)
	}
}

// unarbitrating is a host that arbitrates none of the capabilities it's sent claims on, as when
// their device's claims can't be read.
type unarbitrating struct{ claimWatch }

func (u *unarbitrating) Claims(_ context.Context, changes []ClaimChange) ([]int, error) {
	all := make([]int, len(changes))
	for i := range changes {
		all[i] = i
	}
	return all, nil
}

// A claim the host doesn't arbitrate is written instead, and a hold whose write fails tries again
// at its retry, as a write it made itself would.
func TestAClaimWrittenInsteadIsTriedAgain(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:         local("2026-10-21 20:00 BST"),
		arbitration: &unarbitrating{},
		values:      map[string]map[string]any{"hall-motion": {capability.Occupied: false}, "hall-light": {capability.On: false}},
		control:     map[string][]control.Entry{"hall-light": {entry(capability.On, "false", control.NameOverride, "1h")}},
	}, holdRule(t, "hall-on", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: isTrue("hall-motion", capability.Occupied)}))
	r.failing("hall-light")
	r.change("hall-motion", capability.Occupied, true)
	r.wrote(1, "the write in place of the claim")
	r.at("2026-10-21 20:01 BST")
	r.wrote(2, "the write again at the retry")
}

// A step's claim the host doesn't arbitrate is written in the same set as the step's plain write
// to that device.
func TestAStepsClaimWrittenInsteadJoinsItsSet(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:         local("2026-10-21 20:00 BST"),
		arbitration: &unarbitrating{},
		values: map[string]map[string]any{
			"hall-motion": {capability.Occupied: false},
			"hall-light":  {capability.On: false, capability.Brightness: 100.0},
		},
		control: map[string][]control.Entry{"hall-light": {entry(capability.Brightness, "100", control.NameOverride, "1h")}},
	}, holdRule(t, "evening", Hold{Device: "hall-light", Capability: capability.On, Value: true, When: isTrue("hall-motion", capability.Occupied)}))
	err := r.e.Apply(t.Context(), ident.ID{Name: "evening"}, Sets{
		{Device: "hall-light", Capability: capability.On, Value: true},
		{Device: "hall-light", Capability: capability.Brightness, Value: 40.0, For: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.sets(), "[[{hall-light brightness 40} {hall-light on true}]]"; got != want {
		t.Errorf("sets %s, want %s", got, want)
	}
}

// A capability with no default that nothing claims is left as it is: nothing's written when its
// device is found, and status says nothing sets it.
func TestNothingIsWrittenToACapabilityNothingSets(t *testing.T) {
	r := startRigWith(t, rigOptions{
		now:     local("2026-10-21 20:00 BST"),
		values:  map[string]map[string]any{"hall-light": {capability.On: true}},
		control: map[string][]control.Entry{"hall-light": {entry(capability.On, "", control.NameOverride, "1h")}},
	})
	r.settle()
	if got := r.sets(); got != "[]" {
		t.Errorf("sets %s, want none", got)
	}
	if s := r.status("hall-light", capability.On); s.Level != control.NameNone || s.Value != nil {
		t.Errorf("status %+v, want nothing setting it", s)
	}
}
