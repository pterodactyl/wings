package parser

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Comment- and formatting-preserving YAML writer.
//
// Replacements run through IterateOverJson so wildcard matches, if_value guards,
// and type coercion stay identical across JSON, YAML, and TOML. When writing
// back to disk we preserve as much of the original text as possible:
//
//  1. If no value changed, leave the file untouched.
//  2. If only scalar values changed, patch just those scalar spans in place
//     (keeping comments, blank lines, key order, indentation, and quoting) and
//     verify by re-parsing.
//  3. Otherwise (new keys, structural changes, flow collections, aliases),
//     merge changes into the parsed yaml.Node tree and re-encode.

func (f *ConfigurationFile) updateYaml(src []byte) ([]byte, bool, error) {
	orig, err := yamlToMap(src)
	if err != nil {
		return nil, false, err
	}
	origJSON, err := json.Marshal(orig)
	if err != nil {
		return nil, false, err
	}

	updatedJSON, err := f.IterateOverJson(origJSON)
	if err != nil {
		return nil, false, err
	}

	origVal, err := decodeJsonValue(origJSON)
	if err != nil {
		return nil, false, err
	}
	nextVal, err := decodeJsonValue(updatedJSON)
	if err != nil {
		return nil, false, err
	}
	if reflect.DeepEqual(origVal, nextVal) {
		return src, false, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, false, err
	}
	if len(doc.Content) == 0 {
		out, err := yaml.Marshal(normalizeNumbers(nextVal))
		return out, true, err
	}

	if out, ok := patchYamlScalars(src, doc.Content[0], origVal, nextVal); ok {
		return out, true, nil
	}

	for _, expand := range []bool{false, true} {
		if out, ok := mergeYamlDocument(src, expand, origVal, nextVal); ok {
			return out, true, nil
		}
	}

	out, err := yaml.Marshal(normalizeNumbers(nextVal))
	if err != nil {
		return nil, false, err
	}
	return withLineEndings(src, out), true, nil
}

func yamlToMap(src []byte) (map[string]any, error) {
	m := make(map[string]any)
	if err := yaml.Unmarshal(src, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func decodeJsonValue(data []byte) (any, error) {
	var v any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func withLineEndings(src, out []byte) []byte {
	if bytes.Contains(src, []byte("\r\n")) && !bytes.Contains(out, []byte("\r\n")) {
		return bytes.ReplaceAll(out, []byte("\n"), []byte("\r\n"))
	}
	return out
}

func yamlDecodesTo(out []byte, want any) bool {
	got, err := yamlToMap(out)
	if err != nil {
		return false
	}
	return yamlValueEqual(got, want)
}

func yamlValueEqual(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok || !yamlValueEqual(gv, wv) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !yamlValueEqual(g[i], w[i]) {
				return false
			}
		}
		return true
	case json.Number:
		s := w.String()
		switch g := got.(type) {
		case float64:
			if strings.ContainsAny(s, ".eE") {
				fl, err := w.Float64()
				return err == nil && fl == g
			}
			i, ok := new(big.Int).SetString(s, 10)
			return ok && !math.IsInf(g, 0) && !math.IsNaN(g) && new(big.Float).SetFloat64(g).Cmp(new(big.Float).SetInt(i)) == 0
		case int, int64, uint64:
			return !strings.ContainsAny(s, ".eE") && fmt.Sprint(g) == s
		default:
			return false
		}
	default:
		if reflect.DeepEqual(got, want) {
			return true
		}
		data, err := json.Marshal(got)
		if err != nil {
			return false
		}
		v, err := decodeJsonValue(data)
		return err == nil && reflect.DeepEqual(v, want)
	}
}

const maxYamlAliasExpansion = 10000

func mergeYamlDocument(src []byte, expandAliases bool, orig, next any) ([]byte, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil || len(doc.Content) == 0 {
		return nil, false
	}
	root := doc.Content[0]
	if expandAliases {
		budget := maxYamlAliasExpansion
		if !expandYamlAliases(root, make(map[*yaml.Node]bool), &budget) {
			return nil, false
		}
		stripYamlAnchors(root)
	}

	mergeYamlNode(root, orig, next, true)
	clearYamlMergeTags(root)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(detectYamlIndent(src))
	if err := enc.Encode(&doc); err != nil {
		return nil, false
	}
	if err := enc.Close(); err != nil {
		return nil, false
	}

	out := buf.Bytes()
	if !yamlDecodesTo(out, next) {
		return nil, false
	}
	return withLineEndings(src, out), true
}

func expandYamlAliases(n *yaml.Node, expanding map[*yaml.Node]bool, budget *int) bool {
	for i, c := range n.Content {
		if c.Kind != yaml.AliasNode || c.Alias == nil {
			if !expandYamlAliases(c, expanding, budget) {
				return false
			}
			continue
		}
		target := c.Alias
		if expanding[target] {
			return false
		}
		cp := cloneYamlNode(target, budget)
		if cp == nil {
			return false
		}
		cp.HeadComment, cp.LineComment, cp.FootComment = c.HeadComment, c.LineComment, c.FootComment
		n.Content[i] = cp
		expanding[target] = true
		ok := expandYamlAliases(cp, expanding, budget)
		delete(expanding, target)
		if !ok {
			return false
		}
	}
	return true
}

func cloneYamlNode(n *yaml.Node, budget *int) *yaml.Node {
	if *budget <= 0 {
		return nil
	}
	*budget--
	cp := *n
	cp.Content = make([]*yaml.Node, len(n.Content))
	for i, c := range n.Content {
		if cp.Content[i] = cloneYamlNode(c, budget); cp.Content[i] == nil {
			return nil
		}
	}
	return &cp
}

func stripYamlAnchors(n *yaml.Node) {
	n.Anchor = ""
	for _, c := range n.Content {
		stripYamlAnchors(c)
	}
}

func clearYamlMergeTags(n *yaml.Node) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k := n.Content[i]; k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Tag == "!!merge" && k.Style&yaml.TaggedStyle == 0 {
				k.Tag = ""
			}
		}
	}
	for _, c := range n.Content {
		clearYamlMergeTags(c)
	}
}

