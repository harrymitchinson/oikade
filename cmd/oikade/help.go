package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/host/api"
)

// std is where every command prints, and exit how it ends: os.Stdout, os.Stderr and os.Exit, except
// in tests.
var (
	std  = struct{ out, err *cli.Printer }{cli.NewPrinter(os.Stdout), cli.NewPrinter(os.Stderr)}
	exit = os.Exit
)

// group is commands that go together in oikade help.
type group struct {
	title    string
	commands []cli.Command
}

// targetValues name the values of the flags every command that talks to a host takes.
var targetValues = map[string]string{flagDataDir: "DIR", flagContext: "NAME"}

// groups are oikade's commands, by what you're doing.
var groups = []group{
	{"Write your home", []cli.Command{
		{
			Name:    "oikade init",
			Summary: "Start a home: a Go module that builds against Oikade.",
			Usage:   []string{"oikade init [DIR] [--module-path PATH] [--source DIR]"},
			Hide:    []string{"module"},
			About: "DIR is the directory to start it in, the current one by default, which mustn't hold a home " +
				"already. Its .gitignore lists .env, where your values go, and its workflow writes .env from the " +
				"secret OIKADE_ENV.",
			Example: []string{"oikade init my-home"},
		},
		{
			Name:    "oikade check",
			Summary: "Find what's wrong with your home, as a deploy would.",
			Usage:   []string{"oikade check [--module DIR] [--env-file FILE]"},
			About: "It runs the compiler, then the source checks, then the checks your home's binary makes of " +
				"itself, which are the ones a deploy makes, with your values from the .env beside your go.mod " +
				"and the environment, which wins. A value your code uses that neither has is only a warning, so " +
				"a pull request passes without them.",
			Example: []string{"oikade check"},
		},
		{
			Name:    "oikade test",
			Summary: "Run your home's tests.",
			Usage:   []string{"oikade test [--module DIR] [PACKAGES...]"},
			About:   "PACKAGES are go test's, ./... by default, and anything after them is go test's too.",
			Example: []string{"oikade test ./... -run TestNight"},
		},
		{
			Name:    "oikade dev",
			Summary: "Run your home against simulated devices.",
			Usage:   []string{"oikade dev [--module DIR] [--env-file FILE]"},
			About: "Your code gets your values, from the .env beside your go.mod and the environment, which " +
				"wins, as it gets them on the host.",
			Example: []string{"oikade dev", "oikade dev --env-file test-host.env"},
		},
		{
			Name:    "oikade replay",
			Summary: "Compare what your code would have done with what the host did.",
			Usage:   []string{"oikade replay [--module DIR] [--since DURATION] [--json]"},
			About: "It fetches the host's event log, runs your local code against it on a fake clock, and " +
				"compares. It asks the host only for its status and its log.",
			Example: []string{"oikade replay --since 24h"},
		},
		{
			Name:    "oikade types",
			Summary: "Add the devices your code doesn't have yet to devices.go.",
			Usage:   []string{"oikade types [--out FILE] [--package NAME] [--module DIR]"},
			About: "Each is named from its app's name, in its app's room, and it never changes a line " +
				"that's there, so rename, move and retype your devices in the file. Commit it: a home " +
				"builds without a host.",
			Example: []string{"oikade types --out - | less"},
		},
	}},
	{"Ship it", []cli.Command{
		{
			Name:    "oikade deploy",
			Summary: "Check and build your home, and run it on the host.",
			Usage: []string{
				"oikade deploy [--module DIR | --binary FILE] [--env-file FILE] [--allow-safety]",
				"oikade deploy [--module DIR | --binary FILE] --keep-vars [--allow-safety]",
			},
			About: "The host keeps the version it was running until the new one has stayed up, and puts it back " +
				"if it doesn't. Your values go with it, from the .env beside your go.mod and the environment, " +
				"which wins, and replace the host's: one your code uses that neither has stops the deploy. " +
				"From somewhere without them, such as CI or a clean clone, --keep-vars sends none, and the host " +
				"keeps its own and refuses a version that uses one they lack. " +
				"A deploy that would end a Safety rule's claims needs --allow-safety.",
			Example: []string{"oikade deploy --module ~/my-home", "oikade deploy --keep-vars"},
			Hide:    []string{"allow-safety-removal"},
		},
		{
			Name:    "oikade rollback",
			Summary: "Go back to the version the host ran before this one.",
			Usage:   []string{"oikade rollback [--env-file FILE] [--allow-safety]"},
			About: "It keeps the host's values, and refuses a version that uses one they lack, unless " +
				"--env-file gives it values of your own. A rollback that would end a Safety rule's claims " +
				"needs --allow-safety.",
			Example: []string{"oikade rollback"},
			Hide:    []string{"allow-safety-removal"},
		},
	}},
	{"Ask your home", []cli.Command{
		{
			Name:    "oikade list",
			Summary: "What's on record, and how is each set up?",
			Usage:   []string{"oikade list KIND [--wide] [--all] [--json]"},
			About: "KIND is devices, rules, signals, plugins, clients or contexts, singular or plural. devices are each " +
				"device's record: its room, whether it's paired, forgotten, hidden from Matter or not in your " +
				"code, what it is, and its plugin, with its hardware and Matter endpoint under --wide, and the forgotten " +
				"ones under --all. signals are each signal's value and why. contexts " +
				"are the hosts this machine has logged in to, with the current one marked. --json prints an array, each " +
				"with its ref. oikade status says what each is doing now.",
			Example: []string{"oikade list devices --wide", "oikade list clients"},
		},
		{
			Name:    "oikade status",
			Summary: "What's your home doing now, and what's wrong?",
			Usage:   []string{"oikade status [REF...] [--check] [--wide] [--json]"},
			About: "With no REF, it shows your home's version, what's left to set up, each device's values and the " +
				"rules. REF shows one thing in full: a device, by its hardware (hardware/toshibaac/5f1c0c2e), with why " +
				"each value is what it is and its last 10 events, a capability (hardware/toshibaac/5f1c0c2e/on), a room's " +
				"devices (room/hall), " +
				"a case or a flow (flow/morning), a signal's value, why, and when its Delay or Linger ends " +
				"(signal/anyone-home), whether a look or a scene applies and the scenes it's in (scene/film), a plugin " +
				"and its devices (plugin/overkiz), or matter, the Matter bridge. A value a scene sets says where it's " +
				"from: from scene/warm-lounge, in scene/film. " +
				"--check exits 1 if something a command fixes is wrong: no home deployed, the Matter bridge down, a plugin " +
				"with a problem or that needs setup, a device with a problem or whose plugin isn't " +
				"imported, or automations down. A device that's only offline counts if you name it or its room.",
			Example: []string{"oikade status hardware/toshibaac/5f1c0c2e", "oikade status --check room/hall"},
		},
		{
			Name:    "oikade history",
			Summary: "What did your home do, and why?",
			Usage:   []string{"oikade history [REF...] [--since WHEN] [--until WHEN] [--json]"},
			About: "REF narrows it to a device, by its hardware (hardware/hue/0x2), a capability " +
				"(hardware/hue/0x2/on), a room (room/hall), a case or a flow (flow/morning), a signal's changes " +
				"(signal/anyone-home), a scene's (scene/film), a plugin (plugin/overkiz) or " +
				"matter, the Matter bridge. A write says who made it: a rule, matter for a controller, or command for " +
				"oikade set. WHEN is how long ago (24h, 90m, 3d), a time of day (03:00, the last one), or a date and time " +
				"(\"2026-11-18 03:00\"). The host keeps 14 days, unless its --event-log-age says otherwise.",
			Example: []string{
				"oikade history hardware/hue/0x2 --since 03:00", "oikade history flow/morning room/hall --since 3d",
			},
		},
		{
			Name:    "oikade tail",
			Summary: "What's your home doing, as it happens?",
			Usage:   []string{"oikade tail [REF...] [--since WHEN] [--json]"},
			About: "REF narrows it, as oikade history's does. With --since it prints the history from then first: how " +
				"long ago (10m), a time of day (03:00) or a date and time.",
			Example: []string{"oikade tail hardware/hue/0x2 --since 10m"},
		},
	}},
	{"Drive it", []cli.Command{
		{
			Name:    "oikade set",
			Summary: "Set a capability as a person would.",
			Usage:   []string{"oikade set hardware/PLUGIN/ID/CAPABILITY VALUE [--json]"},
			About: "A capability's set says what it is afterwards, and fails, naming the rule or limit that holds " +
				"it, if that isn't VALUE. One whose device hasn't answered yet isn't a failure: the write was sent. " +
				"Your values, such as a plugin's password, are in .env, which oikade deploy sends.",
			Example: []string{
				"oikade set hardware/toshibaac/5f1c0c2e/setpoint 19.5", "oikade set hardware/hue/0x2/on true",
			},
		},
		{
			Name:    "oikade pause",
			Summary: "Pause a rule, so it lets go of what it holds until you resume it.",
			Usage:   []string{"oikade pause REF [--allow-safety] [--json]"},
			About: "REF is a case's, case/PLUGIN/ID/CAPABILITY/CASE, a flow's, flow/FLOW, or a look's or a scene's, " +
				"scene/SCENE, as oikade status names them. A look or a scene stops in every scene it's in. A Safety " +
				"rule, or a scene in the scene list's Safety, needs --allow-safety.",
			Example: []string{"oikade pause case/ewelink/1000a1b2c3/on/occupied"},
		},
		{
			Name:    "oikade resume",
			Summary: "Resume a rule you paused.",
			Usage:   []string{"oikade resume REF [--json]"},
			About:   "REF is a case's, case/PLUGIN/ID/CAPABILITY/CASE, a flow's, flow/FLOW, or a scene's, scene/SCENE.",
			Example: []string{"oikade resume flow/morning"},
			// pause's alone, which shares resume's flag set.
			Hide: []string{"allow-safety"},
		},
	}},
	{"Pair and clean up", []cli.Command{
		{
			Name:    "oikade setup",
			Summary: "Give a plugin what it needs, such as a sign-in, on the host.",
			Usage:   []string{"oikade setup PLUGIN [--json]"},
			Example: []string{"oikade setup overkiz"},
		},
		{
			Name:    "oikade pair",
			Summary: "Open the Matter bridge's window to pair a controller.",
			Usage:   []string{"oikade pair matter [--for DURATION] [--json]"},
			About: "It prints the codes to pair with, and the QR code on a terminal. oikade status matter says " +
				"what the bridge is doing, and who's paired.",
			Example: []string{"oikade pair matter --for 10m"},
		},
		{
			Name:    "oikade forget",
			Summary: "Forget devices a plugin reports, or every device of a plugin.",
			Usage: []string{
				"oikade forget hardware/PLUGIN/ID... [--allow-safety] [--json]",
				"oikade forget --plugin NAME [--allow-safety] [--json]",
			},
			About: "It ends their claims and takes them off the Matter bridge, and says what becomes of them: a " +
				"plugin's device stays forgotten while the plugin lists it, and comes back if it leaves the list and " +
				"returns, as a device re-paired in its app does. A forgotten device keeps its Matter endpoint, so " +
				"hardware that comes back is the same device. A device your home's code declares is refused: delete " +
				"its declaration and deploy first. Clients are removed, with oikade remove.",
			Example: []string{"oikade forget hardware/hue/0x7", "oikade forget --plugin zigbee2mqtt"},
		},
		{
			Name:    "oikade remove",
			Summary: "Remove clients from the host, or contexts from this machine.",
			Usage:   []string{"oikade remove client/NAME... [--json]", "oikade remove context/NAME... [--json]"},
			About: "It checks every one is there before it removes any. A client's token stops working at once, and " +
				"a client waiting for its login has its code cancelled. A context goes from this machine alone, and " +
				"its client stays on the host. Devices are forgotten, with oikade forget.",
			Example: []string{
				"oikade remove client/old-laptop", "oikade remove client/ci client/spare-laptop", "oikade remove context/lab",
			},
		},
	}},
	{"Host access", []cli.Command{
		{
			Name:    "oikade login",
			Summary: "Trust a host's network API, and use it from now on.",
			Usage:   []string{"oikade login ADDRESS --pin PIN [--code CODE] [--context NAME]"},
			About:   "oikade-host add client/NAME, on the host's machine, prints the line to run.",
			Example: []string{"oikade login pi.home:8443 --pin sha256:9f2c… --code k7Qx…"},
		},
		{
			Name:    "oikade use",
			Summary: "Use a context you logged in to from now on.",
			Usage:   []string{"oikade use context/NAME [--json]"},
			About: "Commands go to its host when they're given no --context or --data-dir. oikade list contexts " +
				"names them, with the current one marked, and oikade remove context/NAME removes one.",
			Example: []string{"oikade use context/lab"},
		},
		{
			Name:    "oikade backup",
			Summary: "Back up the host's store, on the host, and print where it went.",
			Usage:   []string{"oikade backup"},
		},
		{
			Name:    "oikade version",
			Summary: "Print this oikade's version, and its host's when one answers.",
			About: "It asks the host a command would reach, the current context's or this machine's, or the one " +
				"--context or --data-dir names, and waits 3 s at most.",
			Usage: []string{"oikade version"},
		},
	}},
}

