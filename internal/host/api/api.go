// Package api is the host's API: how oikade talks to a running host. It's HTTP over a
// Unix socket in the data directory, apart from the socket your process uses, with its routes in
// docs/host-api.md. A Transport reaches it, from this machine or another.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"oikade.dev/internal/devicetype"
	"oikade.dev/internal/driver"
	"oikade.dev/internal/host/wire"
	"oikade.dev/internal/ident"
	"oikade.dev/internal/registry"
)

// SocketName is the API's socket in the data directory.
const SocketName = "api.sock"

// Request types.
const (
	TypeInfo     = "info"
	TypeDeploy   = "deploy"
	TypeRollback = "rollback"
	TypeStatus   = "status"
	TypeSet      = "set"
	TypePause    = "pause"
	TypeResume   = "resume"
	TypeTail     = "tail"
	TypeEvents   = "events"
	TypeMatter   = "matter"
	// TypeMatterOpen opens the Matter bridge's commissioning window.
	TypeMatterOpen = "matterOpen"
	TypeBackup     = "backup"
	// TypeSetup runs a plugin's setup, streaming its steps, and TypeSetupReply answers one.
	TypeSetup      = "setup"
	TypeSetupReply = "setupReply"

	TypeDevices = "devices"
	// TypeForget drops devices from the record, which come back if their plugin reports them again.
	TypeForget = "forget"

	TypeClients   = "clients"
	TypeClientAdd = "clientAdd"
	// TypeClientRemove removes a client, or cancels the code of one waiting for its login.
	TypeClientRemove = "clientRemove"
	TypeLogin        = "login"
)

// ContentType is what every answer but a stream's is.
const ContentType = "application/json"

// StreamContentType is a tail's and an event log's: lines of JSON.
const StreamContentType = "application/x-ndjson"

// AllowSafetyParam is a deploy's query parameter for AllowSafety.
const AllowSafetyParam = "allowSafety"

// DeployContentType is a deploy's body: a part called DeployVarsPart, your values as a JSON object
// of names to values, then one called DeployBinaryPart, the binary. A deploy without the values'
// part keeps the host's.
const DeployContentType = "multipart/form-data"

// A deploy's parts, in the order they come.
const (
	DeployVarsPart   = "vars"
	DeployBinaryPart = "binary"
)

// Prefix starts every route, and changes if the API ever breaks.
const Prefix = "/v1"

// Route is where a request type lives. A POST's body is its Request as JSON.
type Route struct {
	Type, Method, Path string
	// Stream answers lines of JSON, not one Response.
	Stream bool
	// Public is a route the network API takes without a token.
	Public bool
}

var Routes = []Route{
	{TypeInfo, http.MethodGet, Prefix + "/info", false, false},
	{TypeDeploy, http.MethodPost, Prefix + "/deploy", false, false},
	{TypeRollback, http.MethodPost, Prefix + "/rollback", false, false},
	{TypeStatus, http.MethodGet, Prefix + "/status", false, false},
	{TypeSet, http.MethodPost, Prefix + "/set", false, false},
	{TypePause, http.MethodPost, Prefix + "/pause", false, false},
	{TypeResume, http.MethodPost, Prefix + "/resume", false, false},
	{TypeTail, http.MethodGet, Prefix + "/tail", true, false},
	{TypeEvents, http.MethodGet, Prefix + "/events", true, false},
	{TypeMatter, http.MethodGet, Prefix + "/matter", false, false},
	{TypeMatterOpen, http.MethodPost, Prefix + "/matter/open", false, false},
	{TypeBackup, http.MethodPost, Prefix + "/backup", false, false},
	{TypeSetup, http.MethodPost, Prefix + "/setup", true, false},
	{TypeSetupReply, http.MethodPost, Prefix + "/setup/reply", false, false},

	{TypeDevices, http.MethodGet, Prefix + "/devices", false, false},
	{TypeForget, http.MethodPost, Prefix + "/devices/forget", false, false},

	{TypeClients, http.MethodGet, Prefix + "/clients", false, false},
	{TypeClientAdd, http.MethodPost, Prefix + "/clients/add", false, false},
	{TypeClientRemove, http.MethodPost, Prefix + "/clients/remove", false, false},
	{TypeLogin, http.MethodPost, Prefix + "/login", false, true},
}

func routeOf(requestType string) (Route, bool) {
	for _, r := range Routes {
		if r.Type == requestType {
			return r, true
		}
	}
	return Route{}, false
}

