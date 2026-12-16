package parser

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"reflect"
	"strconv"
	"strings"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/beevik/etree"
	"github.com/magiconair/properties"
	"github.com/pelletier/go-toml/v2"
	"gopkg.in/ini.v1"

	"github.com/pterodactyl/wings/config"
)

// ConfigFile is the file handle interface required by ConfigurationFile.Parse.
type ConfigFile interface {
	io.ReadWriteSeeker
	Stat() (fs.FileInfo, error)
	Truncate(size int64) error
	Name() string
}

// The file parsing options that are available for a server configuration file.
const (
	File       = "file"
	Yaml       = "yaml"
	Properties = "properties"
	Ini        = "ini"
	Json       = "json"
	Xml        = "xml"
	Toml       = "toml"
)

// ValueType identifies the JSON scalar type of a ReplaceValue.
type ValueType int

const (
	ValueUnknown ValueType = iota
	ValueString
	ValueNumber
	ValueBoolean
	ValueNull
)

// maxTextScanTokenSize bounds how large a single line the "file" parser will buffer.
const maxTextScanTokenSize = 64 * 1024 * 1024

// maxConfigFileSize caps how large a configuration file we'll attempt to parse.
const maxConfigFileSize = 64 * 1024 * 1024

// maxXMLDepth is the deepest element nesting of an XML configuration file that
// is rewritten. Real configuration files are far shallower than this.
const maxXMLDepth = 512

// xmlDepth returns the element nesting depth of the tree rooted at root.
func xmlDepth(root *etree.Element) int {
	if root == nil {
		return 0
	}
	type frame struct {
		e *etree.Element
		d int
	}
	stack := []frame{{root, 1}}
	depth := 0
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if f.d > depth {
			depth = f.d
		}
		for _, c := range f.e.ChildElements() {
			stack = append(stack, frame{c, f.d + 1})
		}
	}
	return depth
}

type ReplaceValue struct {
	raw       []byte // original JSON token bytes (e.g. `"foo"`, `42`, `true`, `null`)
	str       string // unescaped string value for ValueString
	valueType ValueType
}

func parseReplaceValue(raw json.RawMessage) (ReplaceValue, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ReplaceValue{valueType: ValueUnknown}, nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ReplaceValue{}, err
		}
		// Keep raw unquoted contents (matching historical Value() semantics).
		return ReplaceValue{raw: trimmed[1 : len(trimmed)-1], str: s, valueType: ValueString}, nil
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return ReplaceValue{}, err
		}
		return ReplaceValue{raw: trimmed, valueType: ValueBoolean}, nil
	case 'n':
		if bytes.Equal(trimmed, []byte("null")) {
			return ReplaceValue{raw: trimmed, valueType: ValueNull}, nil
		}
		return ReplaceValue{}, errors.New("parser: invalid null token in replace_with")
	default:
		if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
			var n json.Number
			if err := json.Unmarshal(trimmed, &n); err != nil {
				return ReplaceValue{}, err
			}
			return ReplaceValue{raw: trimmed, valueType: ValueNumber}, nil
		}
		return ReplaceValue{raw: trimmed, valueType: ValueUnknown}, nil
	}
}

// Value returns the raw bytes of the replacement (without surrounding JSON quotes
// for strings).
func (cv *ReplaceValue) Value() []byte {
	return cv.raw
}

// Type returns the underlying JSON scalar type for the Value field.
func (cv *ReplaceValue) Type() ValueType {
	return cv.valueType
}

// String returns the replacement value as a decoded Go string.
func (cv *ReplaceValue) String() string {
	switch cv.Type() {
	case ValueString:
		return cv.str
	case ValueNull:
		return "<nil>"
	case ValueBoolean, ValueNumber:
		return string(cv.raw)
	default:
		return "<invalid>"
	}
}

// Bytes returns the decoded bytes of the replacement value.
func (cv *ReplaceValue) Bytes() []byte {
	switch cv.Type() {
	case ValueString:
		return []byte(cv.str)
	case ValueNull:
		return []byte("<nil>")
	case ValueBoolean, ValueNumber:
		return cv.raw
	default:
		return []byte("<invalid>")
	}
}

type ConfigurationParser string

func (cp ConfigurationParser) String() string {
	return string(cp)
}

// ConfigurationFile defines a configuration file for the server startup. These
// will be looped over and modified before the server finishes booting.
type ConfigurationFile struct {
	FileName string                         `json:"file"`
	Parser   ConfigurationParser            `json:"parser"`
	Replace  []ConfigurationFileReplacement `json:"replace"`

	// Tracks Wings' configuration so that we can quickly get values
	// out of it when variables request it.
	configuration []byte
}