// runners are what runs each command, by its word.
func runners() map[string]func(ctx context.Context, args []string) error {
	return map[string]func(ctx context.Context, args []string) error{
		"init": runInit, "check": runCheck, "test": runTest, "dev": runDev, "replay": runReplay, "types": runTypes,
		"deploy": runDeploy, "rollback": runRollback,
		verbList: runList, "status": runStatus, "history": runHistory, "tail": runTail, "set": runSet,
		"pause":  func(ctx context.Context, args []string) error { return runPause(ctx, args, true) },
		"resume": func(ctx context.Context, args []string) error { return runPause(ctx, args, false) },
		"forget": runForget, verbRemove: runRemove, "setup": runSetup, "pair": runPair,
		"login": runLogin, verbUse: runUse, "backup": runBackup, "version": runVersion,
	}
}

// hostWait is how long oikade version waits for a host to say its version.
const hostWait = 3 * time.Second

func runVersion(ctx context.Context, args []string) error {
	fs := newFlags("version")
	target := addTarget(fs)
	if extra := cli.Parse(fs, args); len(extra) > 0 {
		return cli.UsageErrorf("oikade version takes no %q", extra[0])
	}
	std.out.Println("oikade " + cli.Version(version))
	raw, name := target.resolve()
	if f, ok := raw.(failing); ok { // A context that isn't there, say.
		return f.err
	}
	if name != thisMachine {
		std.err.Printf("Asking %s for its version\n", name)
	}
	ctx, cancel := context.WithTimeout(ctx, hostWait)
	defer cancel()
	info, err := api.Call(ctx, target.transport(), api.Request{Type: api.TypeInfo})
	if err == nil && info.Error != "" {
		err = errors.New(info.Error)
	}
	if err != nil {
		why := err.Error()
		if e, ok := errors.AsType[*cli.Error](err); ok {
			why = e.Message
		}
		std.err.Println(std.err.Dim("Couldn't ask the host for its version: " + why))
		return nil
	}
	std.out.Println(hostVersionLine(info, name))
	return nil
}

