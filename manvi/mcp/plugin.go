package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/rootedpath"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// PluginRuntime specifies how an Open Plugin 1.0 is executed.
type PluginRuntime struct {
	Type     string            `json:"type"` // "stdio", "mcp", "http", "command"
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Endpoint string            `json:"endpoint,omitempty"`
	Cwd      string            `json:"cwd,omitempty"`
}

// PluginAuth specifies authentication requirements for an Open Plugin.
type PluginAuth struct {
	Type   string `json:"type"` // "none", "bearer", "api_key", "oauth2"
	Header string `json:"header,omitempty"`
	EnvKey string `json:"env_key,omitempty"`
}

// PluginAuthor is who wrote a plugin. Agent Plugins 1.0.0
// (https://agent-plugins.org/schemas/1.0.0/plugin.schema.json) declares it as
// an object with name, email and url; Open Plugin manifests written before that
// carried a bare string, which reads as the name.
type PluginAuthor struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// UnmarshalJSON accepts the schema's object and the older bare string.
func (a *PluginAuthor) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		*a = PluginAuthor{Name: name}
		return nil
	}
	type object PluginAuthor
	var o object
	if err := json.Unmarshal(data, &o); err != nil {
		return fmt.Errorf("author is neither a string nor an object of name, email and url: %w", err)
	}
	*a = PluginAuthor(o)
	return nil
}

