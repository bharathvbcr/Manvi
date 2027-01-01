package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// manvi use chooses, once for the whole machine, whether Manvi runs on the
// cloud (Claude through the Anthropic API) or on a local model server.
//
// The choice is llm.provider.default in the operator's user config, the layer
// every invocation reads whichever program started it — a shell, Waylode, a
// script. So a host that starts Manvi carries no copy of the choice, and
// switching is one command rather than one per app. The environment still wins
// over it, as it wins over every setting, and the status says so rather than
// letting a saved choice look applied.
//
// Credentials are not this command's business. It reads and writes no key, no
// account and no Keychain item; the cloud is billed exactly as before (the host
// launches manvi under the key it already holds), and the status carries no
// credential state — the host checks that itself.

const useUsage = `usage:
  manvi use                      Show which one Manvi runs on, and what each mode would use
  manvi use cloud [--model ID]   Run on Claude through the Anthropic API; --model sets the main tier
  manvi use local [--base-url URL] [--model ID]
                                 Run on a local model server ('manvi local' finds them)
  manvi use bedrock [--region REGION] [--model ID]
                                 Run on Amazon Bedrock Runtime
  manvi use --json               The same status as JSON, for a host

  ('manvi global' is an alias for 'manvi use')`

const useSessionUsage = `usage:
  /use                                       Show active provider and mode
  /use cloud [--model ID]                    Switch to Claude via Anthropic API
  /use local [--base-url URL] [--model ID]   Switch to a local model server (/local finds them)
  /use bedrock [--region REGION] [--model ID]
                                             Switch to Amazon Bedrock Runtime
  /use --json                                Show status as JSON`

const useSessionSyntax = "/use [cloud|local|bedrock] [--model ID] [--base-url URL] [--region REGION] [--json]"

func useUsageFor(from surface) string {
	if from == surfaceSession {
		return useSessionUsage
	}
	return useUsage
}

func useParseError(from surface, msg string) error {
	if from == surfaceSession {
		return fmt.Errorf("/use: %s (usage: %s)", msg, useSessionSyntax)
	}
	return fmt.Errorf("manvi use: %s\n\n%s", msg, useUsage)
}

// Modes as the operator names them, and the provider each one is.
const (
	modeCloud   = "cloud"
	modeLocal   = "local"
	modeBedrock = "bedrock"
	modeOther   = "other"
)

func modeOf(provider string) string {
	switch provider {
	case anthropic.Name:
		return modeCloud
	case local.Name:
		return modeLocal
	case bedrock.Name:
		return modeBedrock
	}
	return modeOther
}

// useStatus is what `manvi use --json` answers. It is a host contract: Waylode
// reads it, so fields are added, never renamed or removed.
type useStatus struct {
	Mode         string `json:"mode"`
	Provider     string `json:"provider"`
	ProviderFrom string `json:"provider_from"`
	// UserConfig is the file the choice is saved in, or empty when this process
	// has no user config location.
	UserConfig string `json:"user_config"`
	// ShadowedBy names every environment variable set in this process that
	// overrides a saved value this mode reads.
	ShadowedBy []string `json:"shadowed_by"`
	// Model is the model this mode runs, and ModelFrom the layer that supplied
	// it: default, config, env or flag. An empty local Model is not an error:
	// the run asks the server what it serves.
	Model     string     `json:"model"`
	ModelFrom string     `json:"model_from"`
	Local     useLocal   `json:"local"`
	Cloud     useCloud   `json:"cloud"`
	Bedrock   useBedrock `json:"bedrock"`
	Warnings  []string   `json:"warnings"`
}

type useLocal struct {
	BaseURL     string `json:"base_url"`
	BaseURLFrom string `json:"base_url_from"`
	// Model is llm.local.model alone. The model a local run sends is
	// useStatus.Model, which MANVI_MODEL can override.
	Model     string `json:"model"`
	ModelFrom string `json:"model_from"`
}

type useCloud struct {
	Model     string `json:"model"`
	ModelFrom string `json:"model_from"`
}

type useBedrock struct {
	Region     string `json:"region"`
	RegionFrom string `json:"region_from"`
	Model      string `json:"model"`
	ModelFrom  string `json:"model_from"`
}

// maxLocalModelLen bounds a local model id; real ones are far shorter.
const maxLocalModelLen = 256

// runUseWithLoader is `manvi use` with lazy registry loading so `-h`/`--help`
// and `help` succeed before configuration or environment validation runs.
func runUseWithLoader(out io.Writer, loadReg func() (*flags.Registry, error), args []string, rebuild func() (*flags.Registry, error)) error {
	_, err := applyUseWithLoader(out, loadReg, args, rebuild, surfaceShell)
	return err
}

