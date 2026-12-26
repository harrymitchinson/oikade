// Package host tests the host and your process as what they are: separate programs. It builds
// oikade-host and oikade, and a home as a module of its own, then starts, kills and freezes them.
//
// Nothing here orders events with a sleep. A test waits for a line of the host's log, and sync
// proves the process has caught up.
package host

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"oikade.dev/internal/host/wire"
	"oikade.dev/test/internal/childrace"
)

const (
	wrote     = "Wrote simulated device"
	started   = "Started automations process"
	attached  = "Connected automations process"
	waitLimit = 45 * time.Second
)

var (
	buildOnce sync.Once
	buildErr  error
	buildDir  string
	hostBin   string
	ctlBin    string
	homeBin   string
)

// TestMain fails the tests if a host, home, plugin or CLI they started reported a data race.
func TestMain(m *testing.M) {
	code := childrace.Main(m)
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// build builds the binaries once. The home goes in a module of its own, outside this one, so it
// compiles only if the public package oikade is enough.
func build(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "oikbin") //nolint:usetesting // every test shares it
		if err != nil {
			buildErr = err
			return
		}
		buildDir = dir
		hostBin, ctlBin = filepath.Join(dir, "oikade-host"), filepath.Join(dir, "oikade")
		homeBin = filepath.Join(dir, "home")
		repo, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			buildErr = err
			return
		}
		// Fault points are in these binaries alone: they compile to nothing in a normal build.
		args := buildArgs()
		if buildErr = run(repo, nil, append(args, "-o", hostBin, "./cmd/oikade-host")...); buildErr != nil {
			return
		}
		if buildErr = run(repo, nil, append(args, "-o", ctlBin, "./cmd/oikade")...); buildErr != nil {
			return
		}
		module := filepath.Join(dir, "module")
		if buildErr = writeModule(repo, module); buildErr != nil {
			return
		}
		buildErr = run(module, []string{"GOFLAGS=-mod=mod", "GOPROXY=off"}, append(args, "-o", homeBin, ".")...)
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

// buildArgs starts a go build of the host, the CLI or the home: with fault points, the race detector
// when this test has it, and coverage when make cover-binaries asks for it.
func buildArgs(extra ...string) []string {
	args := append([]string{"build", "-tags", "faultpoints"}, extra...)
	if childrace.Enabled {
		args = append(args, "-race")
	}
	// "." is the package in the directory go build runs in: the root package oikade for the host and
	// the CLI, already in the pattern, and the home's main package for a home, which isn't. A binary
	// whose main package isn't measured writes no coverage at all.
	if os.Getenv("OIKADE_COVER") != "" {
		args = append(args, "-cover", "-coverpkg=oikade.dev/...,.")
	}
	return args
}

