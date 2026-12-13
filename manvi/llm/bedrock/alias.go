// Package bedrock re-exports the shared AWS Bedrock Runtime adapter from
// github.com/bharathvbcr/DevCouncil/backend/llm/bedrock and bridges Manvi's
// credentials.Secret resolver.
package bedrock

import (
	shared "github.com/bharathvbcr/DevCouncil/backend/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	Name                    = shared.Name
	DefaultRegion           = shared.DefaultRegion
	DefaultModel            = shared.DefaultModel
	AnthropicBedrockVersion = shared.AnthropicBedrockVersion
	ServiceTierDefault      = shared.ServiceTierDefault
	ServiceTierFlex         = shared.ServiceTierFlex
	ServiceTierBatch        = shared.ServiceTierBatch
)

type (
	Adapter = shared.Adapter
	Config  = shared.Config
	Secret  = shared.Secret
)

var (
	Capability     = shared.Capability
	IsValidModelID = shared.IsValidModelID
	IsValidRegion  = shared.IsValidRegion
	Models         = shared.Models
	PriceOf        = shared.PriceOf
)

// New constructs a shared Bedrock Runtime adapter using Manvi's credentials.Secret resolver.
func New(cfg Config, resolve func() (credentials.Secret, error)) *Adapter {
	var bridged func() (shared.Secret, error)
	if resolve != nil {
		bridged = func() (shared.Secret, error) {
			return resolve()
		}
	}
	return shared.New(cfg, bridged)
}