// runUse is `manvi use`. reg is the registry main already loaded, rebuild loads
// it again after a write so the status printed is what the next run will see.
func runUse(out io.Writer, reg *flags.Registry, args []string, rebuild func() (*flags.Registry, error)) error {
	_, err := applyUse(out, reg, args, rebuild, surfaceShell)
	return err
}

// applyUse is runUse that also returns the keys it wrote, none for a status or
// a help request. A host that keeps a registry alive (the face) needs them to
// carry the choice into that registry; the CLI exits and has no use for them.
func applyUse(out io.Writer, reg *flags.Registry, args []string, rebuild func() (*flags.Registry, error), from surface) ([]configPair, error) {
	return applyUseWithLoader(out, func() (*flags.Registry, error) { return reg, nil }, args, rebuild, from)
}

func applyUseWithLoader(out io.Writer, loadReg func() (*flags.Registry, error), args []string, rebuild func() (*flags.Registry, error), from surface) ([]configPair, error) {
	if helpRequested(args) {
		// Anywhere: the flag set stops at the mode, so 'use --model X cloud
		// --help' was refused as an unexpected argument rather than answered.
		_, err := fmt.Fprintln(out, useUsageFor(from))
		return nil, err
	}
	fs := flag.NewFlagSet("use", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool(clidocs.UseFlagJSON.Name, false, clidocs.UseFlagJSON.Description)
	model := fs.String(clidocs.UseFlagModel.Name, "", clidocs.UseFlagModel.Description)
	baseURL := fs.String(clidocs.UseFlagBaseURL.Name, "", clidocs.UseFlagBaseURL.Description)
	region := fs.String(clidocs.UseFlagRegion.Name, "", clidocs.UseFlagRegion.Description)
	// The mode may come before or after the flags.
	var mode string
	rest := args
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		mode, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// Asked for, so it is the answer and not a failure.
			_, werr := fmt.Fprintln(out, useUsageFor(from))
			return nil, werr
		}
		if from == surfaceSession {
			return nil, fmt.Errorf("/use: %w (usage: %s)", err, useSessionSyntax)
		}
		return nil, fmt.Errorf("manvi use: %w\n\n%s", err, useUsage)
	}
	if fs.NArg() > 0 {
		if mode != "" || fs.NArg() > 1 {
			return nil, useParseError(from, fmt.Sprintf("unexpected %q", strings.Join(fs.Args(), " ")))
		}
		mode = fs.Arg(0)
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if mode == "help" {
		_, err := fmt.Fprintln(out, useUsageFor(from))
		return nil, err
	}
	if mode != "" && mode != modeCloud && mode != modeLocal && mode != modeBedrock {
		return nil, useParseError(from, fmt.Sprintf("%q is not a mode; use 'cloud', 'local', or 'bedrock'", mode))
	}
	if (given["model"] || given["base-url"] || given["region"]) && mode == "" {
		return nil, useParseError(from, "--model, --base-url, and --region go with 'cloud', 'local', or 'bedrock'")
	}
	if given["base-url"] && mode != modeLocal {
		return nil, useParseError(from, fmt.Sprintf("--base-url goes with '%s local'", commandInvocation("use", from)))
	}
	if given["region"] && mode != modeBedrock {
		return nil, useParseError(from, fmt.Sprintf("--region goes with '%s bedrock'", commandInvocation("use", from)))
	}

	reg, err := loadReg()
	if err != nil {
		return nil, err
	}

	cmdPrefix := commandInvocation("use", from)
	var written []configPair
	if mode != "" {
		pairs, err := useChange(mode, *model, *baseURL, *region, given)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", cmdPrefix, mode, err)
		}
		path, err := userConfigPath()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cmdPrefix, err)
		}
		if err := refuseUserConfigInside(path, projectRoot()); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdPrefix, err)
		}
		if err := setUserConfigValues(path, pairs); err != nil {
			return nil, fmt.Errorf("%s: %w", cmdPrefix, err)
		}
		written = pairs
		if reg, err = rebuild(); err != nil {
			return nil, fmt.Errorf("%s: %w: %w", cmdPrefix, errSavedButUnloadable, err)
		}
	}

	status := useStatusFor(reg)
	if *asJSON {
		return written, json.NewEncoder(out).Encode(status)
	}
	return written, printUseStatus(out, status, from, len(written) > 0)
}

type configPair struct{ key, value string }

// errSavedButUnloadable is a choice written to the user config that the
// settings then failed to load with: on disk, and in force nowhere.
var errSavedButUnloadable = errors.New("saved, but the settings no longer load")

