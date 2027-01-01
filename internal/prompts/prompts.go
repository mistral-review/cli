// Package prompts implements the CLI side of the customized worker review
// prompt contract approved in mistral-review/workflow issue #12 (worker PR
// #13, merge 06a735bbd226d0b3b9aab539b088c456c75f6549) and tracked by
// mistral-review/cli issue #26.
//
// The validation rules mirror apps/worker/src/worker/prompts.py of that
// workflow SHA exactly, so a template accepted by the CLI is interpreted
// identically by the worker and the release packager:
//
//   - the manifest must be strict UTF-8 JSON with schemaVersion 1, a positive
//     maxChars no greater than 100000, exactly the general/security modes,
//     the exact default/override paths, and exactly the two placeholders per
//     mode; unknown keys, duplicate keys and redirecting paths are rejected;
//   - a template must be a regular file, not a symlink, with valid UTF-8 and
//     non-whitespace content;
//   - CRLF and CR line endings are normalized to LF before validation,
//     rendering and hashing;
//   - normalized content is limited by the manifest's maxChars (counted in
//     characters, not bytes); tabs are allowed while NUL and other control
//     characters are rejected with line and column information;
//   - identifier-style placeholders must be exactly {{REVIEW_MODE}} or
//     {{BOT_NAME}}; non-identifier uses such as {{ .Values.image }} remain
//     literal;
//   - obvious credential patterns are rejected without printing the matched
//     material.
//
// Defaults and the manifest are only ever read from a SHA256-verified,
// extracted worker release archive (see release.go); overlays are only ever
// written into such a verified extraction, immediately before a deploy.
package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// SchemaVersion is the only accepted prompt manifest schema version.
	SchemaVersion = 1
	// AbsoluteMaxChars is the largest maxChars a manifest may declare.
	AbsoluteMaxChars = 100000
	// ManifestPath is the manifest location inside the release archive.
	ManifestPath = "prompts/manifest.json"

	// ModeGeneral is the general review mode.
	ModeGeneral = "general"
	// ModeSecurity is the security review mode.
	ModeSecurity = "security"
)

// Modes lists the supported review modes in canonical order.
var Modes = []string{ModeGeneral, ModeSecurity}

// DefaultPaths maps each mode to its built-in default template path inside
// the release archive. These exact values are enforced by the manifest
// contract; a modified manifest cannot redirect reads or writes.
var DefaultPaths = map[string]string{
	ModeGeneral:  "prompts/review.md",
	ModeSecurity: "prompts/security.md",
}

// OverridePaths maps each mode to its deployment-local override path. These
// are the ONLY paths the CLI ever writes, and only into a verified extracted
// release directory immediately before a deploy.
var OverridePaths = map[string]string{
	ModeGeneral:  "prompts/custom/review.md",
	ModeSecurity: "prompts/custom/security.md",
}

// AllowedPlaceholders lists the exact placeholders a template may use.
var AllowedPlaceholders = []string{"REVIEW_MODE", "BOT_NAME"}

// ContractError reports a manifest or template contract violation. Its
// message format mirrors the worker's PromptContractError:
// "source", "source:line" or "source:line:column" followed by ": " and the
// message. Matched credential material is never included.
type ContractError struct {
	Source string
	Line   int // 0 when no line information is available
	Column int // 0 when no column information is available
	Msg    string
}

func (e *ContractError) Error() string {
	loc := e.Source
	if e.Line > 0 {
		loc = fmt.Sprintf("%s:%d", loc, e.Line)
		if e.Column > 0 {
			loc = fmt.Sprintf("%s:%d", loc, e.Column)
		}
	}
	return loc + ": " + e.Msg
}

// fail builds a *ContractError.
func fail(source, msg string, line, column int) *ContractError {
	return &ContractError{Source: source, Line: line, Column: column, Msg: msg}
}

// ModeConfig describes one mode of a parsed manifest.
type ModeConfig struct {
	Default      string
	Override     string
	Placeholders []string
}

// Manifest is a strictly validated version-1 prompt manifest.
type Manifest struct {
	MaxChars int
	Modes    map[string]ModeConfig
}

// Mode returns the configuration of one mode, or an error for an unsupported
// mode name (mirroring the worker's _mode_config failure).
func (m *Manifest) Mode(mode string) (ModeConfig, error) {
	cfg, ok := m.Modes[mode]
	if !ok {
		return ModeConfig{}, fail(ManifestPath, fmt.Sprintf("unsupported review mode %q", mode), 0, 0)
	}
	return cfg, nil
}

// ValidMode reports whether mode is a supported review mode.
func ValidMode(mode string) bool {
	_, ok := DefaultPaths[mode]
	return ok
}

