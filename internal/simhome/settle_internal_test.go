package simhome

import (
	"os"
	"slices"
	"testing"
	"time"

	"oikade.dev/internal/clock"
)

// Every test here settles only when the engine says it may be idle: one it doesn't tell fails as
// a home that didn't settle, rather than passing a millisecond late each time. It keeps the package
// fast too: on Linux, each recheck's sleep takes about a millisecond, however short it's asked for.
func TestMain(m *testing.M) {
	settleRecheck = time.Hour
	os.Exit(m.Run())
}

// An event noted after a settle gave up waits for the next settle, which puts it in order with that
// one's, so oikade dev prints each line once and in order, whatever it printed in between.
func TestALateEventShowsAfterTheNextSettleInOrder(t *testing.T) {
	s := &Sim{clock: clock.NewFake(time.Date(2030, time.January, 12, 11, 0, 0, 0, time.UTC))}
	texts := func(events []Event) (out []string) {
		for _, e := range events {
			out = append(out, e.Text)
		}
		return out
	}
	s.mu.Lock()
	s.note(wrote, "Wrote hardware/simulator/desk-lamp/on", " = true")
	s.note(ruleChanged, "case/simulator/desk-lamp/on/evening", " applies")
	s.mu.Unlock()
	s.order()
	printed := s.Events()
	if want := []string{"case/simulator/desk-lamp/on/evening applies", "Wrote hardware/simulator/desk-lamp/on = true"}; !slices.Equal(texts(printed), want) {
		t.Fatalf("first settle's events are %q, want %q", texts(printed), want)
	}

	s.mu.Lock()
	s.note(wrote, "Wrote hardware/simulator/desk-lamp/on", " = false")
	s.mu.Unlock()
	if got := s.Events(); len(got) != len(printed) {
		t.Fatalf("an event noted between settles shows before the next: %q", texts(got))
	}

	s.mu.Lock()
	s.note(ruleChanged, "case/simulator/desk-lamp/on/evening", " no longer applies")
	s.mu.Unlock()
	s.order()
	rest := s.Events()[len(printed):]
	if want := []string{"case/simulator/desk-lamp/on/evening no longer applies", "Wrote hardware/simulator/desk-lamp/on = false"}; !slices.Equal(texts(rest), want) {
		t.Fatalf("next settle's events are %q, want %q", texts(rest), want)
	}
}
