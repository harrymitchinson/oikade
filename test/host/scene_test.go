package host

import (
	"maps"
	"testing"
)

// A scene that starts sets each device once: the film, as the TV comes on, reaches the lamp as one
// set of its own brightness and its look's on.
func TestASceneReachesADeviceAsOneSet(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.mustDeploy("film")
	r.sync()
	lamp := simRef("living-lamp")
	before := r.count(wrote, "device", lamp)
	r.change("living-tv", "on", true)
	r.awaitCount(1, wrote, "device", lamp, "value", 15.0)
	r.sync()
	if n := r.count(wrote, "device", lamp); n != before+1 {
		t.Fatalf("the lamp was written %d times as the film started, want once\n%s", n-before, r.dump())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.lines {
		if !l.is(wrote, "device", lamp, "value", 15.0) {
			continue
		}
		values, _ := l["values"].(map[string]any)
		if want := map[string]any{"on": true, "brightness": 15.0}; !maps.Equal(values, want) {
			t.Errorf("the lamp's set is %v, want %v", values, want)
		}
	}
}