// duplicateKeyError reports a repeated JSON object key.
type duplicateKeyError struct{ key string }

func (e *duplicateKeyError) Error() string { return e.key }

// parseStrictJSON parses JSON like Python's json.loads with
// object_pairs_hook rejecting duplicate keys: duplicate keys are an error,
// numbers keep their literal form (json.Number) so int-vs-float type checks
// stay exact, and trailing data is refused.
func parseStrictJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("invalid JSON: trailing data")
		}
		return nil, err
	}
	return v, nil
}

func parseJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := map[string]any{}
		for dec.More() {
			ktok, kerr := dec.Token()
			if kerr != nil {
				return nil, kerr
			}
			key, ok := ktok.(string)
			if !ok {
				return nil, fmt.Errorf("invalid JSON: object key is not a string")
			}
			if _, dup := obj[key]; dup {
				return nil, &duplicateKeyError{key: key}
			}
			val, verr := parseJSONValue(dec)
			if verr != nil {
				return nil, verr
			}
			obj[key] = val
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return obj, nil
	case '[':
		var arr []any
		for dec.More() {
			val, verr := parseJSONValue(dec)
			if verr != nil {
				return nil, verr
			}
			arr = append(arr, val)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("invalid JSON: unexpected delimiter %q", string(delim))
	}
}

// jsonErrorLocation converts a *json.SyntaxError offset into a 1-based line
// and column over data.
func jsonErrorLocation(data []byte, offset int64) (line, column int) {
	line, column = 1, 1
	for i := int64(0); i < offset && i < int64(len(data)); i++ {
		if data[i] == '\n' {
			line++
			column = 1
		} else {
			column++
		}
	}
	return line, column
}

// expectObject checks that v is a JSON object with exactly the given keys,
// mirroring the worker's _expect_object.
func expectObject(v any, source, label string, keys []string) (map[string]any, error) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fail(source, label+" must be a JSON object", 0, 0)
	}
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	var missing, extra []string
	for k := range obj {
		if !want[k] {
			extra = append(extra, k)
		}
	}
	for _, k := range keys {
		if _, present := obj[k]; !present {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		var details []string
		if len(missing) > 0 {
			details = append(details, fmt.Sprintf("missing keys %v", sortedStrings(missing)))
		}
		if len(extra) > 0 {
			details = append(details, fmt.Sprintf("unknown keys %v", sortedStrings(extra)))
		}
		return nil, fail(source, fmt.Sprintf("%s has invalid schema (%s)", label, strings.Join(details, "; ")), 0, 0)
	}
	return obj, nil
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// strictInt checks that v is a JSON number in integer literal form (Python's
// type(x) is int rejects 1.0, "1" and true) and returns it as an int.
func strictInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if s == "" {
		return 0, false
	}
	start := 0
	if s[0] == '-' {
		start = 1
		if len(s) == 1 {
			return 0, false
		}
	}
	for i := start; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, false
	}
	return n, true
}

