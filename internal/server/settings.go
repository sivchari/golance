package server

// This file reads client configuration. Editor configs written for gopls
// must work unmodified, so keys, shapes, and merge rules follow gopls's.
//
// Configuration comes in two layers, the later one winning:
//
//  1. initializationOptions from "initialize";
//  2. the client's configuration: the latest of a workspace/configuration
//     reply (section "gopls") or a workspace/didChangeConfiguration payload
//     with settings in it. A newer one replaces the whole layer, so a
//     removed setting falls back to initializationOptions or the default.
//
// Between the layers, "codelenses", "env", and "analyses" are merged key by
// key, while every other setting is replaced as a whole.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
)

// goplsSection is the configuration section golance reads: the one an editor
// config written for gopls fills in.
const goplsSection = "gopls"

// jsonNull is the JSON encoding of an absent value.
const jsonNull = "null"

// userSettings is one layer of client configuration. A nil field is unset.
type userSettings struct {
	hints            map[string]bool
	codelenses       map[codeLensSource]bool
	buildFlags       *[]string
	env              map[string]string
	directoryFilters *[]string
	// templateExtensions are the file name extensions of Go templates.
	templateExtensions *[]string

	// features is nil while none of them is set.
	features *featureSettings
}

// featureSettings are the settings of editor features, none of which changes
// what is loaded. A nil field is unset.
type featureSettings struct {
	hoverKind    *string
	linkTarget   *string
	linksInHover *bool // "gopls" counts as true

	usePlaceholders       *bool
	postfix               *bool // "experimentalPostfixCompletions"
	completeFunctionCalls *bool
	local                 *string // prefixes of the imports grouped last

	analyses    map[string]bool
	staticcheck *bool
}

// parsedSettings is the outcome of reading one configuration payload.
type parsedSettings struct {
	settings userSettings
	// present reports that the payload speaks for golance: it has a "gopls"
	// section or at least one setting golance supports.
	present bool
	// problems describes values that were dropped as malformed.
	problems []string
	// ignored lists keys golance does not support.
	ignored []string
}

// parseSettings reads a configuration payload in either gopls's flat form or
// the {"gopls": {...}} form editors send. It never fails: a malformed value
// is dropped and reported, leaving that setting unset.
func parseSettings(raw protocol.LSPAny) parsedSettings {
	var out parsedSettings
	if isEmptyJSON(raw) {
		return out
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		out.problems = append(out.problems, "settings are not an object")
		return out
	}
	section, nested := top[goplsSection]
	delete(top, goplsSection)
	out.readSection(top, !nested)
	if !nested {
		return out
	}
	out.present = true
	if isEmptyJSON(section) {
		return out
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(section, &inner); err != nil {
		out.problems = append(out.problems, `"gopls" is not an object`)
		return out
	}
	out.readSection(inner, true)
	return out
}

// isEmptyJSON reports whether raw carries no value. An empty array counts:
// that is how Lua clients encode an empty table.
func isEmptyJSON(raw []byte) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", jsonNull, "{}", "[]":
		return true
	default:
		return false
	}
}

// readSection applies one object of settings to p. reportUnknown is false for
// the keys next to a "gopls" section, which belong to other servers.
func (p *parsedSettings) readSection(section map[string]json.RawMessage, reportUnknown bool) {
	for _, key := range slices.Sorted(maps.Keys(section)) {
		raw := section[key]
		// gopls also accepts hierarchical names such as "build.buildFlags".
		name := key[strings.LastIndex(key, ".")+1:]
		switch name {
		case "hints":
			if m, ok := p.boolMap(name, raw); ok {
				p.settings.hints = m
			}
		case "codelenses":
			if m, ok := p.boolMap(name, raw); ok {
				p.settings.codelenses = make(map[codeLensSource]bool, len(m))
				for source, on := range m {
					p.settings.codelenses[codeLensSource(source)] = on
				}
			}
		case "buildFlags":
			p.settings.buildFlags = p.stringList(name, raw)
		case "templateExtensions":
			p.settings.templateExtensions = p.stringList(name, raw)
		case "directoryFilters":
			p.settings.directoryFilters = p.directoryFilterList(name, raw)
		case "env":
			p.settings.env = p.stringMap(name, raw)
		default:
			if p.readFeature(name, raw) {
				break
			}
			if reportUnknown {
				p.ignored = append(p.ignored, key)
			}
			continue
		}
		p.present = true
	}
}

