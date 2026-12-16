package parser

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ErrNotFound is returned when a conditional regex replacement targets a path
// that does not exist in the document.
var ErrNotFound = errors.Sentinel("parser: path not found")

// Regex to match {{ config.$1 }} placeholders resolved against the templatable
// subset of Wings' configuration.
var configMatchRegex = regexp.MustCompile(`{{\s?config\.([\w.-]+)\s?}}`)

// Regex to support modifying XML inline attribute data, e.g. [value='testing'].
var xmlValueMatchRegex = regexp.MustCompile(`^\[([\w]+)='(.*)'\]$`)

// Regex matching array element syntax such as "servers[0]" or "servers[0].host".
var checkForArrayElement = regexp.MustCompile(`^([^\[\]]+)\[([\d]+)](\..+)?$`)

// toSnakeCase converts camelCase, PascalCase, or kebab-case identifiers to
// snake_case for looking up JSON config keys.
func toSnakeCase(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	runes := []rune(s)
	for i, r := range runes {
		if r == '-' || r == ' ' {
			if b.Len() > 0 {
				b.WriteByte('_')
			}
			continue
		}
		if unicode.IsUpper(r) {
			if i > 0 && runes[i-1] != '_' && runes[i-1] != '-' && runes[i-1] != ' ' &&
				(unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// getKeyValue converts value to a bool, int, or string matching the replacement's type.
func (cfr *ConfigurationFileReplacement) getKeyValue(value string) any {
	if cfr.ReplaceWith.Type() == ValueBoolean {
		v, _ := strconv.ParseBool(value)
		return v
	}
	if v, err := strconv.Atoi(value); err == nil {
		return v
	}
	return value
}

// normalizeJSONPath converts bracket array notation like "servers[0].host" into
// gjson/sjson dot-index notation ("servers.0.host").
func normalizeJSONPath(path string) string {
	matches := checkForArrayElement.FindStringSubmatch(path)
	if len(matches) < 3 {
		return path
	}
	out := matches[1] + "." + matches[2]
	if len(matches) == 4 && matches[3] != "" {
		out += matches[3]
	}
	return out
}

// escapeGJSONKey escapes special gjson/sjson path characters in a single object key.
func escapeGJSONKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for i := 0; i < len(k); i++ {
		switch k[i] {
		case '.', '*', '?', ':', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(k[i])
	}
	return b.String()
}

// IterateOverJson applies all configured replacements to a JSON document while
// preserving key order and supporting wildcards (foo.*.bar), array indices
// (foo[0].bar), and exact or regex if_value guards.
func (f *ConfigurationFile) IterateOverJson(data []byte) ([]byte, error) {
	if !json.Valid(data) {
		return nil, errors.New("parser: invalid JSON configuration document")
	}

	out := append([]byte(nil), data...)
	for _, v := range f.Replace {
		value, err := f.LookupConfigurationValue(v)
		if err != nil {
			return nil, err
		}

		if strings.Contains(v.Match, ".*") {
			parts := strings.SplitN(v.Match, ".*", 2)
			parentPath := normalizeJSONPath(strings.Trim(parts[0], "."))
			childPath := strings.Trim(parts[1], ".")

			parent := gjson.GetBytes(out, parentPath)
			if !parent.Exists() {
				continue
			}

			var keys []string
			if parent.IsArray() {
				idx := 0
				parent.ForEach(func(_, _ gjson.Result) bool {
					keys = append(keys, strconv.Itoa(idx))
					idx++
					return true
				})
			} else if parent.IsObject() {
				parent.ForEach(func(k, _ gjson.Result) bool {
					keys = append(keys, escapeGJSONKey(k.String()))
					return true
				})
			}

			for _, key := range keys {
				fullPath := parentPath + "." + key
				if childPath != "" {
					fullPath += "." + childPath
				}
				next, err := v.SetAtPathway(out, fullPath, value)
				if err != nil {
					if errors.Is(err, ErrNotFound) {
						continue
					}
					return nil, errors.WithMessage(err, "failed to set config value of wildcard child")
				}
				out = next
			}
			continue
		}

		next, err := v.SetAtPathway(out, v.Match, value)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, errors.WithMessage(err, "unable to set config value at pathway: "+v.Match)
		}
		out = next
	}

	return out, nil
}

// setValueAtPath sets value at path in JSON bytes, handling array index notation
// such as "servers[0].host" (creating the array when index 0 is missing).
func setValueAtPath(doc []byte, path string, value any) ([]byte, error) {
	matches := checkForArrayElement.FindStringSubmatch(path)
	if len(matches) < 3 {
		return sjson.SetBytes(doc, path, value)
	}

	idx, _ := strconv.Atoi(matches[2])
	arrPath := matches[1]
	existing := gjson.GetBytes(doc, arrPath)
	if !existing.Exists() || !existing.IsArray() {
		if idx != 0 {
			return nil, errors.New("parser: array element out of bounds or missing at path: " + path)
		}
		var initVal any = []any{nil}
		if len(matches) == 4 && matches[3] != "" {
			initVal = []any{map[string]any{}}
		}
		var err error
		doc, err = sjson.SetBytes(doc, arrPath, initVal)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to create empty array for missing element")
		}
	}

	return sjson.SetBytes(doc, normalizeJSONPath(path), value)
}

// SetAtPathway sets value at path in JSON doc, honoring IfValue exact and regex
// conditions.
func (cfr *ConfigurationFileReplacement) SetAtPathway(doc []byte, path string, value string) ([]byte, error) {
	if cfr.IfValue == "" {
		return setValueAtPath(doc, path, cfr.getKeyValue(value))
	}

	lookupPath := normalizeJSONPath(path)
	cur := gjson.GetBytes(doc, lookupPath)

	if strings.HasPrefix(cfr.IfValue, "regex:") {
		if !cur.Exists() {
			return doc, ErrNotFound
		}
		r, err := regexp.Compile(strings.TrimPrefix(cfr.IfValue, "regex:"))
		if err != nil {
			log.WithFields(log.Fields{"if_value": strings.TrimPrefix(cfr.IfValue, "regex:"), "error": err}).
				Warn("configuration if_value using invalid regexp, cannot perform replacement")
			return doc, nil
		}
		v := resultPlainText(cur)
		if r.MatchString(v) {
			return setValueAtPath(doc, path, r.ReplaceAllString(v, value))
		}
		return doc, nil
	}

	if cur.Exists() && resultPlainText(cur) != cfr.IfValue {
		return doc, nil
	}

	return setValueAtPath(doc, path, cfr.getKeyValue(value))
}

func resultPlainText(r gjson.Result) string {
	if r.Type == gjson.String {
		return r.Str
	}
	return r.Raw
}

// LookupConfigurationValue resolves {{config.<path>}} placeholders against the
// templatable subset of Wings' configuration.
func (f *ConfigurationFile) LookupConfigurationValue(cfr ConfigurationFileReplacement) (string, error) {
	if cfr.ReplaceWith.Type() != ValueString || !configMatchRegex.Match(cfr.ReplaceWith.Value()) {
		return cfr.ReplaceWith.String(), nil
	}

	huntPath := configMatchRegex.ReplaceAllString(
		configMatchRegex.FindString(cfr.ReplaceWith.String()), "$1",
	)

	segments := strings.Split(huntPath, ".")
	for i, seg := range segments {
		segments[i] = toSnakeCase(seg)
	}

	res := gjson.GetBytes(f.configuration, strings.Join(segments, "."))
	if !res.Exists() {
		log.WithFields(log.Fields{"path": segments, "filename": f.FileName}).Debug("attempted to load a configuration value that does not exist")
		return cfr.ReplaceWith.String(), nil
	}

	// Only substitute scalar values, not whole objects or arrays.
	if res.IsObject() || res.IsArray() {
		return cfr.ReplaceWith.String(), nil
	}

	return configMatchRegex.ReplaceAllString(cfr.ReplaceWith.String(), resultPlainText(res)), nil
}