func run(dir string, env []string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

// writeModule makes a module from the fixture: this module's dependencies, and this repo as one of
// them. Its path is unrelated to this repo's, so it can't import anything internal.
func writeModule(repo, module string) error {
	if err := os.MkdirAll(module, 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(repo, "go.mod"))
	if err != nil {
		return err
	}
	mod := regexp.MustCompile(`(?m)^module .*$`).ReplaceAllString(string(raw), "module example.com/home")
	mod += "\nrequire oikade.dev v0.0.0\n"
	mod += "\nreplace oikade.dev => " + repo + "\n"
	if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte(mod), 0o600); err != nil {
		return err
	}
	for from, to := range map[string]string{"go.sum": "go.sum", "test/fixtures/home/main.go": "main.go"} {
		raw, err := os.ReadFile(filepath.Join(repo, from))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(module, to), raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// line is a line of the host's log, or a process's.
type line map[string]any

func (l line) msg() string { s, _ := l["msg"].(string); return s }

func (l line) is(msg string, fields ...any) bool {
	if l.msg() != msg {
		return false
	}
	for i := 0; i+1 < len(fields); i += 2 {
		// The simulator logs a set's values together, so a value written is one of them.
		if msg == wrote && fields[i] == "value" {
			values, _ := l["values"].(map[string]any)
			if !slices.ContainsFunc(slices.Collect(maps.Values(values)), func(v any) bool { return v == fields[i+1] }) {
				return false
			}
			continue
		}
		if l[fields[i].(string)] != fields[i+1] {
			return false
		}
	}
	return true
}

// rig is a running host.
type rig struct {
	t   *testing.T
	dir string
	// env is added to the host's environment, which its process inherits.
	env   []string
	cmd   *exec.Cmd
	stdin io.WriteCloser
	exit  chan error

	mu    sync.Mutex
	lines []line
	grew  chan struct{}
	seen  int
	probe bool
}

func start(t *testing.T, args ...string) *rig {
	t.Helper()
	r := prepare(t)
	r.launch(args...)
	r.waitFor(func(l line) bool { return l.is(attached) })
	return r
}

// prepare makes a rig with a data directory and no host yet, so a test can set it up first.
func prepare(t *testing.T) *rig {
	t.Helper()
	build(t)
	dir, err := os.MkdirTemp("", "oik") //nolint:usetesting // a Unix socket's path has to fit in about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &rig{t: t, dir: dir, grew: make(chan struct{})}
}

// launch starts a host with the fixture's home and simulated devices.
func (r *rig) launch(args ...string) {
	t := r.t
	t.Helper()
	r.launchWithout(append([]string{"--home", homeBin, "--simulate", devicesFile(t)}, args...)...)
}

func devicesFile(t *testing.T) string {
	t.Helper()
	devices, err := filepath.Abs(filepath.Join("testdata", "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	return devices
}

// launchWithout starts a host with only these flags. A deploy settles in settle rather than the 5 s
// default unless they say otherwise: the last of a flag given twice wins.
func (r *rig) launchWithout(args ...string) {
	t := r.t
	t.Helper()
	r.exit = make(chan error, 1)
	r.probe = false
	base := make([]string, 0, 6+len(args))
	// At debug for the Changed capability lines, which say a change has reached the host.
	base = append(base, "--data-dir", r.dir, "--metrics-addr=127.0.0.1:0", "--matter-port=0", "--log-level=debug", settle)
	cmd := exec.Command(hostBin, append(base, args...)...)
	cmd.Env = append(os.Environ(), r.env...)
	r.cmd = cmd
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if r.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exit := r.exit
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exit:
			exit <- err
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		r.read(stdout)
	}()
	go func() {
		<-reading
		exit <- cmd.Wait()
	}()
}

func (r *rig) read(out io.Reader) {
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for lines.Scan() {
		var l line
		if json.Unmarshal(lines.Bytes(), &l) != nil {
			l = line{"msg": "unparsed", "text": lines.Text()}
		}
		r.mu.Lock()
		r.lines = append(r.lines, l)
		close(r.grew)
		r.grew = make(chan struct{})
		r.mu.Unlock()
	}
}

// waitFor returns once a line matches, after the last one a wait matched.
func (r *rig) waitFor(match func(line) bool) {
	r.t.Helper()
	timeout := time.After(waitLimit)
	for {
		r.mu.Lock()
		for ; r.seen < len(r.lines); r.seen++ {
			if l := r.lines[r.seen]; match(l) {
				r.seen++
				r.mu.Unlock()
				return
			}
		}
		grew := r.grew
		r.mu.Unlock()
		select {
		case <-grew:
		case <-timeout:
			r.t.Fatalf("no matching log line in %s. The log:\n%s", waitLimit, r.dump())
		}
	}
}

func (r *rig) dump() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, l := range r.lines {
		raw, _ := json.Marshal(l)
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// count returns how many lines so far match.
func (r *rig) count(msg string, fields ...any) int { return r.countFrom(0, msg, fields...) }

// mark returns where the log has got to, for countFrom.
func (r *rig) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.lines)
}

// countFrom returns how many lines so far match, from the one mark returned on.
func (r *rig) countFrom(from int, msg string, fields ...any) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.lines[from:] {
		if l.is(msg, fields...) {
			n++
		}
	}
	return n
}

// change changes a simulated device, and waits for the host to have it.
func (r *rig) change(device, capability string, value any) {
	r.t.Helper()
	raw, err := json.Marshal(map[string]any{"device": device, "capability": capability, "value": value})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.stdin.Write(append(raw, '\n')); err != nil {
		r.t.Fatal(err)
	}
	r.waitFor(func(l line) bool {
		return l.is("Changed capability", "device", simRef(device), "capability", capability)
	})
}

// sync returns once your process has answered a change, twice over. A write it started before the
// first answer has reached the host by the second, so a test can then count writes.
func (r *rig) sync() {
	r.t.Helper()
	for range 2 {
		r.probe = !r.probe
		before := r.count(wrote, "device", "hardware/simulator/probe-out")
		r.send("probe", "open", r.probe)
		timeout := time.After(waitLimit)
		for r.count(wrote, "device", "hardware/simulator/probe-out") == before {
			r.mu.Lock()
			grew := r.grew
			r.mu.Unlock()
			if r.count(wrote, "device", "hardware/simulator/probe-out") != before {
				break
			}
			select {
			case <-grew:
			case <-timeout:
				r.t.Fatalf("the process never answered. The log:\n%s", r.dump())
			}
		}
	}
}

func (r *rig) send(device, capability string, value any) {
	r.t.Helper()
	raw, _ := json.Marshal(map[string]any{"device": device, "capability": capability, "value": value})
	if _, err := r.stdin.Write(append(raw, '\n')); err != nil {
		r.t.Fatal(err)
	}
}

// awaitCount waits for this many matching lines, wherever they are in the log.
func (r *rig) awaitCount(want int, msg string, fields ...any) {
	r.t.Helper()
	timeout := time.After(waitLimit)
	for {
		r.mu.Lock()
		grew := r.grew
		r.mu.Unlock()
		if r.count(msg, fields...) >= want {
			return
		}
		select {
		case <-grew:
		case <-timeout:
			r.t.Fatalf("waited for %d of %q. The log:\n%s", want, msg, r.dump())
		}
	}
}

func (r *rig) wrote(device string, value any) {
	r.t.Helper()
	r.waitFor(func(l line) bool { return l.is(wrote, "device", simRef(device), "value", value) })
}

// hasWritten waits for a write wherever it is in the log: a flow's next line can be logged before
// the write it follows, and waitFor skips what it has passed.
func (r *rig) hasWritten(device string, value any) {
	r.t.Helper()
	r.awaitCount(1, wrote, "device", simRef(device), "value", value)
}

// simRef is a simulated device's ref, by its ID in the simulator, which change and send take.
func simRef(id string) string { return "hardware/simulator/" + id }

// pid returns the process the last started line names.
func (r *rig) pid() int {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range slices.Backward(r.lines) {
		if l := v; l.is(started) {
			if pid, ok := l["pid"].(float64); ok {
				return int(pid)
			}
		}
	}
	r.t.Fatal("no process has started")
	return 0
}

// kill kills your process, and waits for the next one to start and connect.
func (r *rig) kill() {
	r.t.Helper()
	old := r.pid()
	if err := syscall.Kill(old, syscall.SIGKILL); err != nil {
		r.t.Fatal(err)
	}
	r.restarted(old)
}

func (r *rig) restarted(old int) {
	r.t.Helper()
	r.waitFor(func(l line) bool {
		pid, _ := l["pid"].(float64)
		return l.is(started) && pid != 0 && int(pid) != old
	})
	// The host can log what the new process did, such as its loaded rules, before it logs the
	// connection, so those lines stay for the next wait.
	r.mu.Lock()
	after := r.seen
	r.mu.Unlock()
	r.waitFor(func(l line) bool { return l.is(attached) })
	r.mu.Lock()
	r.seen = after
	r.mu.Unlock()
}

func (r *rig) hostRunning() {
	r.t.Helper()
	select {
	case err := <-r.exit:
		r.exit <- err
		r.t.Fatalf("the host stopped: %v\n%s", err, r.dump())
	default:
	}
}

func TestHomeReactsAndWritesThroughTheHost(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	r.change("bathroom-sensor", "humidity", 80)
	r.wrote("fan", true)
	r.change("bathroom-sensor", "humidity", 50)
	r.wrote("fan", false)
}

// Someone sitting down changes two decisions, the reading lamp's on and its brightness, in one look,
// and they reach the lamp as one set, as does getting up.
func TestTwoDecisionsOnOneDeviceReachItAsOneSet(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	lamp := simRef("reading-lamp")
	// A case still saving looks again once it's saved, and its decision goes as a set of its own, as
	// at first, while your process saves each case's first look. A case saves its start before it
	// claims, so once the lamp has been on at 40, one inactive in status has saved its end.
	r.change("reading-chair", "occupied", true)
	r.awaitCount(1, wrote, "device", lamp, "value", true)
	r.awaitCount(1, wrote, "device", lamp, "value", 40.0)
	r.change("reading-chair", "occupied", false)
	r.awaitCount(1, wrote, "device", lamp, "value", false)
	r.awaitCount(1, wrote, "device", lamp, "value", 100.0)
	r.until("the reading lamp's cases to save their end", func() bool {
		ended := 0
		for _, rule := range r.status().Rules {
			if rule.Device == "simulator/reading-lamp" && rule.Case == "reading" && rule.Active != nil && !*rule.Active {
				ended++
			}
		}
		return ended == 2
	})
	r.sync()

	sets := func(from int, values ...any) int {
		return r.countFrom(from, wrote, append([]any{"device", lamp}, values...)...)
	}
	from := r.mark()
	r.change("reading-chair", "occupied", true)
	r.wrote("reading-lamp", 40.0)
	r.sync()
	n, both := sets(from), sets(from, "value", true, "value", 40.0)
	if n != 1 || both != 1 {
		t.Fatalf("%d sets to the lamp, %d of them on at 40, want one. The log:\n%s", n, both, r.dump())
	}
	from = r.mark()
	r.change("reading-chair", "occupied", false)
	r.wrote("reading-lamp", 100.0)
	r.sync()
	n, both = sets(from), sets(from, "value", false, "value", 100.0)
	if n != 1 || both != 1 {
		t.Fatalf("%d sets to the lamp, %d of them off at 100, want one. The log:\n%s", n, both, r.dump())
	}
}

func TestKilledProcessLeavesTheHostAndRepeatsNothing(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	r.change("bathroom-sensor", "humidity", 80)
	r.wrote("fan", true)
	r.sync()

	// The hold is active, so a new process has nothing to do.
	r.kill()
	r.sync()
	r.hostRunning()
	if n := r.count(wrote, "device", "hardware/simulator/fan", "value", true); n != 1 {
		t.Fatalf("fan was started %d times, want 1\n%s", n, r.dump())
	}

	// The hold's condition ends with no process running, so the next one ends it, once. The host
	// keeps taking changes meanwhile.
	old := r.pid()
	if err := syscall.Kill(old, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	r.waitFor(func(l line) bool { return l.is("Restarting automations process") })
	r.change("bathroom-sensor", "humidity", 40)
	r.hostRunning()
	r.restarted(old)
	r.wrote("fan", false)
	r.sync()
	if n := r.count(wrote, "device", "hardware/simulator/fan", "value", false); n != 1 {
		t.Fatalf("fan was stopped %d times, want 1\n%s", n, r.dump())
	}
}

// The kill lands as soon as the host reports the write, so it falls anywhere around the point
// where the hold's state is saved. Whichever side it lands on, the latch must hold.
func TestLatchedSafetyHoldSurvivesAKillMidWay(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	r.send("leak-sensor", "open", true)
	r.wrote("valve", false)
	r.kill()
	r.sync()

	// The leak has stopped, and the hold is latched, so nothing changes.
	r.change("leak-sensor", "open", false)
	r.sync()
	r.kill()
	r.sync()
	if n := r.count(wrote, "device", "hardware/simulator/valve", "value", true); n != 0 {
		t.Fatalf("valve reopened while latched\n%s", r.dump())
	}
	if n := r.count(wrote, "device", "hardware/simulator/valve", "value", false); n != 1 {
		t.Fatalf("valve was closed %d times, want 1\n%s", n, r.dump())
	}

	// Only a release ends it. The siren has no arbiter, so its end proves the latch itself came back
	// from the host: a hold that forgot it would have nothing to end.
	if n := r.count(wrote, "device", "hardware/simulator/siren", "value", false); n != 0 {
		t.Fatalf("siren stopped while latched\n%s", r.dump())
	}
	r.change("reset", "open", true)
	r.wrote("valve", true)
	// Your process ends the hold in its own time after the release, which sync doesn't wait for, and
	// it can land either side of the host's write to the valve.
	r.awaitCount(1, wrote, "device", "hardware/simulator/siren", "value", false)
	r.sync()
	if n := r.count(wrote, "device", "hardware/simulator/siren", "value", false); n != 1 {
		t.Fatalf("siren was stopped %d times, want 1\n%s", n, r.dump())
	}
}

// Decisions keep their lingers and latches across a kill: the entry light's motion, the pool pump's
// frost run and the garage heater's overheat.
func TestDecisionsKeepTheirLingersAndLatchesAcrossAKill(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	r.change("entry-sensor", "occupied", true)
	r.wrote("entry-light", true)
	r.change("pool-water", "temperature", 2)
	r.wrote("pool-pump", true)
	r.change("garage-sensor", "temperature", 45)
	r.wrote("garage-heater", false)
	r.change("entry-sensor", "occupied", false)
	r.change("pool-water", "temperature", 10)
	r.change("garage-sensor", "temperature", 20)
	r.sync()
	r.kill()
	r.sync()

	// The light lingers, the pump lingers and the heater stays latched off.
	for _, w := range []struct {
		device string
		value  bool
	}{{"entry-light", false}, {"pool-pump", false}, {"garage-heater", true}} {
		if n := r.count(wrote, "device", w.device, "value", w.value); n != 0 {
			t.Errorf("%s was written %v %d times\n%s", w.device, w.value, n, r.dump())
		}
	}
	// The heater's decision has no override line, so a tap on it is written back.
	r.change("garage-heater", "on", true)
	r.awaitCount(2, wrote, "device", "hardware/simulator/garage-heater", "value", false)
	r.sync()
	r.change("garage-door", "open", true)
	r.sync()
	if c := onOf(t, r.status("hardware/simulator/garage-heater"), "simulator/garage-heater"); c.Value != true {
		t.Fatalf("the door didn't end the latch: %+v\n%s", c, r.dump())
	}
}

func TestFrozenProcessIsKilledAfterTenSeconds(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	old := r.pid()
	froze := time.Now()
	if err := syscall.Kill(old, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	r.waitFor(func(l line) bool { return l.is("Killing automations process; it stopped answering") })
	if took := time.Since(froze); took < 8*time.Second || took > 15*time.Second {
		t.Fatalf("killed after %s, want about 10s", took)
	}
	r.restarted(old)
	r.sync()
}

func TestStuckConditionCannotStopTheHost(t *testing.T) {
	t.Parallel()
	r := start(t, "--heartbeat-timeout=3s")
	r.sync()
	old := r.pid()
	r.change("trap", "open", true)

	// With the condition spinning, the host still takes changes and refuses a second process.
	r.change("bathroom-sensor", "humidity", 45)
	raw, err := net.Dial("unix", filepath.Join(r.dir, "host.sock"))
	if err != nil {
		t.Fatal(err)
	}
	conn := wire.NewConn(raw)
	defer func() { _ = conn.Close() }()
	hello := wire.Message{Type: wire.TypeHello, Version: wire.Version, Role: wire.RoleAutomations}
	if err := conn.Write(hello); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.Read(); err != nil || m.Type != wire.TypeRejected {
		t.Fatalf("got %+v, %v", m, err)
	}
	r.hostRunning()

	r.waitFor(func(l line) bool { return l.is("Killing automations process; it stopped answering") })
	r.change("trap", "open", false)
	r.restarted(old)
	r.sync()
}

func TestSecondProcessCannotConnect(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	out, err := second(r)
	if err == nil || !strings.Contains(out, "already connected") {
		t.Fatalf("got %v: %s", err, out)
	}
	r.sync()
	if n := r.count(started); n != 1 {
		t.Fatalf("%d processes started, want 1", n)
	}
}

// second runs another copy of the home against the host, as if started by hand.
func second(r *rig) (string, error) {
	ctx, cancel := context.WithTimeout(r.t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, homeBin, "automations")
	cmd.Env = append(os.Environ(), "OIKADE_SOCKET="+filepath.Join(r.dir, "host.sock"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestProcessStopsWhenTheHostDies(t *testing.T) {
	t.Parallel()
	r := start(t)
	r.sync()
	pid := r.pid()
	if err := r.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	r.gone(fmt.Sprintf("process %d to stop", pid), pid)
}

func TestHomeRefusesToRunWithoutTheHost(t *testing.T) {
	t.Parallel()
	build(t)
	cmd := exec.Command(homeBin)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "oikade-host") {
		t.Fatalf("got %v: %s", err, out)
	}
}

// binFor is the binary a command belongs to: oikade-host trusts a client on the host's machine, and
// oikade does everything else.
func binFor(args []string) string {
	if len(args) > 0 && args[0] == "add" {
		return hostBin
	}
	return ctlBin
}
