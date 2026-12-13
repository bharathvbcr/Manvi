// Package transport re-exports the shared HTTP/SSE transport layer from
// github.com/bharathvbcr/DevCouncil/backend/llm/transport.
package transport

import (
	shared "github.com/bharathvbcr/DevCouncil/backend/llm/transport"
)

const (
	DefaultFirstTokenTimeout   = shared.DefaultFirstTokenTimeout
	DefaultHostedHeaderTimeout = shared.DefaultHostedHeaderTimeout
	DefaultHostedStallTimeout  = shared.DefaultHostedStallTimeout
	DefaultMaxRetryAfter       = shared.DefaultMaxRetryAfter
	MaxDecodedResponseBytes    = shared.MaxDecodedResponseBytes
	MaxEventBytes              = shared.MaxEventBytes
	MaxFrameBytes              = shared.MaxFrameBytes
	RetainedAccumulatorBytes   = shared.RetainedAccumulatorBytes

	AttemptNotSent  = shared.AttemptNotSent
	AttemptRejected = shared.AttemptRejected
	AttemptAccepted = shared.AttemptAccepted
	AttemptUnknown  = shared.AttemptUnknown
)

var (
	DefaultRetryPolicy     = shared.DefaultRetryPolicy
	FirstTokenBudget       = shared.FirstTokenBudget
	FrameFields            = shared.FrameFields
	IsLoopbackURL          = shared.IsLoopbackURL
	LocalLoopbackTransport = shared.LocalLoopbackTransport
	New                    = shared.New
	NewSSE                 = shared.NewSSE
	NewSSEWithLimits       = shared.NewSSEWithLimits
	NewSSEWithStall        = shared.NewSSEWithStall
	PreflightStream        = shared.PreflightStream
	SplitFrame             = shared.SplitFrame
	StreamFailure          = shared.StreamFailure
	TruncatedStream        = shared.TruncatedStream
	WithAttemptGate        = shared.WithAttemptGate
	WithRetryObserver      = shared.WithRetryObserver
)

type (
	AttemptGate            = shared.AttemptGate
	AttemptGatedProvider   = shared.AttemptGatedProvider
	AttemptInfo            = shared.AttemptInfo
	AttemptResult          = shared.AttemptResult
	AttemptState           = shared.AttemptState
	Client                 = shared.Client
	ErrCrossOriginRedirect = shared.ErrCrossOriginRedirect
	ErrHeaderTimeout       = shared.ErrHeaderTimeout
	ErrOversizedEvent      = shared.ErrOversizedEvent
	ErrOversizedFrame      = shared.ErrOversizedFrame
	ErrStalled             = shared.ErrStalled
	ErrTooManyRedirects    = shared.ErrTooManyRedirects
	Error                  = shared.Error
	Event                  = shared.Event
	FrameJudge             = shared.FrameJudge
	RetryInfo              = shared.RetryInfo
	RetryObserver          = shared.RetryObserver
	RetryPolicy            = shared.RetryPolicy
	SSE                    = shared.SSE
	StallClock             = shared.StallClock
	StallTimer             = shared.StallTimer
	StreamAccepted         = shared.StreamAccepted
)
