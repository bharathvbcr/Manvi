package serve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

const (
	prSARIFVersion210        = "2.1.0"
	prSARIFMaxInputBytes     = 16 << 20
	prSARIFMaxResultsPerFile = 5000
	prSARIFGapType           = "external_sast"
	prSARIFFixedMessage      = "External static analysis or linter finding detected."
)

type prSARIFLog struct {
	Version string       `json:"version"`
	Runs    []prSARIFRun `json:"runs"`
}

type prSARIFRun struct {
	Tool    prSARIFTool     `json:"tool"`
	Results []prSARIFResult `json:"results"`
}

type prSARIFTool struct {
	Driver prSARIFDriver `json:"driver"`
}

type prSARIFDriver struct {
	Name  string        `json:"name"`
	Rules []prSARIFRule `json:"rules,omitempty"`
}

type prSARIFRule struct {
	ID                   string `json:"id"`
	DefaultConfiguration *struct {
		Level string `json:"level"`
	} `json:"defaultConfiguration,omitempty"`
	Properties *struct {
		SecuritySeverity json.RawMessage `json:"security-severity,omitempty"`
	} `json:"properties,omitempty"`
}

type prSARIFResult struct {
	RuleID       string `json:"ruleId"`
	RuleIndex    *int   `json:"ruleIndex,omitempty"`
	Level        string `json:"level"`
	Kind         string `json:"kind,omitempty"`
	Suppressions []struct {
		Status string `json:"status,omitempty"`
	} `json:"suppressions,omitempty"`
	Properties *struct {
		SecuritySeverity json.RawMessage `json:"security-severity,omitempty"`
	} `json:"properties,omitempty"`
	Locations []struct {
		PhysicalLocation *struct {
			ArtifactLocation *struct {
				URI string `json:"uri"`
			} `json:"artifactLocation,omitempty"`
			Region *struct {
				StartLine int `json:"startLine"`
			} `json:"region,omitempty"`
		} `json:"physicalLocation,omitempty"`
	} `json:"locations,omitempty"`
}