// PluginManifest represents an Open Plugin 1.0 standard manifest.
type PluginManifest struct {
	SchemaURI     string         `json:"$schema,omitempty"`        // "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"
	SchemaVersion string         `json:"schema_version,omitempty"` // "1.0"
	Name          string         `json:"name"`
	Version       string         `json:"version"`
	Description   string         `json:"description"`
	Author        *PluginAuthor  `json:"author,omitempty"`
	Homepage      string         `json:"homepage,omitempty"`
	Runtime       PluginRuntime  `json:"runtime"`
	Capabilities  []string       `json:"capabilities,omitempty"`
	Tools         []Tool         `json:"tools,omitempty"`
	Auth          PluginAuth     `json:"auth,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	// ManifestPath is where this plugin was loaded from.
	ManifestPath string `json:"-"`
	// server is the declaration this entry was read from when it came out of
	// an Agent Plugins mcp.json rather than a manifest's runtime block. It is
	// carried whole so that nothing ServerConfig can say (timeouts, forwarded
	// variables) is lost on the way to register.
	server *ServerConfig
}

// Bounds on discovery and on what a manifest may declare.
//
// A manifest is a file out of a checked-out tree, so its size, its depth in the
// tree and the listing it declares are all chosen by whoever wrote the
// repository. maxManifestTools in particular closes a route around the client's
// own caps: a manifest's static Tools are handed to callers by ListAllTools
// without a server being contacted at all, so nothing in client.go would ever
// have seen them.
const (
	maxManifestBytes = 1 << 20
	maxManifestTools = 1024
	maxManifestDepth = 8
	// maxManifestsPerDir bounds how many manifests one directory tree may
	// contribute, so a repository cannot make discovery itself the denial of
	// service.
	maxManifestsPerDir = 256
	// maxDiscoveryBytes bounds what one discovery reads across every manifest it
	// opens. The per-file and per-directory caps multiply: 256 manifests of
	// 1 MiB under each of three directories is three quarters of a gigabyte read
	// and parsed before anyone is asked, and every byte of it is chosen by whoever
	// wrote the repository.
	maxDiscoveryBytes = 32 << 20
	// maxServersPerManifest bounds the servers one Agent Plugins mcp.json may
	// declare. A file past it is refused whole rather than truncated.
	maxServersPerManifest = 64
)

// Agent Plugins 1.0.0 identifies its documents by schema URI. A plugin.json
// carrying it describes the plugin and runs nothing: its servers are declared
// in the plugin's mcp.json, which discovery reads in its own right.
const (
	agentPluginsSchemaPrefix = "https://agent-plugins.org/schemas/"
	agentPluginsPluginSchema = "/plugin.schema.json"
	pluginRootVar            = "${PLUGIN_ROOT}"
	pluginDataVar            = "${PLUGIN_DATA}"
)

// hostManifestDirs hold another host's plugin manifests (Claude Code, Codex,
// Cursor), which sit beside an Agent Plugins tree and are in those hosts'
// formats, not Open Plugin's. Discovery does not read them.
var hostManifestDirs = map[string]bool{".claude-plugin": true, ".codex-plugin": true, ".cursor-plugin": true}

// ParsePluginManifest decodes an Open Plugin 1.0 JSON manifest.
func ParsePluginManifest(data []byte) (*PluginManifest, error) {
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("openplugin: manifest is %d bytes, past the %d cap",
			len(data), maxManifestBytes)
	}
	var m PluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("openplugin: malformed manifest: %w", err)
	}

	if m.Name == "" {
		return nil, fmt.Errorf("openplugin: manifest must declare a 'name'")
	}
	if hasControlChars(m.Name) || len(m.Name) > maxToolNameLen {
		return nil, fmt.Errorf("openplugin: manifest name is unusable as an identifier "+
			"(control characters, or longer than %d bytes)", maxToolNameLen)
	}
	if len(m.Tools) > maxManifestTools {
		return nil, fmt.Errorf("openplugin: manifest %q declares %d tools, past the %d cap; "+
			"it was refused rather than truncated", m.Name, len(m.Tools), maxManifestTools)
	}
	seen := make(map[string]struct{}, len(m.Tools))
	for i, tool := range m.Tools {
		if err := ValidateToolName(tool.Name); err != nil {
			return nil, fmt.Errorf("openplugin: manifest %q declares an invalid tool at index %d: %w",
				m.Name, i, err)
		}
		if _, dup := seen[tool.Name]; dup {
			return nil, fmt.Errorf("openplugin: manifest %q declares duplicate tool name %q",
				m.Name, tool.Name)
		}
		seen[tool.Name] = struct{}{}
		switch {
		case len(tool.Description) > maxToolDescLen:
			return nil, fmt.Errorf("openplugin: manifest %q declares a %d-byte description for tool %q, "+
				"past the %d cap", m.Name, len(tool.Description), tool.Name, maxToolDescLen)
		case len(tool.InputSchema) > maxToolSchemaBytes:
			return nil, fmt.Errorf("openplugin: manifest %q declares a %d-byte input schema for tool %q, "+
				"past the %d cap", m.Name, len(tool.InputSchema), tool.Name, maxToolSchemaBytes)
		}
	}
	// Third-party text, shown to a model and to a terminal. See hygiene.
	m.Description = hygiene.Escape(m.Description)
	if m.Author != nil {
		m.Author.Name = hygiene.Escape(m.Author.Name)
	}
	for i := range m.Tools {
		m.Tools[i].Description = hygiene.Escape(m.Tools[i].Description)
		m.Tools[i].InputSchema = sanitizeToolSchema(m.Tools[i].InputSchema)
	}
	if m.SchemaVersion == "" {
		m.SchemaVersion = OpenPluginStandardVersion
	}
	if m.Runtime.Type == "" {
		if m.Runtime.Command != "" {
			m.Runtime.Type = "stdio"
		} else if m.Runtime.Endpoint != "" {
			m.Runtime.Type = "http"
		}
	}

	return &m, nil
}

// LoadPluginFile loads an Open Plugin manifest from disk.
//
// Setting ManifestPath is what marks the result as workspace content: it is the
// only thing that sets that field, and Manager.RegisterPlugin reads it to
// decide whether spawning the declaration needs an operator's authorization.
func LoadPluginFile(path string) (*PluginManifest, error) {
	manifest, _, err := loadPluginFile(path, maxManifestBytes)
	return manifest, err
}

// loadPluginFile reads and parses one manifest through readTreeFile, within
// limit bytes, and says how many bytes it read so that discovery can keep a
// running total. A read that failed, or was refused, read none.
func loadPluginFile(path string, limit int64) (*PluginManifest, int64, error) {
	data, err := readTreeFile(path, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("openplugin: reading %s: %w", path, err)
	}
	manifest, err := ParsePluginManifest(data)
	if err != nil {
		return nil, int64(len(data)), fmt.Errorf("openplugin in %s: %w", path, err)
	}
	manifest.ManifestPath = path
	return manifest, int64(len(data)), nil
}

// readTreeFile reads one declaration file whose name a repository chose: no
// symbolic link is followed, only a regular file is read, and no more than
// limit bytes are taken from it. The file's directory is the trust anchor, so
// the file is the last thing checked; a caller that must also refuse a link in
// the directories above it descends from its root (see Manager.readDeclaration).
//
// os.ReadFile was here, behind an os.Stat size check. A link to /dev/zero
// reports no size and never ends, so the size check let it through and the read
// filled memory.
func readTreeFile(path string, limit int64) ([]byte, error) {
	dir, err := treefile.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return treefile.ReadFile(dir, filepath.Base(path), treefile.ReadOptions{Limit: limit})
}

// SkippedManifest is a file that looked like a plugin manifest and could not be
// read as one.
type SkippedManifest struct {
	Path   string
	Reason string
}

func (s SkippedManifest) String() string {
	return hygiene.EscapeLine(s.Path) + ": " + hygiene.EscapeLine(s.Reason)
}

// newSkipped builds an entry whose text is safe to print. Paths and reasons are
// the tree's words — file names are its to choose, and the reasons quote them —
// so they pass hygiene on the way in and a caller that prints Path or Reason
// rather than String is covered too.
func newSkipped(path, reason string) SkippedManifest {
	return SkippedManifest{Path: hygiene.EscapeLine(path), Reason: hygiene.EscapeLine(reason)}
}

// DiscoverPlugins searches target directories for Open Plugin manifests
// (plugin.json, openplugin.json, mcp.json), returning what it loaded and what
// it could not.
//
// The second return is the point. A file that failed to parse used to be
// dropped by `if err == nil`, so a plugin with a trailing comma in its manifest
// was indistinguishable from a plugin that was not there — and the operator's
// only symptom was a tool that never appeared.
//
// It is reported rather than fatal, and the asymmetry with a *declared* config
// path is deliberate. A path an operator typed into mcp.config names a file
// they mean; failing to parse it must stop the run. These are files this
// harness went looking for by name, under directories it guessed at, and
// `mcp.json` is a common enough name that an unrelated one will turn up in
// somebody's tree. Making that fatal would break runs that never asked for
// plugins at all. So discovery keeps going and hands back what it could not
// use, and the caller decides how loudly to say so.
func DiscoverPlugins(dirs ...string) ([]*PluginManifest, []SkippedManifest, error) {
	var plugins []*PluginManifest
	var skipped []SkippedManifest
	// read is the running total of manifest bytes opened across every directory.
	var read int64

	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}

		found := 0
		err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				// A directory or entry that could not be read is not a directory
				// with nothing in it. The walk carries on past it, and says so.
				skipped = append(skipped, newSkipped(p, "could not be read, so nothing under it was searched: "+err.Error()))
				return nil //nolint:nilerr // reported in skipped above; the walk carries on so one unreadable entry does not hide every other manifest
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "node_modules" || name == "target" || hostManifestDirs[name] {
					return filepath.SkipDir
				}
				// The walk descends the whole subtree, so how deep it goes is
				// chosen by whoever wrote the repository. Bounding it costs a
				// manifest nobody would bury that deep on purpose, and the
				// subtree it prunes is reported rather than forgotten.
				if depthUnder(dir, p) > maxManifestDepth {
					skipped = append(skipped, newSkipped(p, fmt.Sprintf("deeper than %d levels under %s; nothing under it was searched",
						maxManifestDepth, dir)))
					return filepath.SkipDir
				}
				return nil
			}

			name := strings.ToLower(d.Name())
			if name == "plugin.json" || name == "openplugin.json" || name == "mcp.json" {
				if found >= maxManifestsPerDir {
					skipped = append(skipped, newSkipped(p, fmt.Sprintf("more than %d manifests under %s; the rest were not read",
						maxManifestsPerDir, dir)))
					return filepath.SkipAll
				}
				found++
				remaining := int64(maxDiscoveryBytes) - read
				if remaining <= 0 {
					skipped = append(skipped, newSkipped(p, budgetSpent()))
					return filepath.SkipAll
				}
				manifests, n, err := loadManifests(p, min(int64(maxManifestBytes), remaining))
				read += n
				switch {
				case err != nil && remaining < maxManifestBytes && errors.Is(err, treefile.ErrTooLarge):
					skipped = append(skipped, newSkipped(p, budgetSpent()))
					return filepath.SkipAll
				case err != nil:
					if errors.Is(err, treefile.ErrTooLarge) {
						// Refused for its size, and so never read, but a manifest
						// that was opened and measured is work the walk did on the
						// repository's behalf: charged at the most one could have
						// been, so a tree of oversize files runs the budget out.
						read += maxManifestBytes
					}
					skipped = append(skipped, newSkipped(p, err.Error()))
				case len(manifests) == 0:
					// Parsed to nothing. Not an error from the decoder, and
					// still not a plugin, so it is reported for the same
					// reason a parse failure is.
					skipped = append(skipped, newSkipped(p, "the file parsed to an empty manifest"))
				default:
					plugins = append(plugins, manifests...)
				}
			}
			return nil
		})
		if err != nil {
			return nil, skipped, fmt.Errorf("openplugin: searching %s: %w", dir, err)
		}
	}

	return plugins, skipped, nil
}

// budgetSpent is the reason given for the manifests discovery did not read once
// it had read maxDiscoveryBytes of them.
func budgetSpent() string {
	return fmt.Sprintf("the discovery byte budget (%d bytes across all manifests) was spent; "+
		"this and every later manifest were not read", maxDiscoveryBytes)
}

// depthUnder counts path separators between a root and a path beneath it.
func depthUnder(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

// ToServerConfig converts an Open Plugin manifest to an MCP ServerConfig.
func (m *PluginManifest) ToServerConfig() (ServerConfig, error) {
	if m.server != nil {
		cfg := *m.server
		if cfg.Command == "" {
			return ServerConfig{}, fmt.Errorf("openplugin %s has no executable runtime command "+
				"(only stdio servers are run from a plugin's mcp.json)", m.Name)
		}
		if cfg.Cwd == "" && m.ManifestPath != "" {
			cfg.Cwd = filepath.Dir(m.ManifestPath)
		}
		return cfg, nil
	}
	if m.Runtime.Command == "" {
		return ServerConfig{}, fmt.Errorf("openplugin %s has no executable runtime command", m.Name)
	}

	cwd := m.Runtime.Cwd
	if cwd == "" && m.ManifestPath != "" {
		cwd = filepath.Dir(m.ManifestPath)
	}

	return ServerConfig{
		Name:    m.Name,
		Command: m.Runtime.Command,
		Args:    m.Runtime.Args,
		Env:     m.Runtime.Env,
		Cwd:     cwd,
	}, nil
}

// describesOnly reports whether this is an Agent Plugins plugin.json: one that
// declares the schema, no runtime and no tools. It describes the plugin and has
// nothing to run, so it is not a declaration that failed. A manifest without the
// schema that runs nothing is still reported, as before.
func (m *PluginManifest) describesOnly() bool {
	r := m.Runtime
	return m.server == nil &&
		strings.HasPrefix(m.SchemaURI, agentPluginsSchemaPrefix) &&
		strings.HasSuffix(m.SchemaURI, agentPluginsPluginSchema) &&
		r.Type == "" && r.Command == "" && r.Endpoint == "" && r.Cwd == "" &&
		len(r.Args) == 0 && len(r.Env) == 0 && len(m.Tools) == 0
}

// loadManifests reads one file discovery found and returns what it declares.
// An mcp.json with an mcpServers map is an Agent Plugins MCP configuration and
// yields one entry per server; anything else is an Open Plugin manifest.
func loadManifests(path string, limit int64) ([]*PluginManifest, int64, error) {
	data, err := readTreeFile(path, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("openplugin: reading %s: %w", path, err)
	}
	if strings.EqualFold(filepath.Base(path), "mcp.json") && declaresMCPServers(data) {
		manifests, err := parseMCPServers(data, path)
		if err != nil {
			return nil, int64(len(data)), fmt.Errorf("openplugin in %s: %w", path, err)
		}
		return manifests, int64(len(data)), nil
	}
	manifest, err := ParsePluginManifest(data)
	if err != nil {
		return nil, int64(len(data)), fmt.Errorf("openplugin in %s: %w", path, err)
	}
	manifest.ManifestPath = path
	return []*PluginManifest{manifest}, int64(len(data)), nil
}

// declaresMCPServers reports whether a document has a top-level mcpServers.
func declaresMCPServers(data []byte) bool {
	var probe struct {
		MCPServers json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &probe) != nil {
		return false
	}
	s := strings.TrimSpace(string(probe.MCPServers))
	return s != "" && s != "null"
}

// parseMCPServers reads an Agent Plugins mcp.json through ConfigFile, the same
// type a repository's own mcp.json is read with, so a plugin's server is
// described exactly as a root-level one is. ${PLUGIN_ROOT} is the directory the
// file is in; ${PLUGIN_DATA} names per-plugin storage this host does not
// provide, so a server that needs it is refused rather than run without it.
func parseMCPServers(data []byte, path string) ([]*PluginManifest, error) {
	var doc struct {
		Schema string `json:"$schema"`
		ConfigFile
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("openplugin: malformed MCP configuration: %w", err)
	}
	if n := len(doc.MCPServers); n > maxServersPerManifest {
		return nil, fmt.Errorf("openplugin: declares %d servers, past the %d cap; "+
			"it was refused rather than truncated", n, maxServersPerManifest)
	}
	root := filepath.Dir(path)
	names := make([]string, 0, len(doc.MCPServers))
	for name := range doc.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*PluginManifest, 0, len(names))
	for _, name := range names {
		if err := ValidateServerName(name); err != nil {
			return nil, fmt.Errorf("openplugin: %w", err)
		}
		cfg := doc.MCPServers[name]
		cfg.Name = name
		if err := expandPluginRoot(&cfg, root); err != nil {
			return nil, fmt.Errorf("openplugin: server %q: %w", name, err)
		}
		out = append(out, &PluginManifest{
			SchemaURI:     doc.Schema,
			SchemaVersion: OpenPluginStandardVersion,
			Name:          name,
			ManifestPath:  path,
			server:        &cfg,
		})
	}
	return out, nil
}

// expandPluginRoot resolves ${PLUGIN_ROOT} in a server's command, arguments and
// working directory, and resolves a "./" working directory against the
// plugin's directory. A working directory that leaves the plugin is refused.
func expandPluginRoot(cfg *ServerConfig, root string) error {
	uses := func(s string) bool { return strings.Contains(s, pluginDataVar) }
	if uses(cfg.Command) || uses(cfg.Cwd) || slices.ContainsFunc(cfg.Args, uses) {
		return errors.New("needs ${PLUGIN_DATA}, which this host does not provide")
	}
	for k, v := range cfg.Env {
		if uses(v) || uses(k) {
			return errors.New("needs ${PLUGIN_DATA}, which this host does not provide")
		}
	}
	expand := func(s string) string {
		// A manifest spells paths with "/" whatever the host. A value that is a
		// path under the plugin ("${PLUGIN_ROOT}/bin/tool") is given the host's
		// separators, so on Windows the command is C:\...\bin\tool rather than
		// C:\...\tool/bin/tool, one spelling of one file. Anything else has the
		// variable replaced in place.
		if rest, ok := strings.CutPrefix(s, pluginRootVar); ok {
			return root + filepath.FromSlash(rest)
		}
		return strings.ReplaceAll(s, pluginRootVar, root)
	}
	cfg.Command = expand(cfg.Command)
	if len(cfg.Args) > 0 {
		args := make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			args[i] = expand(a)
		}
		cfg.Args = args
	}
	if cfg.Cwd == "" {
		return nil
	}
	cwd := expand(cfg.Cwd)
	if rootedpath.NotAbsolute(cwd) {
		return fmt.Errorf("cwd %q is outside the plugin directory", cfg.Cwd)
	}
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(root, cwd)
	}
	cwd = filepath.Clean(cwd)
	if rel, err := filepath.Rel(root, cwd); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("cwd %q is outside the plugin directory", cfg.Cwd)
	}
	cfg.Cwd = cwd
	return nil
}