// readFeature applies the setting name to p if it is one of featureSettings,
// and reports whether it is.
func (p *parsedSettings) readFeature(name string, raw json.RawMessage) bool {
	var f featureSettings
	switch name {
	case "hoverKind":
		f.hoverKind = p.oneOf(name, raw, hoverFull, hoverNoDocumentation, hoverSynopsis, hoverSingleLine)
	case "linkTarget":
		f.linkTarget = p.text(name, raw)
	case "linksInHover":
		f.linksInHover = p.linksInHover(name, raw)
	case "usePlaceholders":
		f.usePlaceholders = p.boolean(name, raw)
	case "experimentalPostfixCompletions":
		f.postfix = p.boolean(name, raw)
	case "completeFunctionCalls":
		f.completeFunctionCalls = p.boolean(name, raw)
	case "local":
		f.local = p.text(name, raw)
	case "staticcheck":
		f.staticcheck = p.boolean(name, raw)
	case "analyses":
		f.analyses, _ = p.boolMap(name, raw)
	default:
		return false
	}
	p.settings = p.settings.overlay(userSettings{features: &f})
	return true
}

// decodeValue decodes raw into a T, reporting a problem, described by want,
// for any other value. A nil result leaves the setting unset.
func decodeValue[T any](p *parsedSettings, name, want string, raw json.RawMessage) *T {
	if string(bytes.TrimSpace(raw)) == jsonNull {
		return nil
	}
	v := new(T)
	if err := json.Unmarshal(raw, v); err != nil {
		p.problems = append(p.problems, fmt.Sprintf("%q is not %s", name, want))
		return nil
	}
	return v
}

func (p *parsedSettings) boolean(name string, raw json.RawMessage) *bool {
	return decodeValue[bool](p, name, "a boolean", raw)
}

func (p *parsedSettings) text(name string, raw json.RawMessage) *string {
	return decodeValue[string](p, name, "a string", raw)
}

// oneOf is text restricted to values.
func (p *parsedSettings) oneOf(name string, raw json.RawMessage, values ...string) *string {
	v := p.text(name, raw)
	if v != nil && !slices.Contains(values, *v) {
		p.problems = append(p.problems, fmt.Sprintf("%q does not support %q", name, *v))
		return nil
	}
	return v
}

// linksInHover reads gopls's linksInHover, a boolean or "gopls".
func (p *parsedSettings) linksInHover(name string, raw json.RawMessage) *bool {
	if string(bytes.TrimSpace(raw)) == `"gopls"` {
		on := true
		return &on
	}
	return p.boolean(name, raw)
}

// object decodes raw as an object, reporting a problem for any other value.
// ok is false when raw leaves the setting unset.
func (p *parsedSettings) object(name string, raw json.RawMessage) (map[string]any, bool) {
	trimmed := string(bytes.TrimSpace(raw))
	switch trimmed {
	case jsonNull:
		return nil, false
	case "[]":
		return map[string]any{}, true
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		p.problems = append(p.problems, fmt.Sprintf("%q is not an object", name))
		return nil, false
	}
	return m, true
}

func (p *parsedSettings) boolMap(name string, raw json.RawMessage) (map[string]bool, bool) {
	m, ok := p.object(name, raw)
	if !ok {
		return nil, false
	}
	out := make(map[string]bool, len(m))
	for k, v := range m {
		b, isBool := v.(bool)
		if !isBool {
			p.problems = append(p.problems, fmt.Sprintf("%q entry %q is not a boolean", name, k))
			continue
		}
		out[k] = b
	}
	return out, true
}

func (p *parsedSettings) stringMap(name string, raw json.RawMessage) map[string]string {
	m, ok := p.object(name, raw)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, isString := v.(string)
		if !isString || k == "" || strings.Contains(k, "=") {
			p.problems = append(p.problems, fmt.Sprintf("%q entry %q is not a string variable", name, k))
			continue
		}
		out[k] = s
	}
	return out
}