// hostVersionLine is a host's version, where it is and what it runs on:
// "oikade-host v0.2.0 on this machine, linux/arm64".
func hostVersionLine(info api.Response, name string) string {
	where := "on this machine"
	if name != thisMachine {
		where = "at " + name
	}
	if info.HostVersion == "" {
		return fmt.Sprintf("oikade-host %s, %s/%s, too old to say its version", where, info.GOOS, info.GOARCH)
	}
	return fmt.Sprintf("oikade-host %s %s, %s/%s", info.HostVersion, where, info.GOOS, info.GOARCH)
}

// overviewAfter is what oikade help says after its commands.
var overviewAfter = []string{
	"oikade help COMMAND, or oikade COMMAND --help, says more of one, and oikade help KIND, such as oikade " +
		"help device, lists the commands that take one: " + orList(kindWords()) + ".",
	"Every command that talks to a host takes --data-dir DIR, for the host on this machine, and --context " +
		"NAME, which reaches a host you logged in to over its network API. Without either, a command uses the " +
		"current context, which oikade login and oikade use set, or the host on this machine. OIKADE_TOKEN is " +
		"the token of a context saved without one. Every command takes --debug, or OIKADE_DEBUG=1, to show an error in full.",
}

// find is the command named word, as in oikade help deploy.
func find(word string) (cli.Command, bool) {
	for _, g := range groups {
		for _, c := range g.commands {
			if c.Word() == word {
				return c, true
			}
		}
	}
	return cli.Command{}, false
}

