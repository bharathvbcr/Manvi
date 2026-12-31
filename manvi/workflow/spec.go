// Package workflow compiles capabilities and reduces execution events without
// importing a model provider, desktop driver, clock, or network client.
package workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

const SchemaVersion = 1
const SchemaVersionV2 = 2
const MaxArtifactBytes = 1 << 20
const MaxStructuredJSONBytes = 256 << 10
const MaxFileAttachmentBytes = 512 << 10

// AllowedFileMIMEType reports whether mime is on the file attachment allowlist.
func AllowedFileMIMEType(mime string) bool {
	return mime == "application/pdf"
}

// JSONData holds compact canonical JSON text for structured "object" and
// "array" values while keeping Value comparable with ==.
type JSONData string

// MarshalJSON writes raw JSON bytes for structured values.
func (j JSONData) MarshalJSON() ([]byte, error) {
	if j == "" {
		return []byte("null"), nil
	}
	if json.Valid([]byte(j)) {
		return []byte(j), nil
	}
	return json.Marshal(string(j))
}

// UnmarshalJSON validates and compacts a raw JSON object or array value.
func (j *JSONData) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*j = ""
		return nil
	}
	if len(trimmed) > MaxStructuredJSONBytes {
		return errors.New("structured JSON value exceeds maximum size")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return errors.New("invalid structured JSON value")
	}
	*j = JSONData(unescapeHTMLJSON(compact.String()))
	return nil
}

// unescapeHTMLJSON undoes the five \uXXXX escapes encoding/json adds to the
// output of a Marshaler (&, <, >, U+2028, U+2029). Without it a JSONData that
// was encoded and decoded is not equal to the one it came from, and Display
// would hand an application the escapes instead of the text.
func unescapeHTMLJSON(s string) string {
	if !strings.Contains(s, `\u`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		// Every backslash starts an escape here: the one it escapes is
		// consumed with it, so `\\u0026` stays a backslash and four digits.
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == 'u' && i+6 <= len(s) {
			switch strings.ToLower(s[i+2 : i+6]) {
			case "0026":
				b.WriteByte('&')
				i += 5
				continue
			case "003c":
				b.WriteByte('<')
				i += 5
				continue
			case "003e":
				b.WriteByte('>')
				i += 5
				continue
			case "2028":
				b.WriteString("\u2028")
				i += 5
				continue
			case "2029":
				b.WriteString("\u2029")
				i += 5
				continue
			}
		}
		b.WriteString(s[i : i+2])
		i++
	}
	return b.String()
}

// FileAttachment describes a bounded file parameter. Data carries base64 bytes
// on write and is cleared once persisted to a content-addressed blob store.
type FileAttachment struct {
	Filename string `json:"filename,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Data     string `json:"data,omitempty"`
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validAttachmentFilename(name string) bool {
	if name == "" || len(name) > 255 || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || strings.ContainsRune(name, 0) {
		return false
	}
	return true
}

// DecodeBytes decodes base64 Data and verifies byte bounds, PDF magic bytes,
// declared Size, and SHA-256 digest.
func (f FileAttachment) DecodeBytes() ([]byte, string, error) {
	if f.Data == "" {
		return nil, "", errors.New("file attachment data is empty")
	}
	raw, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil {
		return nil, "", errors.New("file attachment data is not valid base64")
	}
	if len(raw) == 0 || len(raw) > MaxFileAttachmentBytes {
		return nil, "", fmt.Errorf("file attachment exceeds %d byte limit", MaxFileAttachmentBytes)
	}
	if f.Size != 0 && f.Size != int64(len(raw)) {
		return nil, "", errors.New("file attachment size does not match data length")
	}
	if f.MIMEType == "application/pdf" && !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return nil, "", errors.New("file attachment does not have a valid PDF header")
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if f.SHA256 != "" && f.SHA256 != digest {
		return nil, "", errors.New("file attachment sha256 mismatch")
	}
	return raw, digest, nil
}

// Validate checks file attachment metadata and, when Data is present, its bytes.
func (f FileAttachment) Validate() error {
	if !validAttachmentFilename(f.Filename) {
		return errors.New("invalid file attachment filename")
	}
	if !AllowedFileMIMEType(f.MIMEType) {
		return fmt.Errorf("unsupported file attachment mime_type %q", f.MIMEType)
	}
	if f.Data != "" {
		if _, _, err := f.DecodeBytes(); err != nil {
			return err
		}
		return nil
	}
	if f.Size <= 0 || f.Size > MaxFileAttachmentBytes {
		return fmt.Errorf("file attachment size must be within 1..%d bytes", MaxFileAttachmentBytes)
	}
	if !isValidSHA256Hex(f.SHA256) {
		return errors.New("file attachment requires a valid lowercase sha256 digest")
	}
	return nil
}

// Schema version 2 adds five step kinds that are not UI actions, in two groups
// that differ in who decides whether they may run:
//
//   - IsOffDesktopStepKind: http_request and exec_script, bounded by the host's
//     off-desktop allowlists and dispatched as one "act".
//   - Step.IsScript: run_command, run_applescript and run_browser_script, judged
//     by the host's command policy and safety gate ("check_script") first.
//
// Schema version 1 refuses all five, and every field that belongs to them. A
// change effect waits for a person's approval in both groups.

// IsOffDesktopStepKind reports whether kind is a native off-desktop step kind
// introduced in schema_version 2.
func IsOffDesktopStepKind(kind string) bool {
	return kind == "http_request" || kind == "exec_script"
}

// isScriptStepKind reports whether kind is a host-plane script step kind
// introduced in schema_version 2.
func isScriptStepKind(kind string) bool {
	return kind == "run_command" || kind == "run_applescript" || kind == "run_browser_script"
}

// needsDesktop reports whether a step of this kind drives, reads or shares the
// person's desktop. An AppleScript or a browser script does, although it has no
// target: it must not run beside another run that holds the desktop.
func needsDesktop(kind string) bool {
	return kind != "conclude" && kind != "run_command" && !IsOffDesktopStepKind(kind)
}

type Value struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	Integer  int64          `json:"integer,omitempty"`
	Boolean  bool           `json:"boolean,omitempty"`
	Currency string         `json:"currency,omitempty"`
	JSON     JSONData       `json:"json,omitzero"`
	File     FileAttachment `json:"file,omitzero"`
}

func (v Value) Validate() error {
	switch v.Type {
	case "string":
		if len(v.Text) > 65536 || v.Integer != 0 || v.Boolean || v.Currency != "" || v.JSON != "" || v.File != (FileAttachment{}) {
			return errors.New("invalid string value")
		}
	case "integer", "money":
		if v.Text != "" || v.Boolean || v.JSON != "" || v.File != (FileAttachment{}) {
			return errors.New("invalid integer value")
		}
		if v.Type == "money" && !currencyPattern.MatchString(v.Currency) {
			return errors.New("money requires an uppercase ISO currency code")
		}
		if v.Type == "integer" && v.Currency != "" {
			return errors.New("integer cannot have currency")
		}
	case "boolean":
		if v.Text != "" || v.Integer != 0 || v.Currency != "" || v.JSON != "" || v.File != (FileAttachment{}) {
			return errors.New("invalid boolean value")
		}
	case "object":
		if v.Text != "" || v.Integer != 0 || v.Boolean || v.Currency != "" || v.File != (FileAttachment{}) {
			return errors.New("invalid object value")
		}
		s := strings.TrimSpace(string(v.JSON))
		if len(s) < 2 || len(s) > MaxStructuredJSONBytes || s[0] != '{' || s[len(s)-1] != '}' || !json.Valid([]byte(s)) {
			return errors.New("object value must be a bounded JSON object")
		}
	case "array":
		if v.Text != "" || v.Integer != 0 || v.Boolean || v.Currency != "" || v.File != (FileAttachment{}) {
			return errors.New("invalid array value")
		}
		s := strings.TrimSpace(string(v.JSON))
		if len(s) < 2 || len(s) > MaxStructuredJSONBytes || s[0] != '[' || s[len(s)-1] != ']' || !json.Valid([]byte(s)) {
			return errors.New("array value must be a bounded JSON array")
		}
	case "file":
		if v.Text != "" || v.Integer != 0 || v.Boolean || v.Currency != "" || v.JSON != "" {
			return errors.New("invalid file value")
		}
		return v.File.Validate()
	default:
		return fmt.Errorf("unsupported value type %q", v.Type)
	}
	return nil
}

// structuredType reports whether typ has no single text that a control or an
// argument could take.
func structuredType(typ string) bool { return typ == "object" || typ == "array" || typ == "file" }

// size is what Parameter.MaxBytes limits.
func (v Value) size() int64 {
	switch v.Type {
	case "file":
		if v.File.Data != "" {
			return int64(base64.StdEncoding.DecodedLen(len(v.File.Data)) - strings.Count(v.File.Data, "="))
		}
		return v.File.Size
	case "object", "array":
		return int64(len(v.JSON))
	}
	return 0
}

// Secrets lists the texts that disclose v if it is sensitive: what it displays
// as and, for a structured value, each text in it and each number of 4 digits or
// more. Shorter ones occur everywhere and would hide a whole screen.
func (v Value) Secrets() []string {
	out := []string{v.Display()}
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case string:
			if len(strings.TrimSpace(n)) >= 3 {
				out = append(out, n)
			}
		case json.Number:
			if len(n) >= 4 {
				out = append(out, n.String())
			}
		case []any:
			for _, item := range n {
				walk(item)
			}
		case map[string]any:
			for _, item := range n {
				walk(item)
			}
		}
	}
	if v.JSON != "" {
		var tree any
		dec := json.NewDecoder(strings.NewReader(string(v.JSON)))
		dec.UseNumber()
		if dec.Decode(&tree) == nil {
			walk(tree)
		}
	}
	return out
}

func (v Value) Display() string {
	switch v.Type {
	case "string":
		return v.Text
	case "boolean":
		if v.Boolean {
			return "true"
		}
		return "false"
	case "money":
		return fmt.Sprintf("%d %s", v.Integer, v.Currency)
	case "object", "array":
		return string(v.JSON)
	case "file":
		return v.File.Filename
	default:
		return fmt.Sprint(v.Integer)
	}
}

type Parameter struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Sensitive bool   `json:"sensitive"`
	MIMEType  string `json:"mime_type,omitempty"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
}