// useChange validates the request and names every key it writes. Nothing has
// been written when it returns an error.
func useChange(mode, model, baseURL, region string, given map[string]bool) ([]configPair, error) {
	provider := anthropic.Name
	switch mode {
	case modeLocal:
		provider = local.Name
	case modeBedrock:
		provider = bedrock.Name
	}
	pairs := []configPair{{flags.LLMDefaultProvider, provider}}
	if given["model"] {
		model = strings.TrimSpace(model)
		switch mode {
		case modeCloud:
			if _, ok := anthropic.Capability(model); !ok {
				return nil, fmt.Errorf("%q is not in the Anthropic catalogue (it serves: %s)", model, strings.Join(anthropic.Models(), ", "))
			}
			pairs = append(pairs, configPair{tierModelKey(agents.TierMain), model})
		case modeBedrock:
			if err := checkLocalModelID(model); err != nil {
				return nil, fmt.Errorf("bedrock model id: %w", err)
			}
			pairs = append(pairs, configPair{bedrockModelKey, model})
		default:
			if err := checkLocalModelID(model); err != nil {
				return nil, err
			}
			pairs = append(pairs, configPair{flags.LLMLocalModel, model})
		}
	}
	if given["base-url"] {
		if err := checkLocalBaseURL(baseURL); err != nil {
			return nil, err
		}
		pairs = append(pairs, configPair{flags.LLMLocalBaseURL, baseURL})
	}
	if given["region"] {
		region = strings.TrimSpace(region)
		if err := checkBedrockRegion(region); err != nil {
			return nil, err
		}
		pairs = append(pairs, configPair{bedrockRegionKey, region})
	}
	return pairs, nil
}

func checkBedrockRegion(region string) error {
	if region == "" || len(region) > 64 {
		return fmt.Errorf("the AWS region must be 1 to 64 bytes")
	}
	for _, r := range region {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
			return fmt.Errorf("the AWS region %q contains an invalid character", region)
		}
	}
	return nil
}

// checkLocalModelID refuses what cannot be one model id on one config line.
func checkLocalModelID(model string) error {
	if model == "" || len(model) > maxLocalModelLen {
		return fmt.Errorf("the local model id must be 1 to %d bytes", maxLocalModelLen)
	}
	for _, r := range model {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '#' || r == '"' || r == '\'' {
			return fmt.Errorf("the local model id %q contains a character a model id does not", model)
		}
	}
	return nil
}

// checkLocalBaseURL accepts what the local adapter can use: an http or https
// URL with a host, carrying no credential, query or fragment. A host that is
// not on this machine is allowed, as it is in the setting; the adapter then
// requires a key for it, and the status warns.
func checkLocalBaseURL(raw string) error {
	if raw != strings.TrimSpace(raw) || raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \t\r\n#\"'") {
		return fmt.Errorf("%q is not a base URL", raw)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("%q is not an http(s) base URL with a host", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q must not carry credentials, a query or a fragment", raw)
	}
	return nil
}