func (p *parsedSettings) stringList(name string, raw json.RawMessage) *[]string {
	switch string(bytes.TrimSpace(raw)) {
	case jsonNull:
		return nil
	case "{}":
		return &[]string{}
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		p.problems = append(p.problems, fmt.Sprintf("%q is not a list of strings", name))
		return nil
	}
	return &list
}

func (p *parsedSettings) directoryFilterList(name string, raw json.RawMessage) *[]string {
	list := p.stringList(name, raw)
	if list == nil {
		return nil
	}
	valid := slices.DeleteFunc(*list, func(entry string) bool {
		ok := strings.HasPrefix(entry, "+") || strings.HasPrefix(entry, "-")
		if !ok {
			p.problems = append(p.problems, fmt.Sprintf("%q entry %q must start with + or -", name, entry))
		}
		return !ok
	})
	return &valid
}

// overlay returns base with over's settings applied, following the merge
// rules in this file's own doc.
func (base userSettings) overlay(over userSettings) userSettings {
	out := base
	if over.hints != nil {
		out.hints = over.hints
	}
	if over.codelenses != nil {
		out.codelenses = mergeMaps(base.codelenses, over.codelenses)
	}
	if over.env != nil {
		out.env = mergeMaps(base.env, over.env)
	}
	if over.buildFlags != nil {
		out.buildFlags = over.buildFlags
	}
	if over.directoryFilters != nil {
		out.directoryFilters = over.directoryFilters
	}
	if over.templateExtensions != nil {
		out.templateExtensions = over.templateExtensions
	}
	if over.features != nil {
		// A payload of nulls leaves the features unset.
		if merged := base.editorFeatures().overlay(over.editorFeatures()); !reflect.ValueOf(merged).IsZero() {
			out.features = &merged
		}
	}
	return out
}

// editorFeatures returns base's feature settings, all unset if it has none.
func (base userSettings) editorFeatures() featureSettings {
	if base.features == nil {
		return featureSettings{}
	}
	return *base.features
}

// overlay returns base with over's settings applied.
func (base featureSettings) overlay(over featureSettings) featureSettings {
	out := featureSettings{
		hoverKind:       cmp.Or(over.hoverKind, base.hoverKind),
		linkTarget:      cmp.Or(over.linkTarget, base.linkTarget),
		linksInHover:    cmp.Or(over.linksInHover, base.linksInHover),
		usePlaceholders: cmp.Or(over.usePlaceholders, base.usePlaceholders),
		postfix:         cmp.Or(over.postfix, base.postfix),
		staticcheck:     cmp.Or(over.staticcheck, base.staticcheck),
		analyses:        base.analyses,
		local:           cmp.Or(over.local, base.local),

		completeFunctionCalls: cmp.Or(over.completeFunctionCalls, base.completeFunctionCalls),
	}
	if over.analyses != nil {
		out.analyses = mergeMaps(base.analyses, over.analyses)
	}
	return out
}

func mergeMaps[K comparable, V any](base, over map[K]V) map[K]V {
	out := make(map[K]V, len(base)+len(over))
	maps.Copy(out, base)
	maps.Copy(out, over)
	return out
}

// codeLensSet returns the enabled code lens sources: golance's defaults,
// overridden per source.
func (base userSettings) codeLensSet() map[codeLensSource]bool {
	return mergeMaps(defaultCodeLenses(), base.codelenses)
}

// hintSet returns the enabled inlay hint kinds.
func (base userSettings) hintSet() map[langfeat.HintKind]bool {
	return langfeat.ResolveHints(base.hints)
}

// loadOptions returns the graph load configuration the settings ask for.
func (base userSettings) loadOptions() graph.Options {
	var opts graph.Options
	if base.buildFlags != nil && len(*base.buildFlags) > 0 {
		opts.BuildFlags = slices.Clone(*base.buildFlags)
	}
	if len(base.env) > 0 {
		opts.Env = maps.Clone(base.env)
	}
	// Sending the default explicitly, as some clients do, is not a different
	// configuration.
	if f := base.directoryFilters; f != nil && len(*f) > 0 && !slices.Equal(*f, []string{graph.DefaultDirectoryFilter}) {
		filters := graph.DirectoryFilters(slices.Clone(*base.directoryFilters))
		opts.DirectoryFilters = &filters
	}
	return opts
}