// UnmarshalJSON is a custom unmarshaler for configuration files. If there is an
// error while parsing out the replacements, don't fail the entire operation,
// just log a global warning so someone can find the issue, and return an empty
// array of replacements.
func (f *ConfigurationFile) UnmarshalJSON(data []byte) error {
	var m map[string]*json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	for _, key := range []string{"file", "parser", "replace"} {
		if m[key] == nil {
			return errors.Errorf("parser: configuration file is missing the %q field", key)
		}
	}

	if err := json.Unmarshal(*m["file"], &f.FileName); err != nil {
		return err
	}

	if err := json.Unmarshal(*m["parser"], &f.Parser); err != nil {
		return err
	}

	if err := json.Unmarshal(*m["replace"], &f.Replace); err != nil {
		log.WithField("file", f.FileName).WithField("error", err).Warn("failed to unmarshal configuration file replacement")

		f.Replace = []ConfigurationFileReplacement{}
	}

	return nil
}

// scalarString decodes a JSON scalar (string, number, boolean, or null) as text.
// The Panel encodes numeric keys such as "25565" as JSON numbers.
func scalarString(raw json.RawMessage, key string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		return s, nil
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return "", err
		}
		return string(trimmed), nil
	default:
		if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
			var n json.Number
			if err := json.Unmarshal(trimmed, &n); err != nil {
				return "", err
			}
			return string(trimmed), nil
		}
		return "", errors.New("parser: " + key + " must be a string, number, or boolean")
	}
}

type ConfigurationFileReplacement struct {
	Match       string       `json:"match"`
	IfValue     string       `json:"if_value"`
	ReplaceWith ReplaceValue `json:"replace_with"`
}

// UnmarshalJSON decodes a single find/replace configuration entry.
func (cfr *ConfigurationFileReplacement) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	matchRaw, ok := fields["match"]
	if !ok {
		return errors.New("parser: replacement is missing the \"match\" field")
	}
	m, err := scalarString(matchRaw, "match")
	if err != nil {
		return err
	}
	cfr.Match = m

	if ifRaw, ok := fields["if_value"]; ok {
		iv, err := scalarString(ifRaw, "if_value")
		if err != nil {
			return err
		}
		cfr.IfValue = iv
	}

	rwRaw, ok := fields["replace_with"]
	if !ok {
		// Fallback to the legacy "value" key for older eggs.
		rwRaw, ok = fields["value"]
		if !ok {
			return errors.New("parser: replacement is missing the \"replace_with\" field")
		}
	}

	rv, err := parseReplaceValue(rwRaw)
	if err != nil {
		return err
	}
	cfr.ReplaceWith = rv

	return nil
}

type templatableConfig struct {
	Docker struct {
		Interface string `json:"interface"`
		Network   struct {
			Interface string `json:"interface"`
		} `json:"network"`
	} `json:"docker"`
}

func newTemplatableConfig(c *config.Configuration) templatableConfig {
	var t templatableConfig
	t.Docker.Interface = c.Docker.Network.Interface
	t.Docker.Network.Interface = c.Docker.Network.Interface
	return t
}

// Parse parses a given configuration file and updates all the values within
// as defined in the API response from the Panel.
func (f *ConfigurationFile) Parse(file ConfigFile) error {
	// Refuse to parse files larger than the cap. Every parser below buffers the
	// whole file in memory, and the contents are untrusted server-owned input, so
	// this guards the daemon against being OOM'd by an oversized config. The
	// server is still free to boot with the file as-is; we just don't rewrite it.
	if info, err := file.Stat(); err != nil {
		return err
	} else if info.Size() > maxConfigFileSize {
		return errors.Errorf("parser: refusing to parse configuration file %q: size %d exceeds limit of %d bytes", file.Name(), info.Size(), maxConfigFileSize)
	}

	if mb, err := json.Marshal(newTemplatableConfig(config.Get())); err != nil {
		return err
	} else {
		f.configuration = mb
	}

	switch f.Parser {
	case Properties:
		return f.parsePropertiesFile(file)
	case File:
		return f.parseTextFile(file)
	case Yaml, "yml":
		return f.parseYamlFile(file)
	case Json:
		return f.parseJsonFile(file)
	case Ini:
		return f.parseIniFile(file)
	case Xml:
		return f.parseXmlFile(file)
	case Toml:
		return f.parseTomlFile(file)
	}
	return nil
}

