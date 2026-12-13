// Package budget re-exports the shared schema v3 budget ledger and metered
// provider wrapper from github.com/bharathvbcr/DevCouncil/backend/llm/budget.
package budget

import (
	shared "github.com/bharathvbcr/DevCouncil/backend/llm/budget"
)

const (
	OpBudgetReserve          = shared.OpBudgetReserve
	OpBudgetTransportResult  = shared.OpBudgetTransportResult
	OpBudgetSettle           = shared.OpBudgetSettle
	OpBudgetRetain           = shared.OpBudgetRetain
	CatalogSchemaVersion     = shared.CatalogSchemaVersion
	DefaultHostRPCTimeout    = shared.DefaultHostRPCTimeout
	ErrCodeBudgetExhausted   = shared.ErrCodeBudgetExhausted
	PricingSourceManviBudget = shared.PricingSourceManviBudget
	PromptOverheadTokens     = shared.PromptOverheadTokens
)

var (
	ErrExhausted    = shared.ErrExhausted
	DefaultCatalog  = shared.DefaultCatalog
	FallbackPriceOf = shared.FallbackPriceOf
	Inspect         = shared.Inspect
	NewHostAuthorizer = shared.NewHostAuthorizer
	Open            = shared.Open
	OpenWithLimits  = shared.OpenWithLimits
	ParseCatalog    = shared.ParseCatalog
	ProcessRunID    = shared.ProcessRunID
	ReconcileAt     = shared.ReconcileAt
	TaskIDFromContext = shared.TaskIDFromContext
	USD             = shared.USD
	WithTaskID      = shared.WithTaskID
)

type (
	Attempt           = shared.Attempt
	Authorizer        = shared.Authorizer
	Bucket            = shared.Bucket
	Catalog           = shared.Catalog
	CatalogModel      = shared.CatalogModel
	CostReporter      = shared.CostReporter
	HostAuthorizer    = shared.HostAuthorizer
	HostRPCCaller     = shared.HostRPCCaller
	HostRPCError      = shared.HostRPCError
	Ledger            = shared.Ledger
	Limits            = shared.Limits
	MaxTokensReporter = shared.MaxTokensReporter
	Pricer            = shared.Pricer
	Prices            = shared.Prices
	Provider          = shared.Provider
	Rates             = shared.Rates
	ReserveRequest    = shared.ReserveRequest
	RetainRequest     = shared.RetainRequest
	SearchBounder     = shared.SearchBounder
	SettleRequest     = shared.SettleRequest
	Snapshot          = shared.Snapshot
	UnbilledRejector  = shared.UnbilledRejector
	UsageReporter     = shared.UsageReporter
)