func yamlKey(n *yaml.Node, root bool) string {
	if root {
		var s string
		if err := n.Decode(&s); err != nil {
			return n.Value
		}
		return s
	}
	var k any
	if err := n.Decode(&k); err != nil {
		return n.Value
	}
	return fmt.Sprint(k)
}

type yamlPatch struct {
	line       int
	start, end int
	text       string
}

func patchYamlScalars(src []byte, root *yaml.Node, orig, next any) ([]byte, bool) {
	lines := strings.Split(string(src), "\n")
	runes := make([][]rune, len(lines))
	for i, l := range lines {
		runes[i] = []rune(l)
	}

	var patches []yamlPatch
	if !collectYamlPatches(root, orig, next, false, true, runes, &patches) || len(patches) == 0 {
		return nil, false
	}

	sort.Slice(patches, func(i, j int) bool {
		if patches[i].line != patches[j].line {
			return patches[i].line > patches[j].line
		}
		return patches[i].start > patches[j].start
	})
	for _, p := range patches {
		l := runes[p.line]
		updated := make([]rune, 0, len(l)+len(p.text))
		updated = append(updated, l[:p.start]...)
		updated = append(updated, []rune(p.text)...)
		updated = append(updated, l[p.end:]...)
		runes[p.line] = updated
	}
	for i := range lines {
		lines[i] = string(runes[i])
	}
	out := []byte(strings.Join(lines, "\n"))
	if !yamlDecodesTo(out, next) {
		return nil, false
	}
	return out, true
}

func collectYamlPatches(n *yaml.Node, orig, next any, inFlow, root bool, lines [][]rune, patches *[]yamlPatch) bool {
	if reflect.DeepEqual(orig, next) {
		return true
	}
	inFlow = inFlow || n.Style&yaml.FlowStyle != 0

	switch n.Kind {
	case yaml.MappingNode:
		nextMap, ok := next.(map[string]any)
		if !ok {
			return false
		}
		origMap, _ := orig.(map[string]any)
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := yamlKey(n.Content[i], root)
			seen[k] = true
			nv, ok := nextMap[k]
			if !ok {
				continue
			}
			if !collectYamlPatches(n.Content[i+1], origMap[k], nv, inFlow, false, lines, patches) {
				return false
			}
		}
		for k, nv := range nextMap {
			if seen[k] {
				continue
			}
			if ov, ok := origMap[k]; !ok || !reflect.DeepEqual(ov, nv) {
				return false
			}
		}
		return true
	case yaml.SequenceNode:
		nextArr, ok := next.([]any)
		origArr, _ := orig.([]any)
		if !ok || len(nextArr) != len(n.Content) || len(origArr) != len(n.Content) {
			return false
		}
		for i, c := range n.Content {
			if !collectYamlPatches(c, origArr[i], nextArr[i], inFlow, false, lines, patches) {
				return false
			}
		}
		return true
	case yaml.ScalarNode:
		if inFlow {
			return false
		}
		p, ok := scalarPatch(n, next, lines)
		if !ok {
			return false
		}
		*patches = append(*patches, p)
		return true
	default:
		return false
	}
}