// ParseManifest strictly validates a version-1 prompt manifest, mirroring the
// worker's parse_manifest. source names the origin in error messages.
func ParseManifest(data []byte, source string) (*Manifest, error) {
	if source == "" {
		source = ManifestPath
	}
	if !utf8.Valid(data) {
		return nil, fail(source, fmt.Sprintf("is not valid UTF-8 (byte %d)", firstInvalidUTF8Offset(data)), 0, 0)
	}
	raw, err := parseStrictJSON(data)
	if err != nil {
		var dup *duplicateKeyError
		if errors.As(err, &dup) {
			return nil, fail(source, fmt.Sprintf("duplicate JSON key %q", dup.key), 0, 0)
		}
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			line, col := jsonErrorLocation(data, syn.Offset)
			return nil, fail(source, "invalid JSON: "+syn.Error(), line, col)
		}
		return nil, fail(source, "invalid JSON: "+err.Error(), 0, 0)
	}
	root, err := expectObject(raw, source, "manifest", []string{"schemaVersion", "maxChars", "modes"})
	if err != nil {
		return nil, err
	}
	schemaVersion, ok := strictInt(root["schemaVersion"])
	if !ok || schemaVersion != SchemaVersion {
		return nil, fail(source, fmt.Sprintf("schemaVersion must be %d", SchemaVersion), 0, 0)
	}
	maxChars, ok := strictInt(root["maxChars"])
	if !ok || maxChars < 1 || maxChars > AbsoluteMaxChars {
		return nil, fail(source, fmt.Sprintf("maxChars must be an integer between 1 and %d", AbsoluteMaxChars), 0, 0)
	}
	modesRaw, err := expectObject(root["modes"], source, "modes", Modes)
	if err != nil {
		return nil, err
	}
	manifest := &Manifest{MaxChars: maxChars, Modes: map[string]ModeConfig{}}
	for _, mode := range Modes {
		modeRaw, err := expectObject(modesRaw[mode], source, "modes."+mode, []string{"default", "override", "placeholders"})
		if err != nil {
			return nil, err
		}
		def, ok := modeRaw["default"].(string)
		if !ok || def != DefaultPaths[mode] {
			return nil, fail(source, fmt.Sprintf("modes.%s.default must be %q", mode, DefaultPaths[mode]), 0, 0)
		}
		ovr, ok := modeRaw["override"].(string)
		if !ok || ovr != OverridePaths[mode] {
			return nil, fail(source, fmt.Sprintf("modes.%s.override must be %q", mode, OverridePaths[mode]), 0, 0)
		}
		phRaw, ok := modeRaw["placeholders"].([]any)
		if !ok || len(phRaw) != len(AllowedPlaceholders) {
			return nil, fail(source, fmt.Sprintf("modes.%s.placeholders must contain exactly %v", mode, AllowedPlaceholders), 0, 0)
		}
		seen := map[string]bool{}
		for _, item := range phRaw {
			s, ok := item.(string)
			if !ok {
				return nil, fail(source, fmt.Sprintf("modes.%s.placeholders must contain exactly %v", mode, AllowedPlaceholders), 0, 0)
			}
			seen[s] = true
		}
		for _, allowed := range AllowedPlaceholders {
			if !seen[allowed] {
				return nil, fail(source, fmt.Sprintf("modes.%s.placeholders must contain exactly %v", mode, AllowedPlaceholders), 0, 0)
			}
		}
		manifest.Modes[mode] = ModeConfig{
			Default:      DefaultPaths[mode],
			Override:     OverridePaths[mode],
			Placeholders: append([]string(nil), AllowedPlaceholders...),
		}
	}
	return manifest, nil
}

// firstInvalidUTF8Offset returns the byte offset of the first invalid UTF-8
// sequence, mirroring Python's UnicodeDecodeError.start.
func firstInvalidUTF8Offset(data []byte) int {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size <= 1 {
			return i
		}
		i += size
	}
	return -1
}