type Request struct {
	// Type says which call. A route sets it, so it isn't in the body.
	Type string `json:"-"`
	// Device, Capability and Value are a set's.
	Device     string `json:"device,omitempty"`
	Capability string `json:"capability,omitempty"`
	Value      any    `json:"value,omitempty"`
	// Devices are a forget's, by their hardware, and Plugin one in their place: every device of that
	// plugin on record. Device is a set's, by its hardware.
	Devices []string `json:"devices,omitempty"`
	Plugin  string   `json:"plugin,omitempty"`
	// WindowSeconds is how long a Matter window stays open: 180 to 900, and 0 for 900.
	WindowSeconds int `json:"windowSeconds,omitempty"`
	// Rule is a pause's or a resume's.
	Rule string `json:"rule,omitempty"`
	// AllowSafety goes ahead with something that touches a Safety rule: a pause of one, a forget of a
	// device one holds, or a rollback that would end one's claims. A deploy sends it as a query
	// parameter, as its body is the binary.
	AllowSafety bool `json:"allowSafety,omitempty"`
	// Vars are a rollback's: values that replace the host's whole, by name. Without them, a rollback
	// keeps the host's. A deploy sends its own in its body. They're in no answer and no log.
	Vars map[string]string `json:"vars,omitzero"`
	// Client names a client of the network API to add or remove.
	Client string `json:"client,omitempty"`
	// Token asks a clientAdd request for a token rather than a code to log in with.
	Token bool `json:"token,omitempty"`
	// Code is what a login trades for a token.
	Code string `json:"code,omitempty"`
	// Session and Seq are a setup reply's: the step it answers. Plugin names the plugin.
	Session string `json:"session,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	// Answer is a setup reply's: what the person typed, or a page's redirect query. It may be a
	// secret, so it's in no answer and no log.
	Answer string `json:"answer,omitempty"`
}

type Response struct {
	Error string `json:"error,omitempty"`
	// Findings are what stopped a version going ahead.
	Findings []string `json:"findings,omitempty"`
	// Version is the version running now.
	Version string `json:"version,omitempty"`
	// Unchanged is a deploy of the version already running. With VarsChanged, the values changed,
	// and the version started again with them. Without, nothing changed.
	Unchanged bool `json:"unchanged,omitempty"`
	// VarsChanged are a deploy's or a rollback's: the names of the values it added, changed or
	// removed, and never a value.
	VarsChanged []string `json:"varsChanged,omitempty"`
	// MissingVars are a refused deploy's or rollback's: the values its version uses that its set
	// lacks.
	MissingVars []string `json:"missingVars,omitempty"`
	// Restored is set when a new version failed once it started, and the last one came back.
	Restored bool `json:"restored,omitempty"`
	// GOOS and GOARCH are what the host runs on, so that a deploy can build for it.
	GOOS   string `json:"goos,omitempty"`
	GOARCH string `json:"goarch,omitempty"`
	// HostVersion is oikade-host's own version, an info request's.
	HostVersion string `json:"hostVersion,omitempty"`
	// NeedsAllowSafety is a request that AllowSafety would let through.
	NeedsAllowSafety bool `json:"needsAllowSafety,omitempty"`
	// Status is a status's.
	Status *Status `json:"status,omitempty"`
	// Registry is a devices request's.
	Registry *registry.Snapshot `json:"registry,omitempty"`
	// Warning is something a request that went ahead should tell you, such as a forget or
	// deploy that left a room a hold reads with no devices.
	Warning string `json:"warning,omitempty"`
	// Forgotten are the devices a forget forgot, even if it then failed.
	Forgotten []Forgotten `json:"forgotten,omitempty"`
	// Cancelled is a client remove's of a client waiting for its login: its code was cancelled.
	Cancelled bool `json:"cancelled,omitempty"`
	// Outcome is a set's: the capability once the device answered and nothing wrote it back, with its
	// claims. It's nil if the device hadn't answered in time. A set a Safety claim refused has the
	// capability as it is, beside Error, so its claims say who holds it.
	Outcome *Capability `json:"outcome,omitempty"`
	// Ended are the claims a pause ended, and Kept its Safety claims, which only a release ends, each as
	// the capability's ref, such as device/fan/on.
	Ended []string `json:"ended,omitempty"`
	Kept  []string `json:"kept,omitempty"`
	// In are the scenes a paused or resumed look or scene is in, by ref, where the pause stops it too.
	In []string `json:"in,omitempty"`
	// DeviceChanges are a deploy's or a rollback's: what the version's device declarations changed,
	// a line each, and Unseen the hardware it declares that hasn't reported, by key.
	DeviceChanges []string `json:"deviceChanges,omitempty"`
	Unseen        []string `json:"unseen,omitempty"`
	// Unimported are the devices on record of plugins the version doesn't import: a deploy's or a
	// rollback's for the version now running, and a devices request's for the one running now.
	Unimported []Unimported `json:"unimported,omitempty"`
	// OutsidePlugins are a devices request's: the plugins that run as processes of their own, which no
	// version imports.
	OutsidePlugins []string `json:"outsidePlugins,omitempty"`
	// SafetyHeld are a devices request's: the plugins' devices on record that a Safety claim holds.
	SafetyHeld []string `json:"safetyHeld,omitempty"`
	// HiddenFromMatter are a devices request's: the devices on record your home keeps off Matter.
	HiddenFromMatter []string `json:"hiddenFromMatter,omitempty"`
	// Declared are a devices request's: the devices on record the code of the home last attached
	// declares.
	Declared []string `json:"declared,omitempty"`
	// TakenOffMatter are a deploy's or a rollback's: the devices the version now running took off
	// Matter, which controllers have lost.
	TakenOffMatter []string `json:"takenOffMatter,omitempty"`
	// Matter is a matter request's.
	Matter *Matter `json:"matter,omitempty"`
	// MatterWindow is the window a matterOpen request, oikade pair matter's, opened.
	MatterWindow *MatterWindow `json:"matterWindow,omitempty"`
	// Backup is the file a backup wrote, on the host.
	Backup string `json:"backup,omitempty"`
	// Clients are the network API's clients, and never their tokens.
	Clients []Client `json:"clients,omitempty"`
	// Token is a new client's, shown only once.
	Token string `json:"token,omitempty"`
	// Code is what a new client logs in with, once, before Expires.
	Code    string    `json:"code,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	// Address is where the host thinks it can be reached. A client may know better.
	Address string `json:"address,omitempty"`
	// Client is who a login made.
	Client string `json:"client,omitempty"`
	// Pin is the network API's public key, as a client checks it. It's empty while the host has no
	// network listener.
	Pin string `json:"pin,omitempty"`
}

