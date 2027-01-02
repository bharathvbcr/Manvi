package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// DevcontainerResolution holds the audited, safe subset extracted from a
// repository's .devcontainer/devcontainer.json (or .devcontainer.json).
type DevcontainerResolution struct {
	Path            string
	Spec            policy.DevcontainerSpec
	Audit           policy.DevcontainerAudit
	Image           string
	WorkspaceFolder string
	Env             map[string]string
}

// LoadDevcontainerSpec locates and parses .devcontainer/devcontainer.json (or
// .devcontainer.json) under workspaceRoot, stripping JSONC comments and trailing
// commas per the Development Containers specification.
func LoadDevcontainerSpec(workspaceRoot string) (policy.DevcontainerSpec, string, bool, error) {
	candidates := []string{
		filepath.Join(workspaceRoot, ".devcontainer", "devcontainer.json"),
		filepath.Join(workspaceRoot, ".devcontainer.json"),
	}
	var foundPath string
	for _, p := range candidates {
		info, err := os.Stat(p)
		if err == nil && !info.IsDir() {
			foundPath = p
			break
		}
	}
	if foundPath == "" {
		return policy.DevcontainerSpec{}, "", false, nil
	}

	// #nosec G304 -- foundPath is strictly anchored under workspaceRoot to .devcontainer/devcontainer.json or .devcontainer.json.
	raw, err := os.ReadFile(foundPath)
	if err != nil {
		return policy.DevcontainerSpec{}, foundPath, true, fmt.Errorf("sandbox: read %s: %w", foundPath, err)
	}
	clean := stripJSONC(raw)
	var spec policy.DevcontainerSpec
	if err := json.Unmarshal(clean, &spec); err != nil {
		return policy.DevcontainerSpec{}, foundPath, true, fmt.Errorf("sandbox: parse %s: %w", foundPath, err)
	}
	return spec, foundPath, true, nil
}

// ResolveDevcontainer loads and audits the workspace's devcontainer.json using
// DevCouncil's canonical policy.EvaluateDevcontainer. Dangerous privileges
// (privileged, capAdd, securityOpt, runArgs, sensitive host mounts) are refused
// fail-closed unless breakGlass is explicitly enabled (hard-blocked findings
// remain refused).
func ResolveDevcontainer(workspaceRoot string, allowDevcontainer, breakGlass bool) (*DevcontainerResolution, error) {
	if !allowDevcontainer {
		return nil, nil
	}
	spec, path, found, err := LoadDevcontainerSpec(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}

	strict := !breakGlass
	audit := policy.EvaluateDevcontainer(spec, strict)
	if !audit.Allowed {
		return nil, fmt.Errorf("sandbox: devcontainer %s rejected by policy (%s): %s",
			path, audit.Verdict, strings.Join(audit.BlockedReasons, "; "))
	}

	env := make(map[string]string, len(spec.ContainerEnv)+len(spec.RemoteEnv))
	for k, v := range spec.ContainerEnv {
		env[k] = v
	}
	for k, v := range spec.RemoteEnv {
		env[k] = v
	}

	if spec.Image != "" {
		if err := ValidateContainerImage(spec.Image); err != nil {
			return nil, fmt.Errorf("sandbox: devcontainer %s: %w", path, err)
		}
	}

	// Validate any explicit devcontainer workspaceFolder strictly against
	// mount injection, path traversal, root '/', and reserved container paths.
	wsFolder := ""
	if spec.WorkspaceFolder != "" {
		validated, err := validateContainerWorkspaceFolder(spec.WorkspaceFolder)
		if err != nil {
			return nil, fmt.Errorf("sandbox: devcontainer %s: %w", path, err)
		}
		wsFolder = validated
	}

	if spec.Image == "" && spec.Build == nil && spec.DockerFile == "" && spec.DockerComposeFile == nil {
		return nil, errors.New("sandbox: devcontainer.json must declare an image, build, or dockerFile")
	}

	return &DevcontainerResolution{
		Path:            path,
		Spec:            spec,
		Audit:           audit,
		Image:           spec.Image,
		WorkspaceFolder: wsFolder,
		Env:             env,
	}, nil
}

// stripJSONC removes // line comments, /* */ block comments, and trailing commas
// outside JSON string literals so standard devcontainer.json files parse cleanly.
func stripJSONC(src []byte) []byte {
	noComments := make([]byte, 0, len(src))
	inString := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				noComments = append(noComments, '\n')
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < len(src) {
				i++
			}
			continue
		}
		noComments = append(noComments, c)
	}

	// Remove trailing commas before '}' or ']'.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}