// Parses an xml file.
func (f *ConfigurationFile) parseXmlFile(file ConfigFile) error {
	doc := etree.NewDocument()
	if _, err := doc.ReadFrom(io.LimitReader(file, maxConfigFileSize)); err != nil {
		return err
	}
	// The server still boots with the file as it is, the same as for files over
	// the size limit.
	if depth := xmlDepth(doc.Root()); depth > maxXMLDepth {
		return errors.Errorf("parser: refusing to parse configuration file %q: element nesting depth %d exceeds limit of %d", file.Name(), depth, maxXMLDepth)
	}

	if doc.Root() == nil {
		doc.CreateProcInst("xml", `version="1.0" encoding="utf-8"`)
	}

	for i, replacement := range f.Replace {
		value, err := f.LookupConfigurationValue(replacement)
		if err != nil {
			return err
		}

		if i == 0 && doc.Root() == nil {
			parts := strings.SplitN(replacement.Match, ".", 2)
			doc.SetRoot(doc.CreateElement(parts[0]))
		}

		path := "./" + strings.ReplaceAll(replacement.Match, ".", "/")
		compiledPath, err := etree.CompilePath(path)
		if err != nil {
			return errors.Wrap(err, "parser: invalid xml match path")
		}

		if !strings.Contains(path, "*") {
			parts := strings.Split(replacement.Match, ".")
			element := doc.Root()
			for _, tag := range parts[1:] {
				tagPath, err := etree.CompilePath(tag)
				if err != nil {
					return errors.Wrap(err, "parser: invalid xml element path")
				}
				if e := element.FindElementPath(tagPath); e == nil {
					element = element.CreateElement(tag)
				} else {
					element = e
				}
			}
		}

		for _, element := range doc.FindElementsPath(compiledPath) {
			if xmlValueMatchRegex.MatchString(value) {
				k := xmlValueMatchRegex.ReplaceAllString(value, "$1")
				v := xmlValueMatchRegex.ReplaceAllString(value, "$2")

				element.CreateAttr(k, v)
			} else {
				element.SetText(value)
			}
		}
	}

	doc.Indent(2)

	buf := &limitedBuffer{limit: maxConfigFileSize}
	if _, err := doc.WriteTo(buf); err != nil {
		return err
	}
	return rewrite(file, buf.Bytes())
}

// limitedBuffer caps buffered writes to limit bytes so serialized output cannot
// grow without bound.
type limitedBuffer struct {
	bytes.Buffer
	limit int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if int64(b.Len())+int64(len(p)) > b.limit {
		return 0, errors.New("parser: serialized configuration exceeds maximum allowed size")
	}
	return b.Buffer.Write(p)
}

// Parses an ini file.
func (f *ConfigurationFile) parseIniFile(file ConfigFile) error {
	cfg, err := ini.Load(io.NopCloser(io.LimitReader(file, maxConfigFileSize)))
	if err != nil {
		return err
	}

	for _, replacement := range f.Replace {
		var (
			path         []string
			bracketDepth int
			v            []int32
		)
		for _, c := range replacement.Match {
			switch c {
			case '[':
				bracketDepth++
			case ']':
				bracketDepth--
			case '.':
				if bracketDepth > 0 || len(path) == 1 {
					v = append(v, c)
					continue
				}
				path = append(path, string(v))
				v = v[:0]
			default:
				v = append(v, c)
			}
		}
		path = append(path, string(v))

		value, err := f.LookupConfigurationValue(replacement)
		if err != nil {
			return err
		}

		k := path[0]
		s := cfg.Section("")
		if len(path) == 2 {
			k = path[1]
			s = cfg.Section(path[0])
		}

		if s == nil {
			s, err = cfg.NewSection(path[0])
			if err != nil {
				return err
			}
		}

		if s.HasKey(k) {
			s.Key(k).SetValue(value)
		} else {
			if _, err := s.NewKey(k, value); err != nil {
				return err
			}
		}
	}

	var buf bytes.Buffer
	if _, err := cfg.WriteTo(&buf); err != nil {
		return err
	}
	return rewrite(file, buf.Bytes())
}

// Parses a json file updating any matching key/value pairs while preserving
// existing key order.
func (f *ConfigurationFile) parseJsonFile(file ConfigFile) error {
	b, err := io.ReadAll(io.LimitReader(file, maxConfigFileSize))
	if err != nil {
		return err
	}

	if len(bytes.TrimSpace(b)) == 0 {
		b = []byte("{}")
	}

	data, err := f.IterateOverJson(b)
	if err != nil {
		return err
	}

	var indented bytes.Buffer
	if err := json.Indent(&indented, data, "", "    "); err != nil {
		return err
	}
	return rewrite(file, indented.Bytes())
}

// Parses a yaml file and updates any matching key/value pairs while preserving
// comments, formatting, and key order wherever possible.
func (f *ConfigurationFile) parseYamlFile(file ConfigFile) error {
	b, err := io.ReadAll(io.LimitReader(file, maxConfigFileSize))
	if err != nil {
		return err
	}

	out, changed, err := f.updateYaml(b)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return rewrite(file, out)
}