// Unimported is a device on record whose plugin isn't imported, so nothing reports it. It stays on
// the Matter bridge, offline, until oikade forget takes it.
type Unimported struct {
	Device string `json:"device"`
	Ref    string `json:"ref"`
	Plugin string `json:"plugin"`
	// Safety is a device a Safety claim holds, which forgetting it would end.
	Safety bool `json:"safety,omitempty"`
}

// PluginOf names the plugin that reports a device on record, if one does.
func PluginOf(d registry.Device) (string, bool) {
	name, ok := strings.CutPrefix(d.Driver, driver.Plugin+"/")
	if !ok {
		return "", false
	}
	return name, true
}

// Bridgeable says whether the Matter bridge shows a device on record, unless its plugin is hidden:
// it's paired, and it's something in Matter's names, which is what the bridge maps.
func Bridgeable(d registry.Device) bool {
	return d.ID != "" && !d.Removed && len(d.DeviceTypes()) > 0
}

// HiddenFromMatter says whether hidden, a home's plugins hidden from Matter, keeps a device the
// bridge would show off it.
func HiddenFromMatter(hidden []wire.HiddenPlugin, d registry.Device) bool {
	plugin, ok := PluginOf(d)
	return ok && Bridgeable(d) && wire.Hidden(hidden, plugin, d.Key())
}

// HiddenDevices are the devices on record that hidden keeps off Matter, by their hardware.
func HiddenDevices(list registry.Snapshot, hidden []wire.HiddenPlugin) []string {
	var out []string
	for _, d := range list.Devices {
		if HiddenFromMatter(hidden, d) {
			out = append(out, d.Key())
		}
	}
	slices.Sort(out)
	return out
}

// UnimportedOf lists the devices on record of plugins that are neither imported nor outside, by
// their hardware. safety says whether a Safety claim holds a device, by its hardware, and may be nil.
func UnimportedOf(list registry.Snapshot, imported, outside []string, safety func(device string) bool) []Unimported {
	var out []Unimported
	for _, d := range list.Devices {
		plugin, ok := PluginOf(d)
		if !ok || d.Removed || slices.Contains(imported, plugin) || slices.Contains(outside, plugin) {
			continue
		}
		u := Unimported{Device: d.Key(), Ref: ident.DeviceRef(d.Key()).String(), Plugin: plugin}
		if safety != nil {
			u.Safety = safety(d.Key())
		}
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b Unimported) int { return strings.Compare(a.Device, b.Device) })
	return out
}

// Client is a client of the network API. Its JSON is what oikade list clients --json prints, so
// scripts rely on it: add to it, and don't rename.
type Client struct {
	Name string `json:"name"`
	// Ref is its ref, such as client/laptop.
	Ref      string    `json:"ref"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"lastUsed,omitzero"`
	// Expires is when the code of a client waiting for its login runs out. Such a client has no token
	// yet, and Created is when its code was made.
	Expires time.Time `json:"expires,omitzero"`
}

// Forgotten is a device a forget dropped from the record.
type Forgotten struct {
	Device string `json:"device"`
	// Ref is its ref, such as device/desk-plug.
	Ref string `json:"ref"`
	// Plugin is the plugin that reported it, if one did.
	Plugin string `json:"plugin,omitempty"`
	// Ended are the claims it had, each by its source's ref, such as case/desk-plug/on/night.
	Ended []string `json:"ended,omitempty"`
	// OffMatter says it was on the Matter bridge, and isn't now.
	OffMatter bool `json:"offMatter,omitempty"`
	// ComesBack says it's back on record when its driver next reports it, as a driver that isn't a
	// plugin, such as the simulator, does. A plugin's device stays forgotten while the plugin lists
	// it, and comes back only if it leaves the list and returns, as a device re-paired in its app does.
	ComesBack bool `json:"comesBack,omitempty"`
	// Unimported says your home doesn't import its plugin, so nothing reports it.
	Unimported bool `json:"unimported,omitempty"`
}

