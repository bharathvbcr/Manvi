package xai

import (
	"net/http"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
)

// DefaultMaxTokens bounds a request that did not set its own. Unlike the
// Messages API this field is optional on the wire, but an unbounded request is
// not something a harness should send by default: a runaway generation is
// billed and is not interruptible after the fact.
const DefaultMaxTokens = 8192

// Adapter speaks the OpenAI-compatible chat-completions API.
//
// The wire itself lives in llm/openaicompat, which is shared with the local
// adapter. What stays here is what is actually xAI's: its closed model
// catalogue, its required credential, and its documented base URL. A second
// transcription of the streaming and tool-call logic would be a second place
// for those to drift.
type Adapter struct {
	*openaicompat.Adapter
}

// New builds an adapter.
func New(baseURL string, resolve func() (credentials.Secret, error)) *Adapter {
	return &Adapter{Adapter: openaicompat.New(openaicompat.Options{
		Name:             Name,
		BaseURL:          baseURL,
		DefaultBaseURL:   DefaultBaseURL,
		DefaultMaxTokens: DefaultMaxTokens,
		Validate:         ValidateRequest,
		// reasoning_effort is documented on some xAI models and refused on
		// others; the catalogue decides which, and ValidateRequest has already
		// rejected the impossible combinations by the time a request is built.
		SendReasoningEffort: true,
		Header: func() (http.Header, error) {
			secret, err := resolve()
			if err != nil {
				return nil, err
			}
			key, err := secret.Reveal()
			if err != nil {
				return nil, err
			}
			h := http.Header{}
			h.Set("Authorization", "Bearer "+key)
			return h, nil
		},
	})}
}

// Capability describes a model this adapter serves.
func (a *Adapter) Capability(model string) (llm.Capability, bool) { return Capability(model) }

// PriceOf answers budget.Pricer.
func (a *Adapter) PriceOf(model string) (budget.Prices, bool) { return PriceOf(model) }

// RejectionUnbilled answers budget.UnbilledRejector: whether an HTTP status
// proves the request was refused before the model processed it. Each status
// here is a pre-execution client refusal documented by xAI
// (https://docs.grok.com/developers/debugging) — bad request (400),
// unauthenticated (401), payment required (402), forbidden (403), not found
// (404), method not allowed (405), payload too large (413), unsupported media
// type (415), unprocessable entity (422), rate limited (429). 5xx statuses are
// not here: they can fail after processing began.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case 400, 401, 402, 403, 404, 405, 413, 415, 422, 429:
		return true
	}
	return false
}

// AttemptGateSupported declares that every Chat Completions HTTP attempt,
// retries included, goes through the shared transport admission gate: Stream's
// only HTTP calls are PostStream on the embedded openaicompat client.
// Declared on xai.Adapter rather than openaicompat.Adapter because
// local.Adapter also embeds openaicompat.Adapter and issues ungated discovery
// probes.
func (*Adapter) AttemptGateSupported() bool { return true }

// ReplayableOn answers the ReasoningReplayer question for this adapter. The
// OpenAI-compatible wire carries no reasoning field, so nothing is replayable.
func (a *Adapter) ReplayableOn(fromModel, toModel string) bool {
	return ReplayableOn(fromModel, toModel)
}
