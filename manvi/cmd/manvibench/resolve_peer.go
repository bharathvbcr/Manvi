package main

import (
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// ResolvePeerConfig holds the inputs for the read-only `manvibench resolve-peer`
// subcommand.
type ResolvePeerConfig struct {
	Peer          string
	Endpoint      string
	Model         string
	Workspace     string
	Prompt        string
	PrivateTmpDir string
	Binaries      map[string]string
}

// ResolvedPeerCommand is the JSON payload returned by `manvibench resolve-peer`.
type ResolvedPeerCommand struct {
	Peer        string            `json:"peer"`
	Argv        []string          `json:"argv"`
	Env         map[string]string `json:"env"`
	ConfigPaths []string          `json:"config_paths,omitempty"`
}

// ResolvePeerCommand resolves the canonical CLI argv, childenv-filtered
// non-credential environment variables, and any ephemeral config file paths for
// a local peer driver without executing the peer binary.
func ResolvePeerCommand(cfg ResolvePeerConfig) (ResolvedPeerCommand, error) {
	peer := strings.ToLower(strings.TrimSpace(cfg.Peer))
	if peer == "" {
		return ResolvedPeerCommand{}, fmt.Errorf("resolve-peer: --peer is required")
	}
	prompt := cfg.Prompt
	if strings.TrimSpace(prompt) == "" {
		return ResolvedPeerCommand{}, fmt.Errorf("resolve-peer: --prompt is required")
	}

	req := EpisodeRequest{
		Task:          Task{Instruction: prompt},
		SandboxDir:    strings.TrimSpace(cfg.Workspace),
		PrivateTmpDir: strings.TrimSpace(cfg.PrivateTmpDir),
		Provider:      "local",
		Model:         strings.TrimSpace(cfg.Model),
		BaseURL:       strings.TrimSpace(cfg.Endpoint),
	}

	var (
		argv        []string
		extraEnv    []string
		configPaths []string
	)

	driverKey := peer
	if peer == "manvi" {
		driverKey = "manvi-cli"
	}

	drv, err := ResolveDriver(driverKey, DriverFactoryConfig{Binaries: cfg.Binaries})
	if err != nil {
		return ResolvedPeerCommand{}, fmt.Errorf("resolve-peer: %w", err)
	}

	switch d := drv.(type) {
	case *ManviCLIDriver:
		bin := strings.TrimSpace(d.Binary)
		if bin == "" {
			bin = "manvi"
		}
		argv = []string{bin, "run", "--json", "-p", prompt}
		extraEnv = manviCLIFlagEnv(req)
		if baseURL := effectiveLocalBaseURL(req); baseURL != "" {
			extraEnv = append(extraEnv, "OPENAI_BASE_URL="+baseURL)
		}
	case *GenericCLIDriver:
		bin := strings.TrimSpace(d.Binary)
		if bin == "" {
			bin = d.DriverName
		}
		var args []string
		if d.BuildArgsWithCaps != nil {
			args, _ = d.BuildArgsWithCaps(req, prompt, ProbedCapabilities{})
		} else if d.BuildArgs != nil {
			args = d.BuildArgs(req, prompt)
		} else {
			args = []string{prompt}
		}
		argv = append([]string{bin}, args...)
		if d.BuildEnv != nil {
			extraEnv = d.BuildEnv(req)
		}
	default:
		return ResolvedPeerCommand{}, fmt.Errorf("resolve-peer: peer %q does not support external CLI resolution", peer)
	}

	for _, kv := range extraEnv {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PI_CODING_AGENT_DIR" && strings.TrimSpace(v) != "" {
			configPaths = append(configPaths, filepath.Join(v, "models.json"))
		}
	}

	merged := mergeNonCredentialEnv(childenv.Inherit(), extraEnv)
	envMap := make(map[string]string, len(merged))
	for _, kv := range merged {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		envMap[k] = v
	}

	return ResolvedPeerCommand{
		Peer:        peer,
		Argv:        argv,
		Env:         envMap,
		ConfigPaths: configPaths,
	}, nil
}

func runResolvePeerCLI(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("manvibench resolve-peer", flag.ContinueOnError)
	var cfg ResolvePeerConfig
	fs.StringVar(&cfg.Peer, "peer", "", "Peer harness name (manvi, aider, opencode, pi, openhands, swe-agent)")
	fs.StringVar(&cfg.Endpoint, "endpoint", "", "Local OpenAI-compatible endpoint URL")
	fs.StringVar(&cfg.Model, "model", "", "Model ID")
	fs.StringVar(&cfg.Workspace, "workspace", "", "Workspace directory path")
	fs.StringVar(&cfg.Prompt, "prompt", "", "Prompt text")
	fs.StringVar(&cfg.PrivateTmpDir, "private-tmp-dir", "", "Private temporary directory for ephemeral peer config files")

	if err := fs.Parse(args); err != nil {
		return err
	}

	resolved, err := ResolvePeerCommand(cfg)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(resolved)
	if err != nil {
		return fmt.Errorf("resolve-peer: marshal output: %w", err)
	}
	_, err = fmt.Fprintf(out, "%s\n", raw)
	return err
}