// Pin is how a client recognises the host: the SHA-256 of its certificate's public key, from
// SubjectPublicKeyInfo.
func Pin(publicKeyInfo []byte) string {
	sum := sha256.Sum256(publicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Matter is the host's Matter bridge. Its JSON is matter in what oikade status --json prints, so
// scripts rely on it: add to it, and don't rename.
type Matter struct {
	// Serving is whether the bridge is up. It's down if its port is taken, mDNS wouldn't start, or
	// what it keeps in the store can't be read.
	Serving bool `json:"serving"`
	// Problem is why it's down, or why it last went down while it's trying again.
	Problem string `json:"problem,omitempty"`
	// Port is its UDP port.
	Port uint16 `json:"port"`
	// ManualCode and QRCode pair it. They stay the same for as long as the data directory does, and
	// are empty if the bridge's identity can't be read.
	ManualCode string `json:"manualCode"`
	QRCode     string `json:"qrCode"`
	// Passcode is the setup passcode they carry.
	Passcode uint32 `json:"passcode"`
	// Window is whether a controller can commission it now.
	Window bool `json:"window"`
	// Fabrics are the controllers it's paired with.
	Fabrics []Fabric `json:"fabrics"`
}

// MatterWindow is a commissioning window oikade pair matter opened. Its JSON is what oikade pair
// matter --json prints, so scripts rely on it: add to it, and don't rename.
type MatterWindow struct {
	// ManualCode and QRCode pair a controller in it, and Passcode is the setup passcode they carry.
	ManualCode string `json:"manualCode"`
	QRCode     string `json:"qrCode"`
	Passcode   uint32 `json:"passcode"`
	// Fresh is codes made for this window, which pair nothing once it closes: the bridge was already
	// paired. Otherwise they're the bridge's own, which oikade status matter shows.
	Fresh bool `json:"fresh"`
	// Expires is when the window closes, unless a controller pairs first.
	Expires time.Time `json:"expires"`
}

// Fabric is one controller's fabric.
type Fabric struct {
	Index    uint8  `json:"index"`
	VendorID uint16 `json:"vendorID"`
	Label    string `json:"label,omitempty"`
}

// Status is what the host knows now. Its JSON is what oikade status --json prints, narrowed to what
// the refs it's given name, so scripts rely on it: add to it, and don't rename.
type Status struct {
	Home    Home     `json:"home"`
	Devices []Device `json:"devices"`
	Rules   []Rule   `json:"rules"`
	Signals []Signal `json:"signals"`
	Scenes  []Scene  `json:"scenes"`
	Plugins []Plugin `json:"plugins"`
	// Matter is the Matter bridge, or nil if the host has Matter turned off.
	Matter *Matter `json:"matter"`
}

// Home is what the host knows of your home as a whole.
type Home struct {
	// Version is the running version, if known. A deploy under way hides it, and says so in Deploying.
	Version   string `json:"version,omitempty"`
	Deploying bool   `json:"deploying,omitempty"`
	// Process is whether your automations process is connected, and Since when it last connected or
	// went, or the host started.
	Process bool       `json:"process"`
	Since   *time.Time `json:"since,omitempty"`
}

// Undeployed is a host that has never had a home deployed.
func (h Home) Undeployed() bool { return h.Version == "" && !h.Process && !h.Deploying }

// Signal is a fact about the home that your automations work out under a name of its own, such as
// whether anyone's home.
type Signal struct {
	Name string `json:"name"`
	// Ref is its ref, such as signal/anyone-home.
	Ref string `json:"ref"`
	// Value is what it is, as the host last saved it, and Since when it took that value. A signal the
	// host has no saved state for yet has neither.
	Value *bool      `json:"value,omitempty"`
	Since *time.Time `json:"since,omitempty"`
	// OnAt is when its Delay ends, and it turns true, and OffAt when its Linger ends, and it turns
	// false, while one is running.
	OnAt  *time.Time `json:"onAt,omitempty"`
	OffAt *time.Time `json:"offAt,omitempty"`
	// Why is what its conditions say now, such as "its conditions are false: group/presence/occupied
	// isn't true on any of them", as your automations last said. It's empty while they aren't
	// connected.
	Why string `json:"why,omitempty"`
	// Dead are the devices it leaves out, as offline or quiet past its MaxAge, by ref.
	Dead []string `json:"dead,omitempty"`
}

// Scene is a look or a scene: whether it applies, as a Signal says it, and where it's used.
type Scene struct {
	Signal
	// Latched is a scene that applies until its LatchUntil, or a release, ends it.
	Latched bool `json:"latched,omitempty"`
	// Paused is a look or a scene oikade pause stopped, which writes nothing anywhere it's used.
	Paused bool `json:"paused,omitempty"`
	// Safety is one in the scene list's Safety section, which a tap can't beat.
	Safety bool `json:"safety,omitempty"`
	// In are the scenes it's in, by ref.
	In []string `json:"in,omitempty"`
	// Stopped are its writes your automations can't work out, each as its ref and why, such as
	// "scene/film/rank/room/living/brightness: no device in room living has brightness".
	Stopped []string `json:"stopped,omitempty"`
}

// Plugin is a plugin the host knows of: one the running version imports, one that's running, or one
// that reports a device on record.
type Plugin struct {
	Name string `json:"name"`
	// Ref is its ref, such as plugin/overkiz.
	Ref string `json:"ref"`
	// Problem is what it says is wrong with it as a whole, such as a login its account refused.
	Problem string `json:"problem,omitempty"`
	// NeedsSetup is a plugin that says it can't serve its devices until oikade setup runs.
	NeedsSetup bool `json:"needsSetup,omitempty"`
	// Devices are the devices on record that it reports, by their hardware.
	Devices []string `json:"devices"`
}

type Device struct {
	// Hardware is what its line in your code says it is, such as hue/0x2, and Ref its ref, such as
	// hardware/hue/0x2.
	Hardware string `json:"hardware"`
	Ref      string `json:"ref"`
	Room     string `json:"room,omitempty"`
	Online   *bool  `json:"online,omitempty"`
	// OfflineSince is when it went offline, while it's offline, if the host heard it go.
	OfflineSince *time.Time        `json:"offlineSince,omitempty"`
	Plugin       string            `json:"plugin,omitempty"`
	Capabilities []Capability      `json:"capabilities"`
	DeviceTypes  []devicetype.Type `json:"deviceTypes,omitempty"`
	// PluginNotImported is a device whose plugin the running version doesn't import, so it stays
	// offline until it's imported again or you remove the device.
	PluginNotImported bool `json:"pluginNotImported,omitempty"`
	// Problem is what's wrong with it, as its driver says, such as a missing key.
	Problem string `json:"problem,omitempty"`
	// Undeclared says your home's code doesn't declare it, which oikade types gives a line.
	Undeclared bool `json:"undeclared,omitempty"`
}

// Capability is a device's capability, and who has it if it's arbitrated.
type Capability struct {
	Name string `json:"name"`
	// Ref is its ref, such as hardware/hue/0x2/on.
	Ref   string `json:"ref"`
	Value any    `json:"value,omitempty"`
	// Level is the winning level: Default, Normal, Override or Safety. Empty means it isn't
	// arbitrated.
	Level string `json:"level,omitempty"`
	// Wanted is the value that level wants.
	Wanted any `json:"wanted,omitempty"`
	// Case is the decision's case that wins, if one does.
	Case string `json:"case,omitempty"`
	// Claims are its claims, highest first.
	Claims []Claim `json:"claims,omitempty"`
	// Limit is the limit holding the winner back, such as MinimumOff, until LimitUntil, or RangeMin
	// or RangeMax, the end of the range the device covers, or Gamut, the colours a light shows, which
	// have no LimitUntil. A set's outcome names the end it wrote for a value past it, decided or not.
	Limit      string     `json:"limit,omitempty"`
	LimitUntil *time.Time `json:"limitUntil,omitempty"`
}

type Claim struct {
	// Source is the ref of who made it: a case's, such as case/fan/on/humid, a flow's, such as
	// flow/morning, or matter, device or command (oikade set).
	Source string `json:"source"`
	// Case is the decision's case that made it, if one did.
	Case    string     `json:"case,omitempty"`
	Level   string     `json:"level"`
	Value   any        `json:"value,omitempty"`
	Winner  bool       `json:"winner,omitempty"`
	Latched bool       `json:"latched,omitempty"`
	Expires *time.Time `json:"expires,omitempty"`
}

type Rule struct {
	Name string `json:"name"`
	// Ref is the rule's ref, a case's or a flow's, which oikade pause and resume take, as they take a
	// scene's.
	Ref string `json:"ref"`
	// Kind is case or flow. Empty is a paused rule no running code names.
	Kind string `json:"kind,omitempty"`
	// Device, Capability and Case name a case: its Name is the three, with a space between.
	Device     string `json:"device,omitempty"`
	Capability string `json:"capability,omitempty"`
	Case       string `json:"case,omitempty"`
	// Safety is a case above its decision's override line, or a flow a decision ranks there.
	Safety bool `json:"safety,omitempty"`
	Paused bool `json:"paused,omitempty"`

	// The rest are a case's, and only a running one's: a paused case has none.

	// Active is whether its start is written. Since is when that was, OnAt when its on-delay ends,
	// and OffAt when its off-delay does.
	Active *bool     `json:"active,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	OnAt   time.Time `json:"onAt,omitzero"`
	OffAt  time.Time `json:"offAt,omitzero"`
	// Latched is a latched hold's, from its start until a release.
	Latched bool `json:"latched,omitempty"`
	// Stopped is why it can't tell whether it should be active: its when couldn't be evaluated, so it
	// keeps its state, or its budget couldn't be planned, so its device stays off. Only a connected
	// process says.
	Stopped string `json:"stopped,omitempty"`
	// WhyNot is why an inactive case's conditions are false, such as
	// "device/pool-water/temperature is 5, not below 3", or a ConditionFunc's label.
	WhyNot string `json:"whyNot,omitempty"`
	// Budget is a budget hold's day.
	Budget *RuleBudget `json:"budget,omitempty"`
}

// RuleBudget is a budget hold's plan for a day, and how it's gone, as it last saved them.
type RuleBudget struct {
	// Date is the planning day, YYYY-MM-DD. It may have ended, if the hold hasn't planned since.
	Date string `json:"date"`
	// TargetMinutes is the day's budget, and PlannedMinutes how much of it the plan places.
	TargetMinutes  int32 `json:"targetMinutes"`
	PlannedMinutes int32 `json:"plannedMinutes"`
	// RunMinutes is how long the target has been on that day, saved at most every 5 minutes.
	RunMinutes int32 `json:"runMinutes"`
	// MissedMinutes is how much of the plan went by with the target off while the budget's
	// conditions were true, saved as RunMinutes is.
	MissedMinutes int32 `json:"missedMinutes"`
	// ReplannedAt is when the plan was last made again, for the rest of the day, to make up the
	// minutes missed. Missing if it hasn't been.
	ReplannedAt time.Time `json:"replannedAt,omitzero"`
}

// Event kinds.
const (
	EventChange  = "change"
	EventRule    = "rule"
	EventProcess = "process"
	EventPause   = "pause"
	// EventWrite is the host writing to a device, for whoever By says: a rule, a Matter controller or
	// oikade set. A change with no write before it was made at the device, by its switch or its
	// maker's app.
	EventWrite = "write"
	// EventRefused is a controller's write that a claim turned away, such as a Home app tap against a
	// Safety hold. Message says which claim holds it, and at what level.
	EventRefused = "refused"
	// EventCall is an outside call from a flow, which a replay answers rather than makes.
	EventCall = "call"
	// EventDeploy is a new version taking over.
	EventDeploy = "deploy"
	// EventAvailability is a device going offline or coming back. Message is offline or online, and
	// Result its driver's problem with it as it went offline, if it has one.
	EventAvailability = "availability"
	// EventPlugin is a plugin's own problem starting or clearing, such as a refused login. Ref is the
	// plugin's, and Message the problem, or empty once it has cleared.
	EventPlugin = "plugin"
	// EventMatter is the Matter bridge's commissioning window opening or closing, or a controller
	// pairing or leaving: Message says which, and Value is the controller's fabric.
	EventMatter = "matter"
	// EventForget is a device forgotten, so its history says why it stops.
	EventForget = "forget"
	// EventSignal is a signal changing, as the host saved it: Ref is the signal's, Value what it is
	// now, and Previous what it was.
	EventSignal = "signal"
	// eventEnd closes the event log, so that a cut-off fetch isn't taken for a short one.
	eventEnd = "end"
)

// What an availability event's Message says.
const (
	AvailabilityOffline = "offline"
	AvailabilityOnline  = "online"
)

// What a matter event's Message says.
const (
	MatterWindowOpened     = "window opened"
	MatterWindowClosed     = "window closed"
	MatterControllerPaired = "controller paired"
	MatterControllerLeft   = "controller left"
)

// Event is one line of a tail. Its JSON is what oikade tail --json prints, so scripts rely on it: add
// to it, and don't rename.
type Event struct {
	Time time.Time `json:"time,omitzero"`
	Type string    `json:"type"`
	// Device, Capability and Value are a change's, a write's or a refused write's, and Previous a
	// change's. Value and Previous are also a signal's. Device is also the device that went offline
	// or came back, or was forgotten. Device is a device's key, its hardware, as Rule is a rule's, and
	// Ref and By are refs.
	Device     string `json:"device,omitempty"`
	Capability string `json:"capability,omitempty"`
	Value      any    `json:"value,omitempty"`
	Previous   any    `json:"previous,omitempty"`
	// Rule is a rule run's or a pause's, and Result how the run ended, a call's error, or the problem
	// of a device that went offline. Value is also a call's result, and a controller's fabric.
	Rule string `json:"rule,omitempty"`
	// Ref is the ref of what it's about: the capability's, the device's, the rule's, the signal's or
	// the plugin's, or matter for the bridge.
	Ref    string `json:"ref,omitempty"`
	Result string `json:"result,omitempty"`
	// By is whose write it is, as a ref: the rule whose claim won or whose step set it
	// (case/hue/0x2/on/dusk, flow/morning), matter for a Matter controller, or command for oikade
	// set. A write has none when no rule's claim decided it, as when a capability goes back to its
	// default, and when it's from before writes said.
	By string `json:"by,omitempty"`
	// Message says what happened to the process, the pause, the device or the bridge, which version a
	// deploy brought, which outside call this is, why a write was refused, or a plugin's problem.
	Message string `json:"message,omitempty"`
}

// EventFilter narrows what the event log and a tail send. Its zero value narrows nothing.
type EventFilter struct {
	// Since and Until are the times events are from and to, both included. Zero is no limit. A tail
	// with a Since starts with the log's events from then, and has no Until.
	Since, Until time.Time
	// Refs are what the events are about: a device's ref for it and its capabilities, under each name
	// it had while it had it, a capability's, a room's for the devices in it now, a case's or a flow's
	// for its runs, pauses, calls and the writes it made, a signal's for its changes, a plugin's for its
	// own problems,
	// and matter for the bridge's events and controllers' writes. The home's own events, a deploy and
	// your automations connecting or disconnecting, pass whatever the refs. With no refs every event
	// passes.
	Refs []string
}

// The query parameters an EventFilter goes in.
const (
	querySince = "since"
	queryUntil = "until"
	queryRef   = "ref"
)

// Query is the filter as the query of a GET, empty for one that narrows nothing.
func (f EventFilter) Query() url.Values {
	q := url.Values{}
	if !f.Since.IsZero() {
		q.Set(querySince, f.Since.Format(time.RFC3339Nano))
	}
	if !f.Until.IsZero() {
		q.Set(queryUntil, f.Until.Format(time.RFC3339Nano))
	}
	for _, ref := range f.Refs {
		q.Add(queryRef, ref)
	}
	return q
}

// ParseEventFilter reads a filter from a GET's query, and says which parameter it can't read.
func ParseEventFilter(q url.Values) (EventFilter, error) {
	f := EventFilter{Refs: q[queryRef]}
	for _, p := range []struct {
		name string
		into *time.Time
	}{{querySince, &f.Since}, {queryUntil, &f.Until}} {
		if !q.Has(p.name) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, q.Get(p.name))
		if err != nil {
			return EventFilter{}, fmt.Errorf("%s=%q isn't a time: give one as 2026-11-18T03:00:00Z", p.name, q.Get(p.name))
		}
		*p.into = at
	}
	if !f.Since.IsZero() && !f.Until.IsZero() && f.Until.Before(f.Since) {
		return EventFilter{}, fmt.Errorf("%s is before %s, so no event is between them", queryUntil, querySince)
	}
	return f, nil
}

// EventLog opens the host's event log, which comes as lines of JSON: this, then an Event for each
// thing it holds, oldest first.
type EventLog struct {
	// Now is when the host read it.
	Now time.Time `json:"now"`
	// Start is when the oldest event the log holds is from, whatever the filter: nothing before it is
	// kept. A log with no events has none.
	Start time.Time `json:"start,omitzero"`
	// Zone is the IANA name of the time zone your automations run in on the host, and Offset that
	// zone's seconds east of UTC now, for a host that can't name it.
	Zone   string `json:"zone,omitempty"`
	Offset int    `json:"offset"`
	// Baseline is each device's values before the log's first event, by device and capability.
	Baseline map[string]map[string]any `json:"baseline,omitempty"`
}

// Call makes a request over t, and waits for as long as it takes: a deploy watches the new version
// settle.
func Call(ctx context.Context, t Transport, req Request) (Response, error) {
	body, err := open(ctx, t, req)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = body.Close() }()
	var resp Response
	if err := json.NewDecoder(body).Decode(&resp); err != nil {
		return Response{}, fmt.Errorf("reading the host's answer: %w", err)
	}
	return resp, nil
}

// Deploy sends the binary at path to the host, which runs it as your home's new version with vars as
// your values, which replace all of the host's, or with the host's own if vars is nil. It waits as
// Call does. progress, if not nil, hears the binary's bytes sent of the total as the upload goes,
// from the goroutine sending them, and sent reaches total once it's done.
func Deploy(ctx context.Context, t Transport, path string, vars map[string]string, allowSafety bool,
	progress func(sent, total int64)) (Response, error) {
	f, err := os.Open(path)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Response{}, err
	}
	route, _ := routeOf(TypeDeploy)
	target := route.Path
	if allowSafety {
		target += "?" + url.Values{AllowSafetyParam: {"true"}}.Encode()
	}
	head, tail, contentType, err := deployParts(vars)
	if err != nil {
		return Response{}, err
	}
	sent := &counting{r: f, total: info.Size(), progress: progress}
	length := int64(len(head)) + info.Size() + int64(len(tail))
	body, err := send(ctx, t, route, target, io.MultiReader(bytes.NewReader(head), sent, bytes.NewReader(tail)),
		length, contentType)
	if err != nil {
		// net/http may still be reading the body after an answer that came early, so sent is atomic.
		// Only a host lost before it answered may have been cut off mid-upload.
		if lost, ok := errors.AsType[lostError](err); ok && sent.n.Load() < info.Size() {
			// The host deploys nothing it didn't get all of.
			return Response{}, fmt.Errorf("lost the host during the upload, so nothing was deployed: %w", lost.err)
		}
		return Response{}, err
	}
	defer func() { _ = body.Close() }()
	var resp Response
	if err := json.NewDecoder(body).Decode(&resp); err != nil {
		return Response{}, fmt.Errorf("reading the host's answer: %w", err)
	}
	return resp, nil
}

// deployParts are what goes around a deploy's binary in its body: the values' part, unless vars is
// nil, and the binary's part's header before it, and the closing boundary after it. Knowing them
// first gives the body its length, so the binary needn't be read twice.
func deployParts(vars map[string]string) (head, tail []byte, contentType string, err error) {
	var b bytes.Buffer
	parts := multipart.NewWriter(&b)
	if vars != nil {
		varsPart, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="` + DeployVarsPart + `"`}, "Content-Type": {ContentType},
		})
		if err != nil {
			return nil, nil, "", err
		}
		if err := json.NewEncoder(varsPart).Encode(vars); err != nil {
			return nil, nil, "", err
		}
	}
	if _, err := parts.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="` + DeployBinaryPart + `"; filename="home"`},
		"Content-Type":        {"application/octet-stream"},
	}); err != nil {
		return nil, nil, "", err
	}
	tail = []byte("\r\n--" + parts.Boundary() + "--\r\n")
	return b.Bytes(), tail, mime.FormatMediaType(DeployContentType, map[string]string{"boundary": parts.Boundary()}), nil
}

// counting counts what's read through it, of total, and tells progress.
type counting struct {
	r        io.Reader
	n        atomic.Int64
	total    int64
	progress func(sent, total int64)
}

func (c *counting) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	sent := c.n.Add(int64(n))
	if c.progress != nil && (n > 0 || c.total == 0) {
		c.progress(sent, c.total)
	}
	return n, err
}

// lostError is a call the host may have had, and may still be doing, but never answered.
type lostError struct{ err error }

func (e lostError) Error() string { return "lost the host before it answered: " + e.err.Error() }

func (e lostError) Unwrap() error { return e.err }

// errUnreachable is a call that never reached the host.
var errUnreachable = errors.New("reaching the host")

// ErrHostStopped is a stream whose host ended it without saying why, as a host does when it stops.
var ErrHostStopped = errors.New("the host stopped")

// Tail streams the events that pass f to each until ctx ends, each returns an error, or the host
// goes: ErrHostStopped if it stopped, or why it ended the tail if it carries on. With f.Since, the
// log's events from then come first. It's following once the host is listening, which an Event with
// no type says: then it calls opened, if there is one.
func Tail(ctx context.Context, t Transport, f EventFilter, opened func(), each func(Event) error) error {
	body, err := openFiltered(ctx, t, TypeTail, f)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = body.Close() }()
	events := json.NewDecoder(body)
	for {
		var e Event
		if err := events.Decode(&e); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return ErrHostStopped
			}
			return fmt.Errorf("lost the host: %w", err)
		}
		if e.Type == "" {
			if opened != nil {
				opened()
				opened = nil
			}
			continue
		}
		if e.Type == eventEnd {
			return fmt.Errorf("the host ended the tail: %s", e.Message)
		}
		if err := each(e); err != nil {
			return err
		}
	}
}

// Events reads the host's event log to its end: begin gets its opening, and each gets every event
// that passes f. It returns ErrHostStopped if the host stopped before the end, or why the host ended
// it.
func Events(ctx context.Context, t Transport, f EventFilter, begin func(EventLog) error, each func(Event) error) error {
	body, err := openFiltered(ctx, t, TypeEvents, f)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	events := json.NewDecoder(body)
	var log EventLog
	if err := events.Decode(&log); err != nil {
		return eventLogError(err)
	}
	if err := begin(log); err != nil {
		return err
	}
	for {
		var e Event
		if err := events.Decode(&e); err != nil {
			return eventLogError(err)
		}
		if e.Type == eventEnd {
			if e.Message != "" {
				return fmt.Errorf("reading the event log: %s", e.Message)
			}
			return nil
		}
		if err := each(e); err != nil {
			return err
		}
	}
}

// eventLogError is an event log that ended before its end line: ErrHostStopped if the host ended it
// between lines, as it does when it stops.
func eventLogError(err error) error {
	if errors.Is(err, io.EOF) {
		return ErrHostStopped
	}
	return fmt.Errorf("reading the event log: %w", err)
}

// LogEnd is the line that closes an event log, where a message says it didn't get to the end, or a
// tail the host cut off while it carries on, where the message says why.
func LogEnd(message string) Event { return Event{Type: eventEnd, Message: message} }

// open makes a call, and returns its answer's body: a Response, or a stream's lines. A refused
// stream comes back as an error.
func open(ctx context.Context, t Transport, req Request) (io.ReadCloser, error) {
	route, ok := routeOf(req.Type)
	if !ok {
		return nil, fmt.Errorf("unknown request %q", req.Type)
	}
	var body io.Reader
	length := int64(0)
	if route.Method == http.MethodPost {
		raw, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("sending to the host: %w", err)
		}
		body, length = bytes.NewReader(raw), int64(len(raw))
	}
	return send(ctx, t, route, route.Path, body, length, ContentType)
}

func openFiltered(ctx context.Context, t Transport, kind string, f EventFilter) (io.ReadCloser, error) {
	route, _ := routeOf(kind)
	target := route.Path
	if q := f.Query(); len(q) > 0 {
		target += "?" + q.Encode()
	}
	return send(ctx, t, route, target, nil, 0, ContentType)
}

// send makes a call to target, a route's path and query, with body as its content.
func send(ctx context.Context, t Transport, route Route, target string, body io.Reader, length int64,
	contentType string) (io.ReadCloser, error) {
	// The host name is a formality: the transport decides where this goes. http, as the transport's
	// own connection is TLS if it needs to be.
	call, err := http.NewRequestWithContext(ctx, route.Method, "http://oikade"+target, body)
	if err != nil {
		return nil, fmt.Errorf("sending to the host: %w", err)
	}
	if body != nil {
		call.ContentLength = length
		call.Header.Set("Content-Type", contentType)
	}
	if a, ok := t.(authorizer); ok && a.token() != "" {
		call.Header.Set("Authorization", "Bearer "+a.token())
	}
	var dialed atomic.Bool
	client := &http.Client{Transport: &http.Transport{
		// One connection a call: oikade makes few, and a stream holds its own.
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := t.Dial(ctx)
			dialed.Store(err == nil)
			return conn, err
		},
	}}
	answer, err := client.Do(call)
	if err != nil {
		// Not the URL, which is made up.
		if u, ok := errors.AsType[*url.Error](err); ok {
			err = u.Err
		}
		if dialed.Load() {
			// The host may have the call, and may still be doing it.
			return nil, lostError{err}
		}
		return nil, fmt.Errorf("%w: %w", errUnreachable, err)
	}
	if answer.StatusCode < http.StatusBadRequest {
		return answer.Body, nil
	}
	if answer.Header.Get("Content-Type") == ContentType && !route.Stream {
		return answer.Body, nil // Call reads why from the Response.
	}
	defer func() { _ = answer.Body.Close() }()
	var refused Response
	if json.NewDecoder(answer.Body).Decode(&refused) == nil && refused.Error != "" {
		return nil, errors.New(refused.Error)
	}
	return nil, fmt.Errorf("the host answered %s", answer.Status)
}
