package main

import (
	"strings"

	"oikade.dev/internal/cli"
	"oikade.dev/internal/ident"
)

// kind is what oikade help KIND says of a kind of thing: how it's written, and the commands that
// take one. TestEveryVerbExitsAsTheGrammarSays holds each command to it.
type kind struct {
	// word is the kind as oikade help takes it, singular. Its plural works too.
	word string
	// about says how a thing of the kind is written.
	about string
	// commands are those that take one, each written as it's run, and what it does with it.
	commands []cli.Command
}

// happening is what tail does with one thing, and startAgain what resume does.
const (
	happening  = "What it does, as it happens."
	startAgain = "Start it again."
)

// kinds are what oikade help KIND knows, in the order a home has them.
var kinds = []kind{
	{"device", "A device is its hardware's ref, hardware/PLUGIN/ID, such as hardware/hue/0x2, as oikade list " +
		"devices shows it. Its line in your code names the same hardware, as hue/0x2.", []cli.Command{
		{Name: "oikade list devices", Summary: "What's on record, and how each is set up."},
		{Name: "oikade status hardware/PLUGIN/ID", Summary: "What it's doing now, why, and its last 10 events."},
		{Name: "oikade history hardware/PLUGIN/ID", Summary: "What it did, and who wrote to it."},
		{Name: "oikade tail hardware/PLUGIN/ID", Summary: happening},
		{Name: "oikade forget hardware/PLUGIN/ID", Summary: "Drop it from the host's record, and end its claims."},
	}},
	{"capability", "A capability is hardware/PLUGIN/ID/CAPABILITY, such as hardware/hue/0x2/on.", []cli.Command{
		{Name: "oikade status hardware/PLUGIN/ID/CAPABILITY", Summary: "Its value, and why it's that."},
		{Name: "oikade history hardware/PLUGIN/ID/CAPABILITY", Summary: "What it did, and who wrote to it."},
		{Name: "oikade tail hardware/PLUGIN/ID/CAPABILITY", Summary: happening},
		{
			Name:    "oikade set hardware/PLUGIN/ID/CAPABILITY VALUE",
			Summary: "Set it as a person would, through arbitration.",
		},
	}},
	{"room", "A room is room/NAME, by the name its oikade.Room gives it, and stands for the devices in it now.",
		[]cli.Command{
			{Name: "oikade status room/NAME", Summary: "What its devices are doing now."},
			{Name: "oikade history room/NAME", Summary: "What its devices did."},
			{Name: "oikade tail room/NAME", Summary: "What its devices do, as it happens."},
		}},
	{"case", "A case is case/PLUGIN/ID/CAPABILITY/CASE, a line of a decision, as oikade status names it.",
		[]cli.Command{
			{Name: "oikade list rules", Summary: "Every rule, and whether it's paused."},
			{Name: "oikade status case/PLUGIN/ID/CAPABILITY/CASE", Summary: "Whether it applies, and why not."},
			{Name: "oikade history case/PLUGIN/ID/CAPABILITY/CASE", Summary: "What it wrote, and its pauses."},
			{Name: "oikade tail case/PLUGIN/ID/CAPABILITY/CASE", Summary: happening},
			{Name: "oikade pause case/PLUGIN/ID/CAPABILITY/CASE", Summary: "Stop it, so it lets go of what it holds."},
			{Name: "oikade resume case/PLUGIN/ID/CAPABILITY/CASE", Summary: startAgain},
		}},
	{"flow", "A flow is flow/NAME.", []cli.Command{
		{Name: "oikade list rules", Summary: "Every rule, and whether it's paused."},
		{Name: "oikade status flow/NAME", Summary: "Whether it's running, and what it holds."},
		{Name: "oikade history flow/NAME", Summary: "Its runs, the writes it made, and its pauses."},
		{Name: "oikade tail flow/NAME", Summary: happening},
		{Name: "oikade pause flow/NAME", Summary: "Stop it, so it lets go of what it holds."},
		{Name: "oikade resume flow/NAME", Summary: startAgain},
	}},
	{"signal", "A signal is signal/NAME, a fact your home's code works out under a name, such as whether " +
		"anyone's home.", []cli.Command{
		{Name: "oikade list signals", Summary: "Each, with its value and why."},
		{
			Name:    "oikade status signal/NAME",
			Summary: "Its value, why, when its Delay or Linger ends, and its last 10 events.",
		},
		{Name: "oikade history signal/NAME", Summary: "When it changed."},
		{Name: "oikade tail signal/NAME", Summary: happening},
	}},
	{"scene", "A scene is scene/NAME, a look or a scene in your home's scene list, as oikade status lists them.",
		[]cli.Command{
			{Name: "oikade status scene/NAME", Summary: "Whether it applies, why, the scenes it's in, and its last 10 events."},
			{Name: "oikade history scene/NAME", Summary: "When it applied, and its pauses."},
			{Name: "oikade tail scene/NAME", Summary: happening},
			{Name: "oikade pause scene/NAME", Summary: "Stop it, in every scene it's in, so its writes let go."},
			{Name: "oikade resume scene/NAME", Summary: startAgain},
		}},
	{"plugin", "A plugin is plugin/NAME, or its name alone for setup, which takes a plugin first.", []cli.Command{
		{Name: "oikade list plugins", Summary: "Each with its problem, and whether it needs setup."},
		{Name: "oikade status plugin/NAME", Summary: "Its problem, whether it needs setup, and its devices."},
		{Name: "oikade history plugin/NAME", Summary: "Its own problems, such as a refused login."},
		{Name: "oikade tail plugin/NAME", Summary: "Its problems, as they happen."},
		{Name: "oikade setup plugin/NAME", Summary: "Give it what it needs, such as a sign-in."},
		{Name: "oikade forget --plugin NAME", Summary: "Forget every device it reported."},
	}},
	{"client", "A client is client/NAME, a machine that uses the host's network API.", []cli.Command{
		{Name: "oikade list clients", Summary: "Each with when it was added, and those waiting for their login."},
		{Name: "oikade remove client/NAME", Summary: "Remove it, so its token stops working."},
		{Name: "oikade-host add client/NAME", Summary: "Add one, on the host's machine."},
	}},
	{"context", "A context is context/NAME, a host this machine logged in to, as oikade list contexts names it. " +
		"Every command that talks to a host takes --context NAME, and uses the current context without it.",
		[]cli.Command{
			{Name: "oikade list contexts", Summary: "Each, with the current one marked."},
			{Name: "oikade login", Summary: "Trust a host's network API, and save it as a context."},
			{Name: "oikade use context/NAME", Summary: "Make it the current one, which commands use."},
			{Name: "oikade remove context/NAME", Summary: "Remove it from this machine, not its client from the host."},
		}},
	{string(ident.Matter), "matter is the Matter bridge.", []cli.Command{
		{Name: "oikade status matter", Summary: "What the bridge is doing, and who's paired."},
		{Name: "oikade history matter", Summary: "Its window, pairings, and what controllers wrote."},
		{Name: "oikade tail matter", Summary: "The same, as it happens."},
		{Name: "oikade pair matter", Summary: "Open its window to pair a controller."},
	}},
}