// useStatusFor reads the mode in force and what each mode would use, through
// the registry the next run builds.
func useStatusFor(reg *flags.Registry) useStatus {
	provider, origin, _ := reg.String(flags.LLMDefaultProvider)
	s := useStatus{Provider: provider, ProviderFrom: originName(origin), Mode: modeOf(provider),
		ShadowedBy: []string{}, Warnings: []string{}}
	if path, err := userConfigPath(); err == nil {
		s.UserConfig = path
	}
	envModel := strings.TrimSpace(os.Getenv("MANVI_MODEL"))

	cloudModel, _, _, _ := mainModel(reg)
	_, tierOrigin, _ := reg.String(tierModelKey(agents.TierMain))
	s.Cloud = useCloud{Model: cloudModel, ModelFrom: originName(tierOrigin)}
	if envModel != "" {
		s.Cloud.ModelFrom = originName(flags.OriginEnv)
	}

	base, baseOrigin, _ := reg.String(flags.LLMLocalBaseURL)
	localModel, localOrigin, _ := reg.String(flags.LLMLocalModel)
	s.Local = useLocal{BaseURL: base, BaseURLFrom: originName(baseOrigin), Model: strings.TrimSpace(localModel), ModelFrom: originName(localOrigin)}

	bedrockRegion, bedrockRegionOrigin, _ := reg.String(bedrockRegionKey)
	bedrockModel, bedrockModelOrigin, _ := reg.String(bedrockModelKey)
	s.Bedrock = useBedrock{
		Region:     strings.TrimSpace(bedrockRegion),
		RegionFrom: originName(bedrockRegionOrigin),
		Model:      strings.TrimSpace(bedrockModel),
		ModelFrom:  originName(bedrockModelOrigin),
	}

	switch s.Mode {
	case modeCloud:
		s.Model, s.ModelFrom = s.Cloud.Model, s.Cloud.ModelFrom
	case modeLocal:
		s.Model, s.ModelFrom = s.Local.Model, s.Local.ModelFrom
		if envModel != "" {
			s.Model, s.ModelFrom = envModel, originName(flags.OriginEnv)
		}
		if !transport.IsLoopbackURL(base) {
			s.Warnings = append(s.Warnings, "the local base URL is not on this machine, so the local adapter will not send a request without a key for it (LOCAL_API_KEY)")
		}
	case modeBedrock:
		s.Model, s.ModelFrom = s.Bedrock.Model, s.Bedrock.ModelFrom
		if envModel != "" {
			s.Model, s.ModelFrom = envModel, originName(flags.OriginEnv)
		}
	default:
		s.ModelFrom = originName(flags.OriginDefault)
		if envModel != "" {
			s.Model, s.ModelFrom = envModel, originName(flags.OriginEnv)
		}
	}

	shadow := func(key string, origin flags.Origin) {
		if origin == flags.OriginEnv {
			s.ShadowedBy = append(s.ShadowedBy, flags.EnvKey(key))
		}
	}
	shadow(flags.LLMDefaultProvider, origin)
	if envModel != "" {
		s.ShadowedBy = append(s.ShadowedBy, "MANVI_MODEL")
	}
	switch s.Mode {
	case modeCloud:
		shadow(tierModelKey(agents.TierMain), tierOrigin)
	case modeLocal:
		shadow(flags.LLMLocalBaseURL, baseOrigin)
		shadow(flags.LLMLocalModel, localOrigin)
	case modeBedrock:
		shadow(bedrockRegionKey, bedrockRegionOrigin)
		shadow(bedrockModelKey, bedrockModelOrigin)
	}
	return s
}

// originName is the origin as the host reads it: default, config, env or flag
// (the registry calls a value set on human authority an override).
func originName(o flags.Origin) string {
	if o == flags.OriginOverride {
		return "flag"
	}
	return string(o)
}

// humanConfigOrigin refines the "config" origin label for human output so an
// operator can tell whether a setting came from the global user config or the
// repository's .devcouncil/config.yaml. The JSON contract keeps "config".
func humanConfigOrigin(origin, key string, fromUser map[string]bool) string {
	if origin != string(flags.OriginConfig) {
		return origin
	}
	if fromUser[key] || (isUserConfigKey(key) && key != flags.LLMLocalModel) {
		return "user config"
	}
	return "repo config"
}

