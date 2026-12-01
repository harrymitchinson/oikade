package control

import (
	"fmt"
	"strings"

	"oikade.dev/internal/ident"
)

// The claim sources that aren't rules, as the engine keeps them.
const (
	SourceMatter  = "Matter"
	SourceDevice  = "Device"
	SourceCommand = "Command"
	// SourceRule is the prefix of a rule's claims' source, before its key.
	SourceRule = "Rule/"
)

// RuleRef is a rule's ref, from its key: case/<plugin>/<id>/<capability>/<case> for a case's
// ("<device> <capability> <case>"), and flow/<name> for a flow's. A look's or a scene's key is its
// ref, and so is a write's in one, which SceneUse reads.
func RuleRef(key string) ident.Ref {
	if strings.HasPrefix(key, scenePrefix) {
		return ident.Ref(key)
	}
	if parts := strings.Split(key, " "); len(parts) == 3 {
		return ident.CaseRef(parts[0], parts[1], parts[2])
	}
	return ident.NewRef(ident.Flow, key)
}

// RuleKey is the key of the rule ref names, a case's, a flow's or a scene's, as the host keeps it.
func RuleKey(ref string) (string, error) {
	k, parts, err := ident.ParseRef(ref)
	switch {
	case err == nil && k == ident.Case:
		device, rest, _ := ident.DeviceOf(k, parts)
		return CaseKey(device, rest[0], rest[1]), nil
	case err == nil && k == ident.Flow:
		return parts[0], nil
	case err == nil && k == ident.Scene:
		return SceneKey(parts[0]), nil
	case err == nil:
		err = fmt.Errorf("%s isn't a rule", ref)
	}
	return "", fmt.Errorf("%w: a rule is a case, as case/PLUGIN/ID/CAPABILITY/CASE, a flow, as flow/FLOW, or a "+
		"scene, as scene/SCENE", err)
}

const scenePrefix = string(ident.Scene) + "/"

// SceneKey is a look's or a scene's key, which is its ref: scene/<name>.
func SceneKey(name string) string { return scenePrefix + name }

// SceneUseKey is the key of a write where a look or a scene uses it: its scenes, innermost first,
// such as scene/warm-lounge/in/film, then the list's section it's in and what it writes, such as
// rank/room/lounge/on.
func SceneUseKey(chain []string, section, target, capability string) string {
	var key strings.Builder
	key.WriteString(SceneKey(chain[0]))
	for _, outer := range chain[1:] {
		key.WriteString("/in/" + outer)
	}
	return key.String() + "/" + section + "/" + target + "/" + capability
}

// SceneUse reads a write's key, or ref, in a look or a scene: the scenes it's in, innermost first,
// by name. It's false for any other key, a scene's own included.
func SceneUse(key string) (chain []string, ok bool) {
	rest, ok := strings.CutPrefix(key, scenePrefix)
	if !ok {
		return nil, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return nil, false
	}
	chain = []string{parts[0]}
	for i := 1; i+1 < len(parts) && parts[i] == "in"; i += 2 {
		chain = append(chain, parts[i+1])
	}
	return chain, true
}

// SameRule reports whether ref is the ref of the rule whose key is key.
func SameRule(ref, key string) bool {
	got, err := RuleKey(ref)
	return err == nil && got == key
}

// SourceRef is a claim's source as its ref: a rule's, or matter, device or command.
func SourceRef(source string) ident.Ref {
	if key, ok := strings.CutPrefix(source, SourceRule); ok {
		return RuleRef(key)
	}
	switch source {
	case SourceMatter:
		return ident.NewRef(ident.Matter)
	case SourceDevice:
		return ident.NewRef(ident.Device)
	case SourceCommand:
		return ident.NewRef(ident.Command)
	}
	return ident.Ref(source)
}