// kindNamed is the kind a word names, singular or plural, as in oikade help devices.
func kindNamed(word string) (kind, bool) {
	for _, k := range kinds {
		if word == k.word || word == k.word+"s" {
			return k, true
		}
	}
	return kind{}, false
}

// kindWords are the kinds oikade help takes.
func kindWords() []string {
	words := make([]string, len(kinds))
	for i, k := range kinds {
		words[i] = k.word
	}
	return words
}

// takes says whether the command word takes a ref of kind k, as its help says: list takes a kind's
// word instead, and forget a plugin's name with --plugin.
func (k kind) takes(word string) bool {
	for _, c := range k.commands {
		fields := strings.Fields(c.Name)
		if len(fields) > 2 && fields[0] == "oikade" && fields[1] == word &&
			(strings.Contains(fields[2], "/") || fields[2] == string(ident.Matter)) {
			return true
		}
	}
	return false
}

// printKind prints oikade help KIND: how a thing of the kind is written, and the commands that take it.
func printKind(p *cli.Printer, k kind) {
	p.Println(p.Wrap(k.about))
	p.Println()
	title := "Commands that take a " + k.word
	if k.word == string(ident.Matter) {
		title = "Commands that take matter"
	}
	p.Println(p.Bold(title))
	p.CommandList("oikade", k.commands)
	p.Println()
	p.Println(p.Wrap("oikade help COMMAND says more of one."))
}