// mergePRGateSARIFInputs parses optional external SARIF 2.1.0 files and merges
// privacy-safe `external_sast` findings into gate. On any unreadable, malformed,
// oversize, or unsupported SARIF file, it fails closed by recording a degraded
// item and setting Outcome=error / ExitCode=2.
func mergePRGateSARIFInputs(gate *prgate.Report, paths []string) {
	if gate == nil || len(paths) == 0 {
		return
	}
	type parsedItem struct {
		tool     string
		ruleID   string
		severity string
		path     string
		line     int
	}
	var (
		items    []parsedItem
		degraded bool
	)

	addDegraded := func(code, p, msg string) {
		degraded = true
		gate.Degraded = append(gate.Degraded, prgate.DegradedItem{
			Code:    code,
			Path:    redactPRSARIFPath(normalizePRSARIFPath(p)),
			Message: msg,
		})
	}

	for _, rawPath := range paths {
		p := strings.TrimSpace(rawPath)
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			addDegraded("sarif_input_unreadable", p, "External SARIF input file could not be read.")
			continue
		}
		if info.Size() > prSARIFMaxInputBytes {
			addDegraded("sarif_input_too_large", p, "External SARIF input file exceeded the maximum allowed size.")
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			addDegraded("sarif_input_unreadable", p, "External SARIF input file could not be read.")
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, prSARIFMaxInputBytes+1))
		_ = f.Close()
		if readErr != nil {
			addDegraded("sarif_input_unreadable", p, "External SARIF input file could not be read.")
			continue
		}
		if len(data) > prSARIFMaxInputBytes {
			addDegraded("sarif_input_too_large", p, "External SARIF input file exceeded the maximum allowed size.")
			continue
		}
		var doc prSARIFLog
		if err := json.Unmarshal(bytes.TrimSpace(data), &doc); err != nil {
			addDegraded("sarif_parse_failed", p, "External SARIF input file could not be parsed as valid SARIF 2.1.0.")
			continue
		}
		if strings.TrimSpace(doc.Version) != prSARIFVersion210 {
			addDegraded("sarif_unsupported_version", p, "External SARIF input file uses an unsupported SARIF schema version.")
			continue
		}
		if doc.Runs == nil {
			addDegraded("sarif_parse_failed", p, "External SARIF input file could not be parsed as valid SARIF 2.1.0.")
			continue
		}

		for _, run := range doc.Runs {
			tool := sanitizePRSARIFToken(strings.ToLower(run.Tool.Driver.Name), 48)
			rulesByID := make(map[string]prSARIFRule, len(run.Tool.Driver.Rules))
			for _, r := range run.Tool.Driver.Rules {
				if r.ID != "" {
					rulesByID[r.ID] = r
				}
			}
			for _, res := range run.Results {
				if len(items) >= prSARIFMaxResultsPerFile {
					break
				}
				switch strings.ToLower(strings.TrimSpace(res.Kind)) {
				case "pass", "notapplicable", "informational":
					continue
				}
				suppressed := false
				for _, sup := range res.Suppressions {
					st := strings.ToLower(strings.TrimSpace(sup.Status))
					if st == "" || st == "accepted" {
						suppressed = true
						break
					}
				}
				if suppressed {
					continue
				}
				ruleID := strings.TrimSpace(res.RuleID)
				var matchedRule *prSARIFRule
				if ruleID == "" && res.RuleIndex != nil && *res.RuleIndex >= 0 && *res.RuleIndex < len(run.Tool.Driver.Rules) {
					r := run.Tool.Driver.Rules[*res.RuleIndex]
					ruleID = strings.TrimSpace(r.ID)
					matchedRule = &r
				} else if r, ok := rulesByID[ruleID]; ok {
					matchedRule = &r
				}
				ruleID = sanitizePRSARIFToken(ruleID, 96)

				level := strings.ToLower(strings.TrimSpace(res.Level))
				if level == "" && matchedRule != nil && matchedRule.DefaultConfiguration != nil {
					level = strings.ToLower(strings.TrimSpace(matchedRule.DefaultConfiguration.Level))
				}
				sev := "medium"
				secScore := parsePRSARIFSecScore(res.Properties)
				if secScore < 0 && matchedRule != nil {
					secScore = parsePRSARIFSecScore(matchedRule.Properties)
				}
				switch {
				case secScore >= 7.0 || level == "error":
					sev = "high"
				case level == "note" || level == "none":
					sev = "low"
				}

				var locPath string
				var locLine int
				for _, loc := range res.Locations {
					if loc.PhysicalLocation == nil {
						continue
					}
					if loc.PhysicalLocation.ArtifactLocation != nil {
						locPath = normalizePRSARIFPath(loc.PhysicalLocation.ArtifactLocation.URI)
					}
					if loc.PhysicalLocation.Region != nil && loc.PhysicalLocation.Region.StartLine > 0 {
						locLine = loc.PhysicalLocation.Region.StartLine
					}
					if locPath != "" || locLine > 0 {
						break
					}
				}
				items = append(items, parsedItem{
					tool:     tool,
					ruleID:   ruleID,
					severity: sev,
					path:     redactPRSARIFPath(locPath),
					line:     locLine,
				})
			}
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].tool != items[j].tool {
			return items[i].tool < items[j].tool
		}
		if items[i].ruleID != items[j].ruleID {
			return items[i].ruleID < items[j].ruleID
		}
		if items[i].path != items[j].path {
			return items[i].path < items[j].path
		}
		if items[i].line != items[j].line {
			return items[i].line < items[j].line
		}
		return items[i].severity < items[j].severity
	})

	seen := make(map[string]struct{}, len(items))
	for idx, it := range items {
		key := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", it.tool, it.ruleID, it.path, it.line, it.severity)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		blocking := it.severity == "high" && gate.Mode != "advisory"
		gate.Findings = append(gate.Findings, prgate.FindingItem{
			ID:       fmt.Sprintf("external_sast:%s:%s:%d", it.tool, it.ruleID, idx+1),
			GapType:  prSARIFGapType,
			Severity: it.severity,
			Blocking: blocking,
			Path:     it.path,
			Line:     it.line,
			Message:  prSARIFFixedMessage,
		})
		if blocking {
			gate.Summary.BlockingFindings++
		} else {
			gate.Summary.AdvisoryFindings++
		}
	}

	gate.Summary.Degraded = len(gate.Degraded)
	if degraded {
		gate.Outcome = prgate.OutcomeError
		gate.ExitCode = prgate.ExitError
		if gate.ErrorCode == "" {
			gate.ErrorCode = "degraded"
		}
	} else if gate.Summary.BlockingFindings > 0 && gate.Outcome == prgate.OutcomeSuccess {
		gate.Outcome = prgate.OutcomeFailure
		gate.ExitCode = prgate.ExitFail
	}
}

func parsePRSARIFSecScore(props *struct {
	SecuritySeverity json.RawMessage `json:"security-severity,omitempty"`
}) float64 {
	if props == nil || len(props.SecuritySeverity) == 0 {
		return -1
	}
	raw := strings.Trim(strings.TrimSpace(string(props.SecuritySeverity)), `"`)
	if raw == "" || raw == "null" {
		return -1
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return -1
	}
	return v
}

func normalizePRSARIFPath(rawURI string) string {
	s := strings.TrimSpace(rawURI)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = u.Path
		} else {
			s = s[len("file://"):]
		}
	}
	if u, err := url.PathUnescape(s); err == nil {
		s = u
	}
	s = strings.TrimLeft(strings.ReplaceAll(s, "\\", "/"), "/")
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == "/" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func redactPRSARIFPath(p string) string {
	if p == "" {
		return ""
	}
	if policy.SecretPathSpelling(p) {
		return policy.WithheldSecretPath
	}
	return p
}

func sanitizePRSARIFToken(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxBytes; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-' || c == '/' || c == ':' || c == '@' {
			b.WriteByte(c)
		}
	}
	out := strings.Trim(b.String(), "/:")
	if out == "" {
		return "unknown"
	}
	return out
}
