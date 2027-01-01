package serve

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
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

// PRReviewProviderInfo names the provider a review's requests went to and the
// class of endpoint it is.
type PRReviewProviderInfo struct {
	Name          string `json:"name"`
	EndpointClass string `json:"endpoint_class" contract:"enum=aws_bedrock|anthropic_api|loopback"`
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
