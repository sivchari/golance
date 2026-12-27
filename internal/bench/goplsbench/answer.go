package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

// lspLocation decodes both a Location and a LocationLink.
type lspLocation struct {
	URI                  string    `json:"uri"`
	Range                *lspRange `json:"range"`
	TargetURI            string    `json:"targetUri"`
	TargetSelectionRange *lspRange `json:"targetSelectionRange"`
}

type completionItem struct {
	Label      string `json:"label"`
	SortText   string `json:"sortText"`
	FilterText string `json:"filterText"`
}

const jsonNull = "null"

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == jsonNull
}

// locations returns the sorted, unique locations of a definition, references,
// implementation or documentHighlight result, naming files relative to root.
//
// document is the path of the queried file, for results without a URI.
func locations(raw json.RawMessage, root, document string) []string {
	if isNull(raw) {
		return nil
	}
	var list []lspLocation
	if err := json.Unmarshal(raw, &list); err != nil {
		var one lspLocation
		if json.Unmarshal(raw, &one) != nil {
			return nil
		}
		list = []lspLocation{one}
	}
	resolved := map[string]string{}
	out := make([]string, 0, len(list))
	for i := range list {
		uri, rng := list[i].URI, list[i].Range
		if list[i].TargetURI != "" {
			uri, rng = list[i].TargetURI, list[i].TargetSelectionRange
		}
		if rng == nil {
			continue
		}
		path := document
		if uri != "" {
			path = uriPath(uri)
		}
		name, ok := resolved[path]
		if !ok {
			name = relativeTo(root, path)
			resolved[path] = name
		}
		out = append(out, fmt.Sprintf("%s:%d:%d", name, rng.Start.Line+1, rng.Start.Character+1))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// relativeTo returns path relative to root with forward slashes, or the
// resolved path if it is outside root.
func relativeTo(root, path string) string {
	p := resolvePath(path)
	if rel, err := filepath.Rel(root, p); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

// hasHover reports whether a hover result has any text.
func hasHover(raw json.RawMessage) bool {
	if isNull(raw) {
		return false
	}
	var hover struct {
		Contents json.RawMessage `json:"contents"`
	}
	if json.Unmarshal(raw, &hover) != nil {
		return false
	}
	switch s := string(hover.Contents); s {
	case "", jsonNull, `""`, "[]":
		return false
	}
	var markup struct {
		Value *string `json:"value"`
	}
	if json.Unmarshal(hover.Contents, &markup) == nil && markup.Value != nil {
		return *markup.Value != ""
	}
	return true
}

// completionItems decodes a completion result, which is a list or a CompletionList.
func completionItems(raw json.RawMessage) []completionItem {
	if isNull(raw) {
		return nil
	}
	var items []completionItem
	if json.Unmarshal(raw, &items) == nil {
		return items
	}
	var list struct {
		Items []completionItem `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list.Items
}

// completionRank returns the zero-based rank of name as an editor would list
// items after prefix was typed, or -1 if it is not listed.
//
// Items are filtered by prefix and ordered by sortText, as clients do, so a
// server that filters less is not ranked differently for it.
func completionRank(items []completionItem, prefix, name string) int {
	var shown []completionItem
	for i := range items {
		if fuzzyMatch(cmp.Or(items[i].FilterText, items[i].Label), prefix) {
			shown = append(shown, items[i])
		}
	}
	slices.SortStableFunc(shown, func(a, b completionItem) int {
		return strings.Compare(cmp.Or(a.SortText, a.Label), cmp.Or(b.SortText, b.Label))
	})
	for i := range shown {
		if labelName(shown[i].Label) == name {
			return i
		}
	}
	return -1
}

// labelName strips the signature or type arguments some servers append to a label.
func labelName(label string) string {
	if i := strings.IndexAny(label, "([ "); i >= 0 {
		return label[:i]
	}
	return label
}

// fuzzyMatch reports whether pattern is a case-insensitive subsequence of s.
func fuzzyMatch(s, pattern string) bool {
	want := []rune(pattern)
	i := 0
	for _, r := range s {
		if i < len(want) && unicode.ToLower(r) == unicode.ToLower(want[i]) {
			i++
		}
	}
	return i == len(want)
}

// listLen returns the number of elements of a list result, or of the tokens of
// a semantic tokens result.
func listLen(raw json.RawMessage) int {
	if isNull(raw) {
		return 0
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		return len(list)
	}
	var tokens struct {
		Data []uint32 `json:"data"`
	}
	if json.Unmarshal(raw, &tokens) != nil {
		return 0
	}
	return len(tokens.Data) / 5
}