// validate checks the declaration. The structured types came with version 2.
func (p Parameter) validate(schemaVersion int) error {
	limit := int64(0)
	switch p.Type {
	case "string", "integer", "boolean", "money":
	case "object", "array":
		limit = MaxStructuredJSONBytes
	case "file":
		limit = MaxFileAttachmentBytes
	default:
		return errors.New("unsupported parameter type")
	}
	if limit > 0 && schemaVersion < SchemaVersionV2 {
		return fmt.Errorf("parameter %s of type %s requires schema_version 2", p.Name, p.Type)
	}
	if p.MIMEType != "" && (p.Type != "file" || !AllowedFileMIMEType(p.MIMEType)) {
		return fmt.Errorf("parameter %s has an unsupported mime_type", p.Name)
	}
	if p.MaxBytes < 0 || p.MaxBytes > limit {
		return fmt.Errorf("parameter %s max_bytes must be 0..%d", p.Name, limit)
	}
	return nil
}

type Ref struct {
	Source  string `json:"source"`
	Key     string `json:"key,omitempty"`
	Literal Value  `json:"literal,omitempty"`
}

// Target is an alias for Selector so map[string]Target and map[string]Selector
// remain interchangeable for existing fixtures.
type Target = Selector

// BackendSelector is an extensible envelope for non-desktop selector backends
// (such as future browser or DOM drivers).
type BackendSelector struct {
	Kind    string            `json:"kind"`
	Locator string            `json:"locator,omitempty"`
	Fields  map[string]string `json:"fields,omitempty"`
}

type Selector struct {
	Visual     *VisualAnchor    `json:"visual,omitempty"`
	Role       string           `json:"role,omitempty"`
	Name       string           `json:"name,omitempty"`
	Identifier string           `json:"identifier,omitempty"`
	Ancestor   string           `json:"ancestor,omitempty"`
	NativePath []uint32         `json:"native_path,omitempty"`
	Backend    *BackendSelector `json:"backend,omitempty"`
	Strategies []Selector       `json:"strategies,omitempty"`
	Rationale  string           `json:"rationale,omitempty"`
	Stability  string           `json:"stability,omitempty"`
}

// Primary returns the first ladder rung, or the flat shorthand selector itself.
func (s Selector) Primary() Selector {
	ladder := s.Ladder()
	if len(ladder) == 0 {
		return Selector{}
	}
	return ladder[0]
}

// Ladder returns strategies when present; otherwise a single flat shorthand rung.
func (s Selector) Ladder() []Selector {
	if len(s.Strategies) > 0 {
		return s.Strategies
	}
	flat := s
	flat.Strategies = nil
	flat.Rationale = ""
	flat.Stability = ""
	return []Selector{flat}
}

type Predicate struct {
	Op       string `json:"op"`
	Expected Ref    `json:"expected"`
}
type OutputDecl struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Currency    string `json:"currency,omitempty"`
	Description string `json:"description"`
}
type OutcomeDef struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Description string   `json:"description"`
	Outputs     []string `json:"outputs"`
}
type RecoveryWhen struct {
	Target    string    `json:"target"`
	Predicate Predicate `json:"predicate"`
}
type RecoveryAction struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}
type Recovery struct {
	ID     string         `json:"id"`
	When   RecoveryWhen   `json:"when"`
	Action RecoveryAction `json:"action"`
	Max    int            `json:"max"`
}

// IsValidModifierToken reports whether token is a canonical lowercase modifier token.
func IsValidModifierToken(token string) bool {
	switch token {
	case "ctrl", "alt", "shift", "meta":
		return true
	default:
		return false
	}
}

// IsValidKeyToken reports whether token is a canonical lowercase key token.
func IsValidKeyToken(token string) bool {
	if len(token) == 1 {
		b := token[0]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			return true
		}
		switch b {
		case '+', '-', '=', '[', ']', '\\', ';', '\'', ',', '.', '/', '`':
			return true
		default:
			return false
		}
	}
	switch token {
	case "enter", "tab", "escape", "space", "backspace", "delete",
		"up", "down", "left", "right", "home", "end", "page_up", "page_down",
		"f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12":
		return true
	default:
		return false
	}
}