func printUseStatus(out io.Writer, s useStatus, from surface, mutated bool) error {
	fromUser := userConfigKeys()
	providerFrom := humanConfigOrigin(s.ProviderFrom, flags.LLMDefaultProvider, fromUser)
	cloudFrom := humanConfigOrigin(s.Cloud.ModelFrom, tierModelKey(agents.TierMain), fromUser)
	localBaseFrom := humanConfigOrigin(s.Local.BaseURLFrom, flags.LLMLocalBaseURL, fromUser)
	localModelFrom := humanConfigOrigin(s.Local.ModelFrom, flags.LLMLocalModel, fromUser)
	bedrockRegionFrom := humanConfigOrigin(s.Bedrock.RegionFrom, bedrockRegionKey, fromUser)
	bedrockModelFrom := humanConfigOrigin(s.Bedrock.ModelFrom, bedrockModelKey, fromUser)
	modelFrom := s.ModelFrom
	switch s.Mode {
	case modeCloud:
		modelFrom = cloudFrom
	case modeLocal:
		modelFrom = localModelFrom
	case modeBedrock:
		modelFrom = bedrockModelFrom
	}

	var b strings.Builder
	if s.Mode == modeOther {
		fmt.Fprintf(&b, "manvi runs on %s (from %s)\n", s.Provider, providerFrom)
	} else {
		fmt.Fprintf(&b, "manvi runs on %s: %s (from %s)\n", s.Mode, s.Provider, providerFrom)
	}
	for _, name := range s.ShadowedBy {
		fmt.Fprintf(&b, "  %s is set in this environment and wins over the saved value for this run\n", name)
	}
	if s.Model != "" {
		fmt.Fprintf(&b, "model  %s (from %s)\n", s.Model, modelFrom)
	}
	if from == surfaceShell || !mutated {
		fmt.Fprintf(&b, "cloud  main tier %s (from %s)\n", s.Cloud.Model, cloudFrom)
		local := s.Local.Model
		if local == "" {
			local = "whatever the server serves"
		}
		fmt.Fprintf(&b, "local  %s (from %s) · model %s (from %s)\n", s.Local.BaseURL, localBaseFrom, local, localModelFrom)
		fmt.Fprintf(&b, "bedrock  %s (from %s) · model %s (from %s)\n", s.Bedrock.Region, bedrockRegionFrom, s.Bedrock.Model, bedrockModelFrom)
	}
	for _, w := range s.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if from == surfaceShell && s.UserConfig != "" {
		fmt.Fprintf(&b, "saved in %s; 'manvi use cloud', 'manvi use local', or 'manvi use bedrock' switches every app that runs manvi\n", s.UserConfig)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// setUserConfigValues sets top-level keys in the user config, creating the file
// when there is none and keeping every other line as it was.
//
// It edits text rather than re-rendering parsed settings, so the operator's
// comments and order survive, and it checks the result by parsing it: every
// other setting must read back unchanged and each key written must read back as
// its value, or nothing is written. A key the file sets in nested form is not
// rewritten — there is no line to replace without restructuring the block — and
// the refusal says where to edit it.
func setUserConfigValues(path string, pairs []configPair) error {
	// A symlinked config is edited where it points, not replaced by the rename.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	// Read, edit, and write again when the file changed in between: another
	// manvi (a face's /use, a shell's 'manvi use') that saved meanwhile would
	// otherwise lose its edit to a file built from the contents before it.
	for attempt := 0; ; attempt++ {
		err := editUserConfig(path, pairs)
		if !errors.Is(err, errUserConfigChanged) || attempt == 4 {
			return err
		}
	}
}

// errUserConfigChanged is the user config changing between this edit's read
// and its write.
var errUserConfigChanged = errors.New("the user config changed while it was being edited")

func editUserConfig(path string, pairs []configPair) error {
	old, err := os.ReadFile(path) // #nosec G304 -- the operator's own user-config path from userConfigPath, symlink-resolved above; not external input
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	before, err := flags.ParseConfigLayer(bytes.NewReader(old))
	if err != nil {
		return fmt.Errorf("%s does not parse, so it is not rewritten: %w", path, err)
	}
	var lines []string
	if len(old) > 0 {
		lines = strings.Split(strings.TrimRight(string(old), "\n"), "\n")
	}
	changed := map[string]string{}
	for _, p := range pairs {
		changed[p.key] = p.value
		entry := p.key + ": " + p.value
		if at, ok := before.Lines[p.key]; ok {
			i := at - 1
			if i < 0 || i >= len(lines) || !strings.HasPrefix(lines[i], p.key+":") {
				return fmt.Errorf("%s sets %s in nested form on line %d; change it there by hand", path, p.key, at)
			}
			lines[i] = entry
		} else {
			lines = append(lines, entry)
		}
	}
	updated := []byte(strings.Join(lines, "\n") + "\n")

	after, err := flags.ParseConfigLayer(bytes.NewReader(updated))
	if err != nil {
		return fmt.Errorf("the edited %s would not parse, so it was not written: %w", path, err)
	}
	expected := len(before.Values)
	for key, value := range changed {
		if after.Values[key] != value {
			return fmt.Errorf("the edited %s reads %s back as %q, not %q; it was not written", path, key, after.Values[key], value)
		}
		if _, had := before.Values[key]; !had {
			expected++
		}
	}
	for k, v := range before.Values {
		if _, ours := changed[k]; !ours && after.Values[k] != v {
			return fmt.Errorf("editing %s would change %s; it was not written", path, k)
		}
	}
	if len(after.Values) != expected {
		return fmt.Errorf("editing %s would add or drop a setting it was not asked to; it was not written", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	beforeUserConfigWrite(path)
	now, err := os.ReadFile(path) // #nosec G304 -- the same operator-owned path read above
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if !bytes.Equal(now, old) {
		return errUserConfigChanged
	}
	return writeFileAtomic(path, updated, 0o600)
}

// beforeUserConfigWrite runs just before the edited user config is written,
// so a test can stand in for another process editing the file in that window.
var beforeUserConfigWrite = func(string) {}

// renameFile is os.Rename, replaceable so a test can fail the last step.
var renameFile = os.Rename

// writeFileAtomic replaces path through a temporary file in its directory, so a
// concurrent reader sees the old file or the new one, never half of either, and
// a failure at any step leaves the old file and no temporary behind.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameFile(name, path)
}