// words are every command's, for a slip's suggestion.
func words() []string {
	var all []string
	for _, g := range groups {
		for _, c := range g.commands {
			all = append(all, c.Word())
		}
	}
	return append(all, "help")
}

func printHelp(p *cli.Printer) {
	cliGroups := make([]cli.Group, len(groups))
	for i, g := range groups {
		cliGroups[i].Title = g.title
		cliGroups[i].Commands = append(cliGroups[i].Commands, g.commands...)
	}
	p.Overview("oikade", "oikade COMMAND [ARGUMENTS] [FLAGS]", cliGroups, overviewAfter...)
}

// newFlags is the flag set of the command named word, whose -h prints its help and whose bad flags
// print its usage.
func newFlags(word string) *flag.FlagSet {
	fs := flag.NewFlagSet(word, flag.ExitOnError)
	c, ok := find(word)
	if !ok {
		panic(fmt.Sprintf("no help for oikade %s", word))
	}
	c.Values = targetValues
	cli.HelpFlags(fs, c, std.out, std.err, exit)
	return fs
}

// instead names the command to use for a word from another tool, or from before, that oikade has
// no command for, or none that does that any more.
var instead = map[string]string{
	"devices": "oikade list devices lists them, and oikade forget hardware/PLUGIN/ID forgets one",
	"client":  "oikade list clients lists them, and oikade remove client/NAME removes one",
	"revoke":  "oikade remove client/NAME removes a client, and its token stops working",
	"rm":      "oikade remove client/NAME removes a client, and oikade forget hardware/PLUGIN/ID forgets a device",
	"delete":  "oikade remove client/NAME removes a client, and oikade forget hardware/PLUGIN/ID forgets a device",
	"add":     "oikade-host add client/NAME, on the host's machine, adds a client",
	"context": "oikade list contexts lists them, oikade use context/NAME picks one, and oikade remove context/NAME " +
		"removes one",
	"logout": "oikade remove context/NAME removes a context from this machine, and oikade remove client/NAME a " +
		"client from the host",
	"secret":  valuesHint,
	"secrets": valuesHint,
	"matter":  "oikade status matter shows the Matter bridge, and oikade pair matter opens its window to pair one",
	"open":    "oikade pair matter opens the Matter bridge's window to pair a controller",
	"logs":    "oikade history shows what your home did, and oikade tail follows it",
	"events":  "oikade history shows what your home did, and oikade tail follows it",
	"ls":      "oikade list KIND lists " + orList(listKinds),
	"get":     "oikade status REF shows what something is doing now, and oikade list KIND what's on record",
	"show":    "oikade status REF shows what something is doing now, and oikade list KIND what's on record",
}