// ValidateKeyChord enforces normalized modifier and key tokens for key_chord steps.
func ValidateKeyChord(modifiers []string, key string) error {
	if !IsValidKeyToken(key) {
		return fmt.Errorf("invalid key_chord key token %q", key)
	}
	if len(modifiers) > 4 {
		return errors.New("key_chord supports at most 4 modifiers")
	}
	seen := make(map[string]bool, len(modifiers))
	for _, m := range modifiers {
		if !IsValidModifierToken(m) {
			return fmt.Errorf("invalid key_chord modifier token %q", m)
		}
		if seen[m] {
			return fmt.Errorf("duplicate key_chord modifier %q", m)
		}
		seen[m] = true
	}
	return nil
}

// HTTPRequestSpec configures a native off-desktop http_request step (schema_version 2).
type HTTPRequestSpec struct {
	Method        string         `json:"method"`
	URL           string         `json:"url"`
	Headers       map[string]Ref `json:"headers,omitempty"`
	Body          *Ref           `json:"body,omitempty"`
	TimeoutMillis int            `json:"timeout_millis,omitempty"`
	ExtractPath   string         `json:"extract_path,omitempty"`
}

func (h *HTTPRequestSpec) Clone() *HTTPRequestSpec {
	if h == nil {
		return nil
	}
	c := *h
	if h.Headers != nil {
		c.Headers = make(map[string]Ref, len(h.Headers))
		for k, v := range h.Headers {
			c.Headers[k] = v
		}
	}
	if h.Body != nil {
		b := *h.Body
		c.Body = &b
	}
	return &c
}