// NormalizeTemplate normalizes CRLF and CR line endings to LF before
// validation, rendering and hashing (mirroring the worker's
// normalize_template).
func NormalizeTemplate(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// TemplateSHA256 returns the hex SHA256 of the normalized template text,
// mirroring the worker's template_sha256.
func TemplateSHA256(normalizedText string) string {
	sum := sha256.Sum256([]byte(normalizedText))
	return hex.EncodeToString(sum[:])
}

// isPythonSpace reports whether r is whitespace for Python's str.isspace()
// and re \s on str patterns: the Unicode White_Space property plus the
// 0x1C-0x1F information separators Python additionally treats as space.
func isPythonSpace(r rune) bool {
	if r >= 0x1C && r <= 0x1F {
		return true
	}
	return unicode.IsSpace(r)
}

// skipPythonSpace advances past the Python-whitespace characters starting at
// byte offset j and returns the new offset. It decodes full UTF-8 runes so
// multi-byte spaces are recognized exactly like the worker's Python re \s on
// str patterns; the input is already validated UTF-8 by ValidateTemplate.
func skipPythonSpace(text string, j int) int {
	for j < len(text) {
		r, size := utf8.DecodeRuneInString(text[j:])
		if !isPythonSpace(r) {
			break
		}
		j += size
	}
	return j
}

// isIdentStart / isIdentChar mirror the placeholder identifier class
// [A-Za-z_][A-Za-z0-9_]*.
func isIdentStart(b byte) bool {
	return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isIdentChar(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// secretPatterns mirror the worker's _SECRET_PATTERNS, in the same order.
// Matched material is never printed.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`-----BEGIN RSA PRIVATE KEY-----`),
	regexp.MustCompile(`-----BEGIN OPENSSH PRIVATE KEY-----`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
}

// ValidatedTemplate is the result of validating one template: its normalized
// text and the SHA256 of that normalized text.
type ValidatedTemplate struct {
	Text   string
	SHA256 string
}

// lineOfOffset returns the 1-based line number of the given byte offset,
// mirroring the worker's _line_number.
func lineOfOffset(text string, offset int) int {
	return strings.Count(text[:offset], "\n") + 1
}

// ValidateTemplate validates one template's raw bytes against the manifest
// for mode, mirroring the worker's validate_template_bytes. path names the
// template in error messages. The returned text is normalized (LF endings).
func ValidateTemplate(data []byte, path, mode string, manifest *Manifest) (*ValidatedTemplate, error) {
	modeCfg, err := manifest.Mode(mode)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, fail(path, fmt.Sprintf("is not valid UTF-8 (byte %d)", firstInvalidUTF8Offset(data)), 0, 0)
	}
	text := NormalizeTemplate(string(data))
	if n := utf8.RuneCountInString(text); n > manifest.MaxChars {
		return nil, fail(path, fmt.Sprintf("is too large (%d characters; maximum is %d)", n, manifest.MaxChars), 0, 0)
	}
	if strings.TrimFunc(text, isPythonSpace) == "" {
		return nil, fail(path, "must not be empty or whitespace-only", 0, 0)
	}

	// Control characters: reject Unicode category Cc except tab and newline,
	// with 1-based line and column counted in characters (mirroring the
	// worker's per-character loop).
	line, column := 1, 1
	for _, r := range text {
		if r == '\n' {
			line++
			column = 1
			continue
		}
		if r != '\t' && unicode.IsControl(r) {
			return nil, fail(path, "contains a forbidden control character", line, column)
		}
		column++
	}

	// Identifier-style placeholders: scan like the worker's regex
	// \{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\} with Python's \s class. A match
	// whose token is not exactly {{NAME}} (spaced forms) or whose NAME is not
	// allowed is an error at the line of the match start. Non-identifier uses
	// such as {{ .Values.image }} never match and remain literal. Whitespace
	// is skipped by decoding full UTF-8 characters: Python's \s matches
	// multi-byte Unicode spaces (e.g. U+00A0) on str patterns, so skipping
	// byte-wise would accept templates the worker rejects.
	for i := 0; i+1 < len(text); {
		if text[i] != '{' || text[i+1] != '{' {
			i++
			continue
		}
		j := skipPythonSpace(text, i+2)
		if j >= len(text) || !isIdentStart(text[j]) {
			i++
			continue
		}
		nameStart := j
		for j < len(text) && isIdentChar(text[j]) {
			j++
		}
		name := text[nameStart:j]
		j = skipPythonSpace(text, j)
		if j+1 >= len(text) || text[j] != '}' || text[j+1] != '}' {
			i++
			continue
		}
		token := text[i : j+2]
		allowed := false
		for _, p := range modeCfg.Placeholders {
			if name == p {
				allowed = true
				break
			}
		}
		if token != "{{"+name+"}}" || !allowed {
			return nil, fail(path, fmt.Sprintf("unsupported placeholder %q; allowed exact placeholders are %v", token, modeCfg.Placeholders), lineOfOffset(text, i), 0)
		}
		i = j + 2
	}

	// Credential patterns: reject without printing the matched material.
	for _, pattern := range secretPatterns {
		if loc := pattern.FindStringIndex(text); loc != nil {
			return nil, fail(path, "contains possible credential material; remove it before deploying", lineOfOffset(text, loc[0]), 0)
		}
	}

	return &ValidatedTemplate{Text: text, SHA256: TemplateSHA256(text)}, nil
}

// ReadRegularFile reads path as a regular, non-symlink file, mirroring the
// worker's _read_regular_bytes. source names the path in error messages.
func ReadRegularFile(path, source string) ([]byte, error) {
	if source == "" {
		source = path
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fail(source, "could not be read", 0, 0)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fail(source, "must be a regular file, not a symlink", 0, 0)
	}
	if !info.Mode().IsRegular() {
		return nil, fail(source, "must be a regular file", 0, 0)
	}
	//nolint:gosec // G304: path was just Lstat-validated as a regular non-symlink file; reading it is the function contract
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fail(source, "could not be read", 0, 0)
	}
	return data, nil
}

// LoadManifest reads and strictly parses the manifest from a verified
// extracted release directory.
func LoadManifest(workDir string) (*Manifest, error) {
	data, err := ReadRegularFile(filepath.Join(workDir, ManifestPath), ManifestPath)
	if err != nil {
		return nil, err
	}
	return ParseManifest(data, ManifestPath)
}

// LoadDefault reads and validates the built-in default template of mode from
// a verified extracted release directory. It returns the raw archive bytes
// (for byte-identical display) and the validated normalized form.
func LoadDefault(workDir, mode string, manifest *Manifest) (raw []byte, validated *ValidatedTemplate, err error) {
	cfg, err := manifest.Mode(mode)
	if err != nil {
		return nil, nil, err
	}
	raw, err = ReadRegularFile(filepath.Join(workDir, cfg.Default), cfg.Default)
	if err != nil {
		return nil, nil, err
	}
	validated, err = ValidateTemplate(raw, cfg.Default, mode, manifest)
	if err != nil {
		return nil, nil, err
	}
	return raw, validated, nil
}