// valuesHint is the hint for anything that names a secret, which is one of your values.
const valuesHint = "your values, passwords included, go in .env beside go.mod: your code reads each with " +
	"oikade.Var, and oikade deploy sends them"

// unknown says there's no command word, and names the one to use, or the one it's likely a slip for.
func unknown(word string) error {
	if use, ok := instead[word]; ok {
		return cli.UsageErrorf("oikade has no %s command", word).WithHint("%s", use)
	}
	hint := "oikade help lists them"
	if slip := cli.Closest(word, words()); slip != "" {
		hint = fmt.Sprintf("did you mean %s? %s", slip, hint)
	}
	return cli.UsageErrorf("unknown command %s", word).WithHint("%s", hint)
}

// dispatch runs oikade with args, the command first, and returns the code to exit with.
func dispatch(ctx context.Context, args []string, debug bool) int {
	if len(args) == 0 {
		printHelp(std.err)
		return cli.ExitUsage
	}
	word, args := args[0], args[1:]
	switch word {
	case "--version":
		word = "version"
	case "help", "-h", "--help":
		if len(args) == 0 || args[0] == "help" {
			printHelp(std.out)
			return 0
		}
		word, args = args[0], []string{"--help"}
		if _, ok := find(word); !ok {
			if k, ok := kindNamed(word); ok {
				printKind(std.out, k)
				return 0
			}
			return std.err.Fail(unknown(word), debug)
		}
	}
	c, ok := find(word)
	if !ok {
		return std.err.Fail(unknown(word), debug)
	}
	err := runners()[word](ctx, args)
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*cli.Error](err); ok && e.Usage {
		return std.err.FailUsage(err, debug, c)
	}
	return std.err.Fail(err, debug)
}
