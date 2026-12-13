// Package llm re-exports the shared Go LLM provider, message, and settlement
// types from github.com/bharathvbcr/DevCouncil/backend/llm so Manvi and
// DevCouncil share a single implementation with zero code duplication.
package llm

import (
	shared "github.com/bharathvbcr/DevCouncil/backend/llm"
)

type (
	AssistantProvenance = shared.AssistantProvenance
	BlockKind           = shared.BlockKind
	CallEvidence        = shared.CallEvidence
	CallFraming         = shared.CallFraming
	CallID              = shared.CallID
	CallSettlement      = shared.CallSettlement
	CallVerdict         = shared.CallVerdict
	Capability          = shared.Capability
	Catalogue           = shared.Catalogue
	Chunk               = shared.Chunk
	ChunkKind           = shared.ChunkKind
	Content             = shared.Content
	ContentBlock        = shared.ContentBlock
	DecodingReport      = shared.DecodingReport
	Drop                = shared.Drop
	ImageBlock          = shared.ImageBlock
	MalformedCall       = shared.MalformedCall
	Message             = shared.Message
	Provider            = shared.Provider
	ReasoningBlock      = shared.ReasoningBlock
	ReasoningReplayer   = shared.ReasoningReplayer
	Registry            = shared.Registry
	Request             = shared.Request
	Response            = shared.Response
	ResultKey           = shared.ResultKey
	Role                = shared.Role
	StopReason          = shared.StopReason
	Stream              = shared.Stream
	TextBlock           = shared.TextBlock
	ToolCallBlock       = shared.ToolCallBlock
	ToolResultBlock     = shared.ToolResultBlock
	ToolSchema          = shared.ToolSchema
	Usage               = shared.Usage
	UsageReporter       = shared.UsageReporter
)

const (
	KindText       = shared.KindText
	KindReasoning  = shared.KindReasoning
	KindImage      = shared.KindImage
	KindToolCall   = shared.KindToolCall
	KindToolResult = shared.KindToolResult

	FramingRequired = shared.FramingRequired
	FramingOptional = shared.FramingOptional
	FramingNone     = shared.FramingNone

	CallComplete   = shared.CallComplete
	CallCutByLimit = shared.CallCutByLimit
	CallUnusable   = shared.CallUnusable

	ChunkText          = shared.ChunkText
	ChunkReasoning     = shared.ChunkReasoning
	ChunkToolCallStart = shared.ChunkToolCallStart
	ChunkToolCallDelta = shared.ChunkToolCallDelta
	ChunkDone          = shared.ChunkDone

	RoleSystem    = shared.RoleSystem
	RoleUser      = shared.RoleUser
	RoleAssistant = shared.RoleAssistant

	StopEndTurn   = shared.StopEndTurn
	StopToolUse   = shared.StopToolUse
	StopMaxTokens = shared.StopMaxTokens
	StopRefusal   = shared.StopRefusal
	StopPause     = shared.StopPause
	StopOther     = shared.StopOther
)

var (
	BindsThinkingToHistory    = shared.BindsThinkingToHistory
	BlockSendable             = shared.BlockSendable
	CloneMessages             = shared.CloneMessages
	DropSignedReasoning       = shared.DropSignedReasoning
	HitOutputCap              = shared.HitOutputCap
	MessageReasoningReplayable = shared.MessageReasoningReplayable
	NewRegistry               = shared.NewRegistry
	PrepareHistoryFor         = shared.PrepareHistoryFor
	RefuseDuplicateIDs        = shared.RefuseDuplicateIDs
	SettleCall                = shared.SettleCall
	TruncateForMessage        = shared.TruncateForMessage
)