func scalarPatch(n *yaml.Node, v any, lines [][]rune) (yamlPatch, bool) {
	line, start := n.Line-1, n.Column-1
	if line < 0 || line >= len(lines) || start < 0 || start >= len(lines[line]) || n.Anchor != "" {
		return yamlPatch{}, false
	}
	l := lines[line]

	var end int
	switch n.Style {
	case 0:
		end = len(l)
		for i := start; i < len(l); i++ {
			if l[i] == '#' && i > start && (l[i-1] == ' ' || l[i-1] == '\t') {
				end = i
				break
			}
		}
		for end > start && (l[end-1] == ' ' || l[end-1] == '\t' || l[end-1] == '\r') {
			end--
		}
		if string(l[start:end]) != n.Value {
			return yamlPatch{}, false
		}
	case yaml.DoubleQuotedStyle:
		if l[start] != '"' {
			return yamlPatch{}, false
		}
		end = -1
		for i := start + 1; i < len(l); i++ {
			if l[i] == '\\' {
				i++
				continue
			}
			if l[i] == '"' {
				end = i + 1
				break
			}
		}
		if end < 0 {
			return yamlPatch{}, false
		}
	case yaml.SingleQuotedStyle:
		if l[start] != '\'' {
			return yamlPatch{}, false
		}
		end = -1
		for i := start + 1; i < len(l); i++ {
			if l[i] == '\'' {
				if i+1 < len(l) && l[i+1] == '\'' {
					i++
					continue
				}
				end = i + 1
				break
			}
		}
		if end < 0 {
			return yamlPatch{}, false
		}
	default:
		return yamlPatch{}, false
	}

	text, ok := renderYamlScalar(n, v)
	if !ok {
		return yamlPatch{}, false
	}
	return yamlPatch{line: line, start: start, end: end, text: text}, true
}

func renderYamlScalar(n *yaml.Node, v any) (string, bool) {
	s := &yaml.Node{Kind: yaml.ScalarNode}
	switch typed := v.(type) {
	case string:
		s.Tag, s.Value = "!!str", typed
		if n.ShortTag() == "!!str" {
			s.Style = n.Style
		}
	case bool:
		s.Tag, s.Value = "!!bool", fmt.Sprint(typed)
	case json.Number:
		s.Tag, s.Value = "!!int", typed.String()
		if strings.ContainsAny(typed.String(), ".eE") {
			s.Tag = "!!float"
		}
	case nil:
		s.Tag, s.Value = "!!null", "null"
	default:
		return "", false
	}
	out, err := yaml.Marshal(s)
	if err != nil {
		return "", false
	}
	text := strings.TrimSuffix(string(out), "\n")
	if strings.Contains(text, "\n") {
		return "", false
	}
	return text, true
}

func mergeYamlNode(n *yaml.Node, orig, next any, root bool) {
	if reflect.DeepEqual(orig, next) {
		return
	}

	switch nextTyped := next.(type) {
	case map[string]any:
		if n.Kind == yaml.MappingNode {
			origMap, _ := orig.(map[string]any)
			seen := make(map[string]bool, len(n.Content)/2)
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := yamlKey(n.Content[i], root)
				seen[k] = true
				if nv, ok := nextTyped[k]; ok {
					mergeYamlNode(n.Content[i+1], origMap[k], nv, false)
				}
			}
			var added []string
			for k, nv := range nextTyped {
				if seen[k] {
					continue
				}
				if ov, ok := origMap[k]; !ok || !reflect.DeepEqual(ov, nv) {
					added = append(added, k)
				}
			}
			sort.Strings(added)
			for _, k := range added {
				n.Content = append(n.Content,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
					buildYamlNode(nextTyped[k]))
			}
			return
		}
	case []any:
		if n.Kind == yaml.SequenceNode {
			origArr, _ := orig.([]any)
			for i, nv := range nextTyped {
				if i < len(n.Content) {
					var ov any
					if i < len(origArr) {
						ov = origArr[i]
					}
					mergeYamlNode(n.Content[i], ov, nv, false)
				} else {
					n.Content = append(n.Content, buildYamlNode(nv))
				}
			}
			if len(n.Content) > len(nextTyped) {
				n.Content = n.Content[:len(nextTyped)]
			}
			return
		}
	}

	replacement := buildYamlNode(next)
	replacement.HeadComment, replacement.LineComment, replacement.FootComment = n.HeadComment, n.LineComment, n.FootComment
	if n.Kind == yaml.ScalarNode && replacement.Kind == yaml.ScalarNode &&
		n.ShortTag() == "!!str" && replacement.ShortTag() == "!!str" {
		replacement.Style = n.Style
	}
	*n = *replacement
}

func buildYamlNode(v any) *yaml.Node {
	n := &yaml.Node{}
	if err := n.Encode(normalizeNumbers(copyJsonValue(v))); err != nil {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(v)}
	}
	return n
}

func copyJsonValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(typed))
		for k, item := range typed {
			cp[k] = copyJsonValue(item)
		}
		return cp
	case []any:
		cp := make([]any, len(typed))
		for i, item := range typed {
			cp[i] = copyJsonValue(item)
		}
		return cp
	default:
		return v
	}
}

func detectYamlIndent(src []byte) int {
	indent := 0
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.TrimSpace(trimmed) == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if n := len(line) - len(trimmed); n > 0 && (indent == 0 || n < indent) {
			indent = n
		}
	}
	if indent < 2 || indent > 8 {
		return 2
	}
	return indent
}
