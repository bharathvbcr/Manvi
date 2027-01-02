package serve

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// The classes of endpoint a work.review.pr review's requests can go to.
const (
	// PRReviewEndpointAWSBedrock is Amazon Bedrock Runtime under the
	// operator's AWS credentials: the default, and the only one when
	// MANVI_PR_REVIEW_PROVIDER is unset.
	PRReviewEndpointAWSBedrock = "aws_bedrock"
	// PRReviewEndpointAnthropicAPI is the Anthropic API under the operator's
	// own key (MANVI_PR_REVIEW_PROVIDER=anthropic).
	PRReviewEndpointAnthropicAPI = "anthropic_api"
	// PRReviewEndpointLoopback is a model server on this machine, proven by
	// its base URL (MANVI_PR_REVIEW_PROVIDER=local).
	PRReviewEndpointLoopback = "loopback"
)

// ErrPRReviewProviderNotAllowed marks a provider work.review.pr refuses to
// send a pull request to. PRReviewDeps.NewProvider wraps it for a selection
// outside the allowlist, and the op answers E_BAD_REQUEST.
var ErrPRReviewProviderNotAllowed = errors.New("work.review.pr sends pull requests only to bedrock, anthropic, or a local model server on loopback")

// PRReviewProviderInfo names the provider a review's requests went to, the
// class of endpoint it is, the resolved endpoint URL, and the canonical model
// identifiers used by the reviewers.
type PRReviewProviderInfo struct {
	Name             string   `json:"name"`
	EndpointClass    string   `json:"endpoint_class" contract:"enum=aws_bedrock|anthropic_api|loopback"`
	ResolvedEndpoint string   `json:"resolved_endpoint,omitempty"`
	ModelsUsed       []string `json:"models_used,omitempty"`
}

// baseURLReporter is a provider that can say where it sends requests.
type baseURLReporter interface{ BaseURL() string }

// prReviewEndpointClass is the endpoint class of an operator-selected review
// provider, or E_BAD_REQUEST when it is not one work.review.pr may use: only
// bedrock, anthropic, and local, and local only when its base URL is on
// loopback. A metering wrapper is looked through, never removed.
func prReviewEndpointClass(p llm.Provider) (string, *Error) {
	inspect := p
	if bp, ok := p.(*budget.Provider); ok && bp.Inner != nil {
		inspect = bp.Inner
	}
	switch name := inspect.Name(); name {
	case bedrock.Name:
		return PRReviewEndpointAWSBedrock, nil
	case "anthropic":
		return PRReviewEndpointAnthropicAPI, nil
	case "local":
		reporter, ok := inspect.(baseURLReporter)
		if !ok {
			return "", badRequest("%v: the local provider cannot report its base URL, so it cannot be shown to be on loopback", ErrPRReviewProviderNotAllowed)
		}
		if err := checkPRReviewLoopbackURL(reporter.BaseURL()); err != nil {
			return "", badRequest("%v: %v", ErrPRReviewProviderNotAllowed, err)
		}
		return PRReviewEndpointLoopback, nil
	default:
		return "", badRequest("%v; provider %q is not allowed", ErrPRReviewProviderNotAllowed, name)
	}
}

// checkPRReviewLoopbackURL accepts a base URL whose host is localhost, an
// address in 127.0.0.0/8, or ::1. Any other host is refused, including one
// that is not an address: a name other than localhost is not resolved, so
// what it points at cannot change after the check.
func checkPRReviewLoopbackURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("local base URL %q does not parse to a host", raw)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("local base URL %q is not on loopback (127.0.0.0/8, ::1 or localhost)", raw)
}

// prReviewMetering splits a provider into what is metered, the authority
// already metering it and the prices it meters at: a *budget.Provider's Inner,
// Authority and price policy, or p itself and nil. The authority is kept in force
// by stacking the review's own envelope inside it, never dropped.
func prReviewMetering(p llm.Provider) (llm.Provider, budget.Authorizer, budget.PricePolicy) {
	if bp, ok := p.(*budget.Provider); ok && bp.Inner != nil {
		return bp.Inner, bp.Authority(), bp.EffectivePricePolicy()
	}
	return p, nil, nil
}

// regionReporter is a provider that can report its AWS region.
type regionReporter interface{ Region() string }

// sanitizeEndpointURL strips any embedded credentials, query string, and
// fragment from a provider base URL so attested provenance identifies the
// endpoint without ever leaking tokens.
func sanitizeEndpointURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(trimmed, "/")
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// prReviewResolvedEndpoint returns the canonical sanitized endpoint URL for a
// review provider (unwrapping *budget.Provider if present).
func prReviewResolvedEndpoint(p llm.Provider, endpointClass string) string {
	if p == nil {
		return "lappi-pr"
	}
	inspect := p
	if bp, ok := p.(*budget.Provider); ok && bp.Inner != nil {
		inspect = bp.Inner
	}
	if reporter, ok := inspect.(baseURLReporter); ok {
		if sanitized := sanitizeEndpointURL(reporter.BaseURL()); sanitized != "" {
			return sanitized
		}
	}
	switch endpointClass {
	case PRReviewEndpointAWSBedrock:
		if rr, ok := inspect.(regionReporter); ok && strings.TrimSpace(rr.Region()) != "" {
			return fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", strings.TrimSpace(rr.Region()))
		}
		return fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", bedrock.DefaultRegion)
	case PRReviewEndpointAnthropicAPI:
		return anthropic.DefaultBaseURL
	case PRReviewEndpointLoopback:
		return "loopback"
	default:
		return ""
	}
}

// prReviewModelsUsed returns the sorted, deduplicated list of canonical model
// identifiers used across reviewer runs.
func prReviewModelsUsed(runs []dc.ReviewerRun) []string {
	if len(runs) == 0 {
		return nil
	}
	models := make([]string, 0, len(runs))
	for _, r := range runs {
		if m := strings.TrimSpace(r.Model); m != "" {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		return nil
	}
	slices.Sort(models)
	return slices.Compact(models)
}

// resolveManviBuildProvenance resolves the Manvi binary version and VCS commit
// from explicit overrides or Go's embedded runtime/debug.BuildInfo.
func resolveManviBuildProvenance(versionOverride, commitOverride string, info *debug.BuildInfo, ok bool) (version, commit string) {
	version = strings.TrimSpace(versionOverride)
	commit = strings.TrimSpace(commitOverride)
	var vcsModified string
	if ok && info != nil {
		if version == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			version = strings.TrimSpace(info.Main.Version)
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if commit == "" {
					commit = strings.TrimSpace(s.Value)
				}
			case "vcs.modified":
				vcsModified = strings.TrimSpace(s.Value)
			}
		}
	}
	if commit != "" && vcsModified == "true" && !strings.HasSuffix(commit, "-dirty") {
		commit += "-dirty"
	}
	if version == "" {
		version = "devel"
	}
	if commit == "" {
		commit = "unknown"
	}
	return version, commit
}

func currentManviBuildProvenance(versionOverride, commitOverride string) (string, string) {
	info, ok := debug.ReadBuildInfo()
	return resolveManviBuildProvenance(versionOverride, commitOverride, info, ok)
}