// Parses a TOML file and updates matching key/value pairs.
func (f *ConfigurationFile) parseTomlFile(file ConfigFile) error {
	b, err := io.ReadAll(io.LimitReader(file, maxConfigFileSize))
	if err != nil {
		return err
	}

	orig := make(map[string]any)
	if len(bytes.TrimSpace(b)) > 0 {
		if err := toml.Unmarshal(b, &orig); err != nil {
			return err
		}
	}

	origJSON, err := json.Marshal(orig)
	if err != nil {
		return err
	}

	updatedJSON, err := f.IterateOverJson(origJSON)
	if err != nil {
		return err
	}

	origVal, err := decodeJsonValue(origJSON)
	if err != nil {
		return err
	}
	nextVal, err := decodeJsonValue(updatedJSON)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(origVal, nextVal) {
		return nil
	}

	out, err := toml.Marshal(normalizeNumbers(nextVal))
	if err != nil {
		return err
	}
	return rewrite(file, out)
}

// normalizeNumbers converts json.Number values in decoded JSON trees back to
// int64/float64 so YAML and TOML marshalers emit native numeric types instead
// of quoted strings.
func normalizeNumbers(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		for k, item := range typed {
			typed[k] = normalizeNumbers(item)
		}
		return typed
	case []any:
		for i, item := range typed {
			typed[i] = normalizeNumbers(item)
		}
		return typed
	case json.Number:
		s := typed.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i
			}
			if u, err := strconv.ParseUint(s, 10, 64); err == nil {
				return u
			}
		}
		if fl, err := strconv.ParseFloat(s, 64); err == nil {
			return fl
		}
		return s
	default:
		return v
	}
}

// Parses a text file using basic prefix find-and-replace.
func (f *ConfigurationFile) parseTextFile(file ConfigFile) error {
	b := bytes.NewBuffer(nil)
	s := bufio.NewScanner(io.LimitReader(file, maxConfigFileSize))
	s.Buffer(make([]byte, 0, 64*1024), maxTextScanTokenSize)
	var replaced bool
	for s.Scan() {
		line := s.Bytes()
		replaced = false
		for _, replace := range f.Replace {
			if !bytes.HasPrefix(line, []byte(replace.Match)) {
				continue
			}
			b.Write(replace.ReplaceWith.Bytes())
			replaced = true
		}
		if !replaced {
			b.Write(line)
		}
		b.WriteByte('\n')
		if b.Len() > maxConfigFileSize {
			return errors.Errorf("parser: refusing to write configuration file %q: result exceeds limit of %d bytes", file.Name(), maxConfigFileSize)
		}
	}
	if err := s.Err(); err != nil {
		return errors.Wrap(err, "parser: failed to scan text file for configuration update")
	}

	return rewrite(file, b.Bytes())
}

// parsePropertiesFile parses a properties file and updates the values within it.
func (f *ConfigurationFile) parsePropertiesFile(file ConfigFile) error {
	b, err := io.ReadAll(io.LimitReader(file, maxConfigFileSize))
	if err != nil {
		return err
	}

	s := bytes.NewBuffer(nil)
	scanner := bufio.NewScanner(bytes.NewReader(b))
	for scanner.Scan() {
		text := scanner.Bytes()
		if len(text) > 0 && text[0] != '#' {
			break
		}
		s.Write(text)
		s.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return errors.WithStackIf(err)
	}

	l := &properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
	p, err := l.LoadBytes(b)
	if err != nil {
		return errors.Wrap(err, "parser: could not load properties file for configuration update")
	}

	for _, replace := range f.Replace {
		data, err := f.LookupConfigurationValue(replace)
		if err != nil {
			return errors.Wrap(err, "parser: failed to lookup configuration value")
		}

		v, ok := p.Get(replace.Match)
		if replace.IfValue != "" && (!ok || v != replace.IfValue) {
			continue
		}

		if _, _, err := p.Set(replace.Match, data); err != nil {
			return errors.Wrap(err, "parser: failed to set replacement value")
		}
	}

	for _, key := range p.Keys() {
		value, ok := p.Get(key)
		if !ok {
			continue
		}
		s.WriteString(key + "=" + strings.Trim(strconv.QuoteToASCII(value), "\"") + "\n")
	}

	return rewrite(file, s.Bytes())
}

// sizeChecker is implemented by files whose size counts against a disk limit.
type sizeChecker interface {
	// CheckSize returns an error if the file cannot grow to size bytes.
	CheckSize(size int64) error
}

// rewrite replaces the contents of file with data. The file is left unchanged if
// data is too large, or would not fit in the disk space the file may use.
func rewrite(file ConfigFile, data []byte) error {
	if len(data) > maxConfigFileSize {
		return errors.Errorf("parser: refusing to write configuration file %q: result exceeds limit of %d bytes", file.Name(), maxConfigFileSize)
	}
	if c, ok := file.(sizeChecker); ok {
		if err := c.CheckSize(int64(len(data))); err != nil {
			return err
		}
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return errors.Wrap(err, "parser: failed to write configuration file to disk")
	}
	return nil
}