// ExecScriptSpec configures a native off-desktop exec_script step (schema_version 2).
type ExecScriptSpec struct {
	Binary        string `json:"binary"`
	Args          []Ref  `json:"args,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	TimeoutMillis int    `json:"timeout_millis,omitempty"`
	ExtractPath   string `json:"extract_path,omitempty"`
}

func (e *ExecScriptSpec) Clone() *ExecScriptSpec {
	if e == nil {
		return nil
	}
	c := *e
	if e.Args != nil {
		c.Args = append([]Ref(nil), e.Args...)
	}
	return &c
}

// ExecutionTier defines a named execution path inside a schema_version 2 capability.
// Kind must be "off_desktop", "ui", or "hybrid".
type ExecutionTier struct {
	Name       string              `json:"name"`
	Kind       string              `json:"kind"`
	Targets    map[string]Selector `json:"targets,omitempty"`
	Recoveries []Recovery          `json:"recoveries,omitempty"`
	Steps      []Step              `json:"steps"`
	Limits     *Limits             `json:"limits,omitempty"`
}

func (t ExecutionTier) Clone() ExecutionTier {
	out := t
	if t.Targets != nil {
		out.Targets = make(map[string]Selector, len(t.Targets))
		for k, v := range t.Targets {
			out.Targets[k] = v.Clone()
		}
	}
	out.Recoveries = append([]Recovery(nil), t.Recoveries...)
	out.Steps = cloneSteps(t.Steps)
	if t.Limits != nil {
		l := *t.Limits
		out.Limits = &l
	}
	return out
}

func cloneSteps(steps []Step) []Step {
	if steps == nil {
		return nil
	}
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = s.Clone()
	}
	return out
}

type Step struct {
	ID         string           `json:"id"`
	Kind       string           `json:"kind"`
	Target     string           `json:"target,omitempty"`
	Effect     string           `json:"effect,omitempty"`
	Input      Ref              `json:"input"`
	Modifiers  []string         `json:"modifiers,omitempty"`
	Key        string           `json:"key,omitempty"`
	Predicate  Predicate        `json:"predicate"`
	HTTP       *HTTPRequestSpec `json:"http,omitempty"`
	Script     *ExecScriptSpec  `json:"script,omitempty"`
	Output     string           `json:"output,omitempty"`
	OutputType string           `json:"output_type,omitempty"`
	Currency   string           `json:"currency,omitempty"`
	Outcome    string           `json:"outcome,omitempty"`
	Next       string           `json:"next,omitempty"`
	Otherwise  string           `json:"otherwise,omitempty"`

	// The fields below belong to the host-plane script kinds (IsScript).

	// Command is run_command's command line. With Argv set it is only a label
	// for people and must spell the same words; Argv is what runs.
	Command string   `json:"command,omitempty"`
	Argv    []string `json:"argv,omitempty"`
	// ScriptText is the AppleScript, JXA or browser script itself. ("script" is
	// exec_script's program and arguments.)
	ScriptText string `json:"script_text,omitempty"`
	Language   string `json:"language,omitempty"`
	Origin     string `json:"origin,omitempty"`
	// Root is the working directory, which the host's policy has to allow.
	Root    string   `json:"root,omitempty"`
	EnvKeys []string `json:"env_keys,omitempty"`
}

// IsScript reports whether s is a host-plane script step kind.
func (s Step) IsScript() bool { return isScriptStepKind(s.Kind) }

// MayChange reports whether running s has to be treated as a change: it waits
// for a person, and a run of it that does not succeed is an unknown outcome. The
// artifact writes the effect label itself. For an http_request the label is held
// to the method; nothing can hold a program to one, so exec_script always counts.
func (s Step) MayChange() bool { return s.Effect != "read" || s.Kind == "exec_script" }

// Clone returns a deep copy of Step so pointer and slice fields cannot alias
// caller state.
func (s Step) Clone() Step {
	s.HTTP = s.HTTP.Clone()
	s.Script = s.Script.Clone()
	if s.Modifiers != nil {
		s.Modifiers = append([]string(nil), s.Modifiers...)
	}
	if s.Argv != nil {
		s.Argv = append([]string(nil), s.Argv...)
	}
	if s.EnvKeys != nil {
		s.EnvKeys = append([]string(nil), s.EnvKeys...)
	}
	return s
}

// CommandSpellsArgv reports whether Command, if it is there beside Argv, says
// what Argv runs. Two spellings that differ would let a review read one command
// and the host run the other.
func (s Step) CommandSpellsArgv() bool {
	text := strings.TrimSpace(s.Command)
	return text == "" || len(s.Argv) == 0 || text == ShellLine(s.Argv) || slices.Equal(strings.Fields(text), s.Argv)
}

// ShellLine is argv as a shell would have to be told it, so a policy that parses
// a command line reads the arguments that are actually passed.
func ShellLine(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = shellWord(a)
	}
	return strings.Join(words, " ")
}

func shellWord(s string) string {
	safe := s != ""
	for i := 0; i < len(s) && safe; i++ {
		c := s[i]
		safe = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.IndexByte("_-./@+=:,%", c) >= 0
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// hasScriptFields reports whether s sets a field only a script kind may set.
func (s Step) hasScriptFields() bool {
	return s.Command != "" || len(s.Argv) > 0 || s.ScriptText != "" || s.Language != "" ||
		s.Origin != "" || s.Root != "" || len(s.EnvKeys) > 0
}

type Limits struct {
	MaxActions          int `json:"max_actions"`
	ActiveSeconds       int `json:"active_seconds"`
	ObservationAttempts int `json:"observation_attempts"`
	InterventionSeconds int `json:"intervention_seconds"`
	MaxApprovalRetries  int `json:"max_approval_retries,omitempty"`
}

func DefaultLimits() Limits {
	return Limits{MaxActions: 40, ActiveSeconds: 300, ObservationAttempts: 3, InterventionSeconds: 600}
}

type Capability struct {
	SchemaVersion int                 `json:"schema_version"`
	ID            string              `json:"id"`
	Revision      string              `json:"revision"`
	Application   string              `json:"application"`
	Description   string              `json:"description"`
	Parameters    []Parameter         `json:"parameters"`
	Targets       map[string]Selector `json:"targets,omitempty"`
	Outputs       []OutputDecl        `json:"outputs,omitempty"`
	Outcomes      []OutcomeDef        `json:"outcomes,omitempty"`
	Recoveries    []Recovery          `json:"recoveries,omitempty"`
	Steps         []Step              `json:"steps,omitempty"`
	Tiers         []ExecutionTier     `json:"tiers,omitempty"`
	Limits        Limits              `json:"limits"`
}

// HasUISteps reports whether the capability's active step list needs a desktop:
// any step other than conclude, http_request, exec_script or run_command. The
// AppleScript and browser-script kinds count, because they act on it.
func (c Capability) HasUISteps() bool {
	for _, s := range c.Steps {
		if needsDesktop(s.Kind) {
			return true
		}
	}
	return false
}

type Program struct {
	raw       []byte
	digest    string
	tier      string
	spec      Capability
	positions map[string]int
}

func (p *Program) Bytes() []byte  { return bytes.Clone(p.raw) }
func (p *Program) Digest() string { return p.digest }

// Tier is the execution tier SelectTier chose, or "" for the artifact's own steps.
func (p *Program) Tier() string { return p.tier }
func (p *Program) HasUISteps() bool {
	return p != nil && p.spec.HasUISteps()
}

// TierNames returns the declared execution tier names in definition order.
func (p *Program) TierNames() []string {
	if p == nil || len(p.spec.Tiers) == 0 {
		return nil
	}
	names := make([]string, len(p.spec.Tiers))
	for i, t := range p.spec.Tiers {
		names[i] = t.Name
	}
	return names
}

// SelectTier materializes a runnable Program for the named execution tier while
// preserving the parent capability's immutable SHA-256 digest so catalog gates
// and evidence bundles remain bound to the single reviewed artifact. Bytes is
// that whole artifact too; State.Tier records which tier a run was on.
func (p *Program) SelectTier(name string) (*Program, error) {
	if p == nil {
		return nil, errors.New("program is nil")
	}
	for _, tier := range p.spec.Tiers {
		if tier.Name != name {
			continue
		}
		c := p.Capability()
		c.Tiers = nil
		c.Steps = cloneSteps(tier.Steps)
		c.Recoveries = append([]Recovery(nil), tier.Recoveries...)
		if c.Targets == nil {
			c.Targets = map[string]Selector{}
		}
		for k, v := range tier.Targets {
			c.Targets[k] = v.Clone()
		}
		if tier.Limits != nil {
			c.Limits = *tier.Limits
		}
		positions := make(map[string]int, len(c.Steps))
		for i, s := range c.Steps {
			positions[s.ID] = i
		}
		return &Program{
			raw:       bytes.Clone(p.raw),
			digest:    p.digest,
			tier:      tier.Name,
			spec:      c,
			positions: positions,
		}, nil
	}
	return nil, fmt.Errorf("unknown execution tier %q", name)
}

func (p *Program) Capability() Capability {
	c := p.spec
	c.Parameters = append([]Parameter(nil), c.Parameters...)
	c.Steps = cloneSteps(c.Steps)
	c.Outputs = append([]OutputDecl(nil), c.Outputs...)
	c.Outcomes = make([]OutcomeDef, len(c.Outcomes))
	for i, o := range p.spec.Outcomes {
		o.Outputs = append([]string(nil), o.Outputs...)
		c.Outcomes[i] = o
	}
	c.Recoveries = append([]Recovery(nil), c.Recoveries...)
	if p.spec.Targets != nil {
		c.Targets = make(map[string]Selector, len(p.spec.Targets))
		for k, v := range p.spec.Targets {
			c.Targets[k] = v.Clone()
		}
	}
	if len(p.spec.Tiers) > 0 {
		c.Tiers = make([]ExecutionTier, len(p.spec.Tiers))
		for i, t := range p.spec.Tiers {
			c.Tiers[i] = t.Clone()
		}
	}
	return c
}

type asciiMatcher func(string) bool

func (m asciiMatcher) MatchString(s string) bool { return m(s) }

var namePattern = asciiMatcher(func(s string) bool {
	if len(s) == 0 || len(s) > 96 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
})

var currencyPattern = asciiMatcher(func(s string) bool {
	return len(s) == 3 &&
		s[0] >= 'A' && s[0] <= 'Z' &&
		s[1] >= 'A' && s[1] <= 'Z' &&
		s[2] >= 'A' && s[2] <= 'Z'
})

// DecodeStrict rejects duplicate keys before decoding; encoding/json by itself
// would silently let the last duplicate change the meaning of an artifact.
func DecodeStrict(raw []byte, destination interface{}) error {
	if len(raw) == 0 || len(raw) > MaxArtifactBytes {
		return errors.New("document is empty or exceeds 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := uniqueJSON(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(destination)
}

// foldKey maps a key to the representative of its strings.EqualFold class: each
// rune becomes the smallest rune of its unicode.SimpleFold orbit, so "ſ" and "s"
// and "K" (Kelvin) and "k" agree, as they do for encoding/json's field match.
func foldKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < low {
				low = f
			}
		}
		b.WriteRune(low)
	}
	return b.String()
}

func uniqueJSON(d *json.Decoder, depth int) error {
	if depth > 48 {
		return errors.New("JSON nesting exceeds 48")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		// Keyed by the case-folded name: encoding/json matches an object key to
		// a field case-insensitively, so {"a":1,"A":2} is one field written
		// twice and the last spelling would win over the one a reviewer read.
		seen := map[string]string{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			s, ok := key.(string)
			if !ok {
				return errors.New("object key is not a string")
			}
			folded := foldKey(s)
			if first, dup := seen[folded]; dup {
				if first == s {
					return fmt.Errorf("duplicate JSON key %q", s)
				}
				return fmt.Errorf("duplicate JSON key: %q and %q name the same field", first, s)
			}
			seen[folded] = s
			if err := uniqueJSON(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueJSON(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	_, err = d.Token()
	return err
}

func Compile(raw []byte) (*Program, error) {
	var c Capability
	if err := DecodeStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("capability: %w", err)
	}
	if c.SchemaVersion != SchemaVersion && c.SchemaVersion != SchemaVersionV2 {
		return nil, errors.New("unsupported capability schema")
	}
	if c.SchemaVersion == SchemaVersion && len(c.Tiers) > 0 {
		return nil, errors.New("execution tiers require schema_version 2")
	}
	if !namePattern.MatchString(c.ID) || c.Revision == "" || c.Application == "" {
		return nil, errors.New("capability requires valid id, revision and application")
	}
	if c.SchemaVersion == SchemaVersion {
		if len(c.Steps) == 0 || len(c.Steps) > 128 || len(c.Targets) == 0 || len(c.Targets) > 128 {
			return nil, errors.New("capability requires 1..128 steps and targets")
		}
	} else {
		if len(c.Steps) == 0 && len(c.Tiers) == 0 {
			return nil, errors.New("schema_version 2 capability requires steps or tiers")
		}
		if len(c.Steps) > 128 || len(c.Targets) > 128 {
			return nil, errors.New("capability supports at most 128 steps and targets")
		}
		if len(c.Tiers) > 16 {
			return nil, errors.New("capability supports at most 16 execution tiers")
		}
	}
	if err := validateLimits(c.Limits); err != nil {
		return nil, err
	}
	params := map[string]Parameter{}
	if len(c.Parameters) > 128 {
		return nil, errors.New("capability supports at most 128 parameters")
	}
	for _, v := range c.Parameters {
		if !namePattern.MatchString(v.Name) || params[v.Name].Name != "" {
			return nil, errors.New("invalid or duplicate parameter")
		}
		if err := v.validate(c.SchemaVersion); err != nil {
			return nil, err
		}
		params[v.Name] = v
	}
	outputDecls := map[string]OutputDecl{}
	for _, o := range c.Outputs {
		if !namePattern.MatchString(o.Name) || outputDecls[o.Name].Name != "" {
			return nil, errors.New("invalid or duplicate output declaration")
		}
		if o.Type != "string" && o.Type != "integer" && o.Type != "boolean" && o.Type != "money" {
			return nil, errors.New("unsupported output declaration type")
		}
		if o.Type == "money" {
			if !currencyPattern.MatchString(o.Currency) {
				return nil, errors.New("money output declaration needs currency")
			}
		} else if o.Currency != "" {
			return nil, errors.New("only money outputs can declare currency")
		}
		outputDecls[o.Name] = o
	}
	outcomes := map[string]OutcomeDef{}
	for _, o := range c.Outcomes {
		if !namePattern.MatchString(o.ID) || outcomes[o.ID].ID != "" {
			return nil, errors.New("invalid or duplicate outcome")
		}
		if o.Kind != "success" && o.Kind != "business" {
			return nil, errors.New("outcome kind must be success or business")
		}
		seenOut := map[string]bool{}
		for _, name := range o.Outputs {
			if seenOut[name] {
				return nil, fmt.Errorf("outcome %q repeats output %q", o.ID, name)
			}
			seenOut[name] = true
			if len(outputDecls) > 0 {
				if _, ok := outputDecls[name]; !ok {
					return nil, fmt.Errorf("outcome %q references undeclared output %q", o.ID, name)
				}
			} else if !namePattern.MatchString(name) {
				return nil, errors.New("invalid outcome output name")
			}
		}
		outcomes[o.ID] = o
	}
	for k, s := range c.Targets {
		if !namePattern.MatchString(k) {
			return nil, fmt.Errorf("target %q needs a valid name", k)
		}
		if err := validateTargetSelector(k, s); err != nil {
			return nil, err
		}
	}
	if err := validateRecoveries(c.Recoveries, c.Targets, params); err != nil {
		return nil, err
	}
	p := &Program{raw: bytes.Clone(raw), spec: c, positions: map[string]int{}}
	if len(c.Steps) > 0 {
		pos, err := validateSteps(c.SchemaVersion, c.Steps, c.Targets, params, outputDecls, outcomes, c.Outputs, c.Outcomes, "")
		if err != nil {
			return nil, err
		}
		p.positions = pos
	}
	seenTiers := map[string]bool{}
	for _, tier := range c.Tiers {
		if !namePattern.MatchString(tier.Name) || seenTiers[tier.Name] {
			return nil, fmt.Errorf("invalid or duplicate execution tier %q", tier.Name)
		}
		seenTiers[tier.Name] = true
		if tier.Kind != "off_desktop" && tier.Kind != "ui" && tier.Kind != "hybrid" {
			return nil, fmt.Errorf("tier %q has unsupported kind %q", tier.Name, tier.Kind)
		}
		if len(tier.Steps) == 0 || len(tier.Steps) > 128 {
			return nil, fmt.Errorf("tier %q requires 1..128 steps", tier.Name)
		}
		if len(tier.Targets) > 128 {
			return nil, fmt.Errorf("tier %q supports at most 128 targets", tier.Name)
		}
		mergedTargets := make(map[string]Selector, len(c.Targets)+len(tier.Targets))
		for k, v := range c.Targets {
			mergedTargets[k] = v
		}
		for k, s := range tier.Targets {
			if !namePattern.MatchString(k) {
				return nil, fmt.Errorf("tier %q target %q needs a valid name", tier.Name, k)
			}
			if err := validateTargetSelector(k, s); err != nil {
				return nil, fmt.Errorf("tier %q: %w", tier.Name, err)
			}
			mergedTargets[k] = s
		}
		if tier.Limits != nil {
			if err := validateLimits(*tier.Limits); err != nil {
				return nil, fmt.Errorf("tier %q: %w", tier.Name, err)
			}
		}
		if err := validateRecoveries(tier.Recoveries, mergedTargets, params); err != nil {
			return nil, fmt.Errorf("tier %q: %w", tier.Name, err)
		}
		if _, err := validateSteps(c.SchemaVersion, tier.Steps, mergedTargets, params, outputDecls, outcomes, c.Outputs, c.Outcomes, tier.Kind); err != nil {
			return nil, fmt.Errorf("tier %q: %w", tier.Name, err)
		}
	}
	h := sha256.Sum256(raw)
	p.digest = hex.EncodeToString(h[:])
	return p, nil
}

// scalarType reports whether typ is one of the types a step can read, write or
// compare. "object", "array" and "file" are valid Values but not among them.
func scalarType(typ string) bool {
	return typ == "string" || typ == "integer" || typ == "boolean" || typ == "money"
}

func validateRecoveries(list []Recovery, targets map[string]Selector, params map[string]Parameter) error {
	recoveries := map[string]Recovery{}
	if len(list) > 64 {
		return errors.New("capability supports at most 64 recoveries")
	}
	for _, r := range list {
		if !namePattern.MatchString(r.ID) || recoveries[r.ID].ID != "" {
			return errors.New("invalid or duplicate recovery")
		}
		whenTarget, ok := targets[r.When.Target]
		if !ok {
			return fmt.Errorf("recovery %s references missing when.target", r.ID)
		}
		if selectorHasVisual(whenTarget) {
			return fmt.Errorf("recovery %s cannot use visual target %q", r.ID, r.When.Target)
		}
		if r.Action.Kind != "press" {
			return fmt.Errorf("recovery %s action must be press", r.ID)
		}
		actionTarget, ok := targets[r.Action.Target]
		if !ok {
			return fmt.Errorf("recovery %s references missing action.target", r.ID)
		}
		if selectorHasVisual(actionTarget) {
			return fmt.Errorf("recovery %s cannot use visual target %q", r.ID, r.Action.Target)
		}
		if r.Max < 1 || r.Max > 5 {
			return fmt.Errorf("recovery %s max must be 1..5", r.ID)
		}
		if err := validatePredicate(r.When.Predicate, params); err != nil {
			return fmt.Errorf("recovery %s: %w", r.ID, err)
		}
		recoveries[r.ID] = r
	}
	return nil
}

func validateSteps(
	schemaVersion int,
	steps []Step,
	targets map[string]Selector,
	params map[string]Parameter,
	outputDecls map[string]OutputDecl,
	outcomes map[string]OutcomeDef,
	capOutputs []OutputDecl,
	capOutcomes []OutcomeDef,
	tierKind string,
) (map[string]int, error) {
	positions := map[string]int{}
	for i, s := range steps {
		if !namePattern.MatchString(s.ID) {
			return nil, errors.New("invalid step id")
		}
		if _, ok := positions[s.ID]; ok {
			return nil, errors.New("duplicate step id")
		}
		positions[s.ID] = i
		if err := validateStepShape(schemaVersion, s); err != nil {
			return nil, err
		}
		if s.Kind == "conclude" {
			if s.Target != "" || s.Effect != "" {
				return nil, fmt.Errorf("conclude step %s must not set target or effect", s.ID)
			}
			if s.Outcome == "" || outcomes[s.Outcome].ID == "" {
				return nil, fmt.Errorf("conclude step %s needs a declared outcome", s.ID)
			}
			if s.Otherwise != "" {
				return nil, errors.New("otherwise is only valid for branches")
			}
			continue
		}
		if tierKind == "off_desktop" && needsDesktop(s.Kind) {
			return nil, fmt.Errorf("off_desktop tier cannot contain desktop step %s (%q)", s.ID, s.Kind)
		}
		if tierKind == "ui" && (IsOffDesktopStepKind(s.Kind) || s.IsScript()) {
			return nil, fmt.Errorf("ui tier cannot contain off-desktop step %s (%q)", s.ID, s.Kind)
		}
		if s.IsScript() {
			if err := validateScriptStep(s, outputDecls); err != nil {
				return nil, err
			}
			continue
		}
		if s.Effect != "read" && s.Effect != "change" {
			return nil, fmt.Errorf("step %s needs explicit effect", s.ID)
		}
		if IsOffDesktopStepKind(s.Kind) {
			if s.Kind == "http_request" {
				if err := validateHTTPRequestSpec(s, params); err != nil {
					return nil, err
				}
			} else if err := validateExecScriptSpec(s.ID, s.Script, params); err != nil {
				return nil, err
			}
			if s.Output != "" || s.OutputType != "" || s.Currency != "" {
				if err := validateOutputBinding(s, outputDecls); err != nil {
					return nil, err
				}
			}
			continue
		}
		if _, ok := targets[s.Target]; !ok {
			return nil, fmt.Errorf("step %s references missing target", s.ID)
		}
		if selectorHasVisual(targets[s.Target]) && (s.Kind != "click" || s.Effect != "change") {
			return nil, errors.New("visual targets support only explicitly approved change-effect clicks")
		}
		switch s.Kind {
		case "press", "click":
		case "key_chord":
			if err := ValidateKeyChord(s.Modifiers, s.Key); err != nil {
				return nil, fmt.Errorf("step %s: %w", s.ID, err)
			}
		case "set_value", "type_text", "scroll":
			if err := validateRef(s.Input, params); err != nil {
				return nil, fmt.Errorf("step %s: %w", s.ID, err)
			}
		case "extract":
			if err := validateOutputBinding(s, outputDecls); err != nil {
				return nil, err
			}
		case "assert", "branch", "wait":
			if err := validatePredicate(s.Predicate, params); err != nil {
				return nil, err
			}
			if s.Kind == "branch" && s.Otherwise == "" {
				return nil, errors.New("branch requires otherwise edge")
			}
		default:
			return nil, fmt.Errorf("unsupported step kind %q", s.Kind)
		}
		if (s.Kind == "extract" || s.Kind == "assert" || s.Kind == "branch" || s.Kind == "wait") && s.Effect != "read" {
			return nil, errors.New("observation steps must be read-only")
		}
		if s.Outcome != "" {
			return nil, fmt.Errorf("step %s cannot set outcome unless conclude", s.ID)
		}
	}
	for i, s := range steps {
		for _, edge := range []string{s.Next, s.Otherwise} {
			if edge == "" {
				continue
			}
			j, ok := positions[edge]
			if !ok || j <= i {
				return nil, errors.New("edges must name a later step; cycles are forbidden")
			}
		}
		if s.Kind != "branch" && s.Otherwise != "" {
			return nil, errors.New("otherwise is only valid for branches")
		}
	}
	last := steps[len(steps)-1]
	lastOK := last.Kind == "assert" || last.Kind == "extract" || last.Kind == "wait" || last.Kind == "conclude" ||
		IsOffDesktopStepKind(last.Kind) || last.IsScript()
	if !lastOK {
		return nil, errors.New("capability must finish with an observed checkpoint")
	}
	if err := validateStepFlow(steps, positions, params, capOutputs, capOutcomes); err != nil {
		return nil, err
	}
	return positions, nil
}

func validateOutputBinding(s Step, outputDecls map[string]OutputDecl) error {
	if !namePattern.MatchString(s.Output) || (s.OutputType != "string" && s.OutputType != "integer" && s.OutputType != "money" && s.OutputType != "boolean") {
		return errors.New("extraction needs named typed output")
	}
	if s.OutputType == "money" && !currencyPattern.MatchString(s.Currency) {
		return errors.New("money extraction needs currency")
	}
	if decl, ok := outputDecls[s.Output]; ok {
		if decl.Type != s.OutputType {
			return fmt.Errorf("extract %s type does not match output declaration", s.ID)
		}
		if decl.Type == "money" && decl.Currency != s.Currency {
			return fmt.Errorf("extract %s currency does not match output declaration", s.ID)
		}
	}
	return nil
}

// validateStepShape is the one place that says which step kinds and fields a
// schema version has, and which kind a field belongs to. A step that carries
// another kind's field is refused rather than ignored: a person reviewing the
// artifact would read an address or a command that does nothing, or miss one.
func validateStepShape(schemaVersion int, s Step) error {
	v2Kind := IsOffDesktopStepKind(s.Kind) || s.IsScript()
	if schemaVersion == SchemaVersion && (v2Kind || s.HTTP != nil || s.Script != nil || s.hasScriptFields()) {
		return fmt.Errorf("step %s (%q) uses kinds or fields that require schema_version 2", s.ID, s.Kind)
	}
	if (s.HTTP != nil) != (s.Kind == "http_request") {
		return fmt.Errorf("step %s: http is required by http_request and belongs to no other kind", s.ID)
	}
	if (s.Script != nil) != (s.Kind == "exec_script") {
		return fmt.Errorf("step %s: script is required by exec_script and belongs to no other kind", s.ID)
	}
	if s.hasScriptFields() && !s.IsScript() {
		return fmt.Errorf("step %s (%q) sets fields that belong to run_command, run_applescript or run_browser_script", s.ID, s.Kind)
	}
	// key_chord is a desktop step both schema versions have, so its fields are
	// held to it here rather than by the version.
	if s.Kind != "key_chord" && (len(s.Modifiers) > 0 || s.Key != "") {
		return fmt.Errorf("step %s: modifiers and key are only valid on key_chord steps", s.ID)
	}
	if !v2Kind {
		return nil
	}
	if s.Target != "" {
		return fmt.Errorf("step %s (%q) must not set a GUI target", s.ID, s.Kind)
	}
	if s.Input != (Ref{}) || s.Predicate != (Predicate{}) {
		return fmt.Errorf("step %s (%q) must not set input or predicate", s.ID, s.Kind)
	}
	if s.Outcome != "" {
		return fmt.Errorf("step %s cannot set outcome unless conclude", s.ID)
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// httpMethods is every method an http_request may use, and whether it only reads.
// Spelled out because this package does not import a network client.
var httpMethods = map[string]bool{"GET": true, "HEAD": true, "POST": false, "PUT": false, "PATCH": false, "DELETE": false}

func validateHTTPRequestSpec(s Step, params map[string]Parameter) error {
	stepID, h := s.ID, s.HTTP
	readOnly, supported := httpMethods[h.Method]
	if !supported {
		return fmt.Errorf("step %s has unsupported HTTP method %q", stepID, h.Method)
	}
	// A read runs without asking anyone, so the label has to be one the method
	// can keep.
	if s.Effect == "read" && !readOnly {
		return fmt.Errorf("step %s: %s requires effect change; a read-effect http_request uses GET or HEAD", stepID, h.Method)
	}
	u, err := url.Parse(h.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("step %s requires a valid http/https URL without userinfo", stepID)
	}
	if len(h.Headers) > 32 {
		return fmt.Errorf("step %s supports at most 32 headers", stepID)
	}
	for k, ref := range h.Headers {
		if !validHeaderName(k) {
			return fmt.Errorf("step %s has invalid header name", stepID)
		}
		if err := validateRef(ref, params); err != nil {
			return fmt.Errorf("step %s header %q: %w", stepID, k, err)
		}
	}
	if h.Body != nil {
		if err := validateRef(*h.Body, params); err != nil {
			return fmt.Errorf("step %s body: %w", stepID, err)
		}
	}
	if h.TimeoutMillis < 0 || h.TimeoutMillis > 60000 {
		return fmt.Errorf("step %s timeout_millis must be 0..60000", stepID)
	}
	if len(h.ExtractPath) > 256 {
		return fmt.Errorf("step %s extract_path exceeds 256 bytes", stepID)
	}
	return nil
}

func validateExecScriptSpec(stepID string, e *ExecScriptSpec, params map[string]Parameter) error {
	if strings.TrimSpace(e.Binary) == "" || len(e.Binary) > 256 {
		return fmt.Errorf("step %s requires a bounded binary name", stepID)
	}
	if len(e.Args) > 64 {
		return fmt.Errorf("step %s supports at most 64 script args", stepID)
	}
	for i, ref := range e.Args {
		if err := validateRef(ref, params); err != nil {
			return fmt.Errorf("step %s arg %d: %w", stepID, i, err)
		}
	}
	if e.SHA256 != "" {
		if len(e.SHA256) != 64 {
			return fmt.Errorf("step %s sha256 must be 64 hex characters", stepID)
		}
		if _, err := hex.DecodeString(e.SHA256); err != nil {
			return fmt.Errorf("step %s sha256 must be valid hex", stepID)
		}
	}
	if e.TimeoutMillis < 0 || e.TimeoutMillis > 60000 {
		return fmt.Errorf("step %s timeout_millis must be 0..60000", stepID)
	}
	if len(e.ExtractPath) > 256 {
		return fmt.Errorf("step %s extract_path exceeds 256 bytes", stepID)
	}
	return nil
}

func validateScriptStep(s Step, outputDecls map[string]OutputDecl) error {
	if s.Effect != "read" && s.Effect != "change" {
		return fmt.Errorf("script step %s needs explicit read or change effect", s.ID)
	}
	if err := validateScriptRoot(s.Root); err != nil {
		return fmt.Errorf("script step %s: %w", s.ID, err)
	}
	for _, k := range s.EnvKeys {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "=\x00 \t\r\n") {
			return fmt.Errorf("script step %s has invalid env key %q", s.ID, k)
		}
	}
	switch s.Kind {
	case "run_command":
		if strings.TrimSpace(s.Command) == "" && len(s.Argv) == 0 {
			return fmt.Errorf("run_command step %s requires command or argv", s.ID)
		}
		if !s.CommandSpellsArgv() {
			return fmt.Errorf("run_command step %s command and argv name different commands", s.ID)
		}
		for _, a := range s.Argv {
			if strings.ContainsRune(a, 0) {
				return fmt.Errorf("run_command step %s argv contains NUL byte", s.ID)
			}
		}
		if s.ScriptText != "" || s.Language != "" || s.Origin != "" {
			return fmt.Errorf("run_command step %s cannot set script_text, language, or origin", s.ID)
		}
	case "run_applescript":
		if strings.TrimSpace(s.ScriptText) == "" {
			return fmt.Errorf("run_applescript step %s requires script_text", s.ID)
		}
		if s.Language != "" && s.Language != "applescript" && s.Language != "jxa" && s.Language != "javascript" {
			return fmt.Errorf("run_applescript step %s has unsupported language %q", s.ID, s.Language)
		}
		if s.Command != "" || len(s.Argv) > 0 || s.Origin != "" {
			return fmt.Errorf("run_applescript step %s cannot set command, argv, or origin", s.ID)
		}
	case "run_browser_script":
		if strings.TrimSpace(s.ScriptText) == "" {
			return fmt.Errorf("run_browser_script step %s requires script_text", s.ID)
		}
		if err := validateBrowserOrigin(s.Origin); err != nil {
			return fmt.Errorf("run_browser_script step %s: %w", s.ID, err)
		}
		if s.Command != "" || len(s.Argv) > 0 || s.Language != "" {
			return fmt.Errorf("run_browser_script step %s cannot set command, argv, or language", s.ID)
		}
	}
	if s.Output != "" {
		if !namePattern.MatchString(s.Output) {
			return fmt.Errorf("script step %s has invalid output name", s.ID)
		}
		if s.OutputType != "" && s.OutputType != "string" {
			return fmt.Errorf("script step %s output_type must be string", s.ID)
		}
		if s.Currency != "" {
			return errors.New("only money outputs can declare currency")
		}
		if decl, ok := outputDecls[s.Output]; ok && decl.Type != "string" {
			return fmt.Errorf("script step %s output %q type does not match output declaration", s.ID, s.Output)
		}
	}
	return nil
}

func validateScriptRoot(root string) error {
	if strings.TrimSpace(root) == "" {
		return errors.New("explicit root working directory is required")
	}
	if strings.ContainsRune(root, 0) {
		return errors.New("root contains NUL byte")
	}
	// Absolute on some host: a workflow may be checked on one and run on another,
	// and the runner refuses a root that is not absolute where it runs.
	rest, windows := root, len(root) > 1 && strings.ContainsRune(`/\`, rune(root[1])) // a share, on Windows
	if _, tail, drive := winpath.SplitDrivePrefix(root); drive && !winpath.IsDriveRelative(root) {
		rest, windows = tail, true
	} else if !strings.HasPrefix(root, "/") {
		return errors.New("root must be an absolute path")
	}
	// Either separator on every host, so an artifact is valid or not wherever it is read.
	for seg := range strings.FieldsFuncSeq(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return errors.New("root must not contain parent directory traversal")
		}
		// Windows drops the dots and spaces that end a path, so the directory
		// entered is not the one the runner compares with allowed_roots.
		if windows {
			if err := winpath.ValidateComponent(seg); err != nil {
				return fmt.Errorf("root names another directory than it reads as: %w", err)
			}
		}
	}
	return nil
}

func validateBrowserOrigin(origin string) error {
	if strings.TrimSpace(origin) == "" {
		return errors.New("explicit browser origin is required")
	}
	var rest string
	switch {
	case strings.HasPrefix(origin, "https://"):
		rest = strings.TrimPrefix(origin, "https://")
	case strings.HasPrefix(origin, "http://"):
		rest = strings.TrimPrefix(origin, "http://")
	default:
		return errors.New("browser origin must use http:// or https://")
	}
	if rest == "" || strings.ContainsAny(rest, "/*?# \t\r\n@") {
		return errors.New("browser origin must be a concrete scheme://host[:port] without wildcards or paths")
	}
	return nil
}

func selectorHasVisual(s Selector) bool {
	for _, rung := range s.Ladder() {
		if rung.Visual != nil {
			return true
		}
	}
	return false
}

func validateTargetSelector(name string, s Selector) error {
	if len(s.Strategies) > 0 {
		if s.Role != "" || s.Name != "" || s.Identifier != "" || s.Ancestor != "" || s.Visual != nil || len(s.NativePath) > 0 || s.Backend != nil {
			return fmt.Errorf("target %q mixes flat selector fields with strategies", name)
		}
		if s.Rationale == "" {
			return fmt.Errorf("target %q strategies require rationale", name)
		}
		switch s.Stability {
		case "semantic", "identifier", "visual", "structural":
		default:
			return fmt.Errorf("target %q stability must be semantic, identifier, structural, or visual", name)
		}
		hasVisual := false
		hasSemantic := false
		for i, rung := range s.Strategies {
			if len(rung.Strategies) > 0 || rung.Rationale != "" || rung.Stability != "" {
				return fmt.Errorf("target %q rung %d must not nest strategies", name, i)
			}
			if err := validateFlatSelector(name, rung); err != nil {
				return err
			}
			if rung.Visual != nil {
				hasVisual = true
			} else {
				hasSemantic = true
			}
		}
		if hasVisual && hasSemantic {
			return fmt.Errorf("target %q mixes visual and semantic strategies; use either a purely semantic ladder or a dedicated visual target on a change-effect click step", name)
		}
		return nil
	}
	if s.Rationale != "" || s.Stability != "" {
		return fmt.Errorf("target %q has empty ladder", name)
	}
	return validateFlatSelector(name, s)
}

// maxNativePathDepth is the native broker's MAX_DEPTH: no tree it reports is deeper.
const maxNativePathDepth = 40

func validateFlatSelector(name string, s Selector) error {
	if s.Visual != nil {
		if s.Role != "" || s.Name != "" || s.Identifier != "" || s.Ancestor != "" || len(s.NativePath) > 0 || s.Backend != nil {
			return fmt.Errorf("target %q mixes visual and semantic selection", name)
		}
		if err := s.Visual.Validate(); err != nil {
			return fmt.Errorf("target %q: %w", name, err)
		}
		return nil
	}
	if len(s.NativePath) > maxNativePathDepth {
		return fmt.Errorf("target %q native_path exceeds maximum depth", name)
	}
	if s.Backend != nil {
		if err := validateBackendSelector(name, *s.Backend); err != nil {
			return err
		}
	}
	if (s.Name == "" && s.Identifier == "" && len(s.NativePath) == 0 && s.Backend == nil) || len(s.Name) > 512 || len(s.Identifier) > 512 || len(s.Ancestor) > 512 {
		return fmt.Errorf("target %q needs a bounded name or identifier (or native_path/backend selector)", name)
	}
	return nil
}

// ValidateFallback checks a rung that is not part of the reviewed artifact and
// that the host adds for one step: a place in the tree, or for an approved click
// a picture.
func (s Selector) ValidateFallback(step Step) error {
	if len(s.Strategies) > 0 || s.Backend != nil || (s.Visual == nil) == (len(s.NativePath) == 0) {
		return errors.New("a fallback selector needs either native_path or visual")
	}
	if s.Visual != nil && (step.Kind != "click" || step.Effect != "change") {
		return errors.New("visual targets support only explicitly approved change-effect clicks")
	}
	return validateFlatSelector("fallback", s)
}

func validateBackendSelector(name string, b BackendSelector) error {
	if b.Kind == "" || len(b.Kind) > 64 || strings.ContainsRune(b.Kind, 0) {
		return fmt.Errorf("target %q backend selector requires a bounded kind", name)
	}
	if len(b.Locator) > 512 || strings.ContainsRune(b.Locator, 0) {
		return fmt.Errorf("target %q backend selector locator exceeds bounds", name)
	}
	if len(b.Fields) > 32 {
		return fmt.Errorf("target %q backend selector has too many fields", name)
	}
	for k, v := range b.Fields {
		if k == "" || len(k) > 128 || len(v) > 512 || strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
			return fmt.Errorf("target %q backend selector field %q is invalid", name, k)
		}
	}
	return nil
}

func validatePredicate(pred Predicate, params map[string]Parameter) error {
	if pred.Op == "exists" {
		return nil
	}
	if pred.Op != "equals" && pred.Op != "contains" && pred.Op != "not_equals" {
		return errors.New("unsupported predicate")
	}
	return validateRef(pred.Expected, params)
}

func validateRef(r Ref, params map[string]Parameter) error {
	if r.Source != "literal" && r.Literal != (Value{}) {
		return errors.New("input and output references cannot carry a literal")
	}
	switch r.Source {
	case "literal":
		if r.Key != "" {
			return errors.New("literal cannot have a key")
		}
		if !scalarType(r.Literal.Type) {
			return fmt.Errorf("unsupported literal type %q", r.Literal.Type)
		}
		return r.Literal.Validate()
	case "input":
		if _, ok := params[r.Key]; !ok {
			return errors.New("unknown input reference")
		}
	case "output":
		if !namePattern.MatchString(r.Key) {
			return errors.New("invalid output reference")
		}
	default:
		return errors.New("reference source must be literal, input, or output")
	}
	return nil
}

func (p *Program) ValidateInputs(inputs map[string]Value) error {
	if len(inputs) != len(p.spec.Parameters) {
		return errors.New("inputs do not exactly match parameters")
	}
	for _, parameter := range p.spec.Parameters {
		v, ok := inputs[parameter.Name]
		if !ok || v.Type != parameter.Type {
			return fmt.Errorf("parameter %s has missing or wrong type", parameter.Name)
		}
		if err := v.Validate(); err != nil {
			return fmt.Errorf("parameter %s: %w", parameter.Name, err)
		}
		if parameter.MIMEType != "" && v.File.MIMEType != parameter.MIMEType {
			return fmt.Errorf("parameter %s must be of type %s", parameter.Name, parameter.MIMEType)
		}
		if size := v.size(); parameter.MaxBytes > 0 && size > parameter.MaxBytes {
			return fmt.Errorf("parameter %s has %d bytes, more than %d", parameter.Name, size, parameter.MaxBytes)
		}
	}
	return nil
}

func Resolve(r Ref, inputs, outputs map[string]Value) (Value, error) {
	switch r.Source {
	case "literal":
		return r.Literal, r.Literal.Validate()
	case "input":
		v, ok := inputs[r.Key]
		if !ok {
			return Value{}, errors.New("input binding unavailable")
		}
		return v, nil
	case "output":
		v, ok := outputs[r.Key]
		if !ok {
			return Value{}, errors.New("output binding unavailable")
		}
		return v, nil
	default:
		return Value{}, errors.New("invalid reference")
	}
}

func Compare(actual Value, op string, expected Value) bool {
	if op == "exists" {
		return actual.Type != ""
	}
	if actual.Type != expected.Type {
		return false
	}
	switch op {
	case "equals":
		return actual == expected
	case "not_equals":
		return actual != expected
	case "contains":
		return actual.Type == "string" && strings.Contains(actual.Text, expected.Text)
	}
	return false
}
