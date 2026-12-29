package bedrock

import (
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// cachePointBytesPerToken estimates tokens from bytes. A wrong estimate costs
// nothing: Bedrock answers a point under the model's minimum normally and
// caches nothing for it.
const cachePointBytesPerToken = 4

// converseCachePoint marks the end of a prefix Bedrock should cache. No ttl:
// the default lifetime outlasts a tool round, and it is the only cache write
// every price table has a rate for.
type converseCachePoint struct {
	CachePoint converseCachePointType `json:"cachePoint"`
}

type converseCachePointType struct {
	Type string `json:"type"`
}

var defaultCachePoint = converseCachePoint{CachePoint: converseCachePointType{Type: "default"}}

// withPromptCache marks a model that takes explicit cache points through
// Converse: the least prefix it caches, and whether messages take a point as
// well as the system prompt and the tools.
func withPromptCache(c llm.Capability, minTokens int, messages bool) llm.Capability {
	c.CachePointMinTokens = minTokens
	c.CachePointInMessages = messages
	return c
}

// addConverseCachePoints ends the tools, the system prompt and the first
// message with a cache point, where the model takes one there and the prefix up
// to it is long enough to be cached. A model that is not marked keeps the body
// it always had, byte for byte.
//
// Only a request that offers tools gets those: its next request resends this
// whole prefix with the tool results after it. A one-shot call has no next
// request, and would pay the higher cache-write price for nothing.
//
// A request that shares the start of its first message with others
// (llm.Request.CachePrefixBlocks) gets a point there too, tools or not: the
// other requests read it.
func addConverseCachePoints(body *converseBody, req llm.Request) {
	c, ok := Capability(req.Model)
	if !ok || c.CachePointMinTokens <= 0 {
		return
	}
	if body.ToolConfig == nil {
		addConverseSharedPoint(body, req, c, len(req.System))
		return
	}
	// Bedrock counts a prefix in this order: tools, system, messages.
	prefix := 0
	longEnough := func() bool { return prefix/cachePointBytesPerToken >= c.CachePointMinTokens }

	for _, t := range req.Tools {
		prefix += len(t.Name) + len(t.Description) + len(t.InputSchema)
	}
	if longEnough() {
		body.ToolConfig.Tools = append(body.ToolConfig.Tools, defaultCachePoint)
	}
	if len(body.System) > 0 {
		prefix += len(req.System)
		if longEnough() {
			body.System = append(body.System, defaultCachePoint)
		}
	}
	// The first message is the one no later request changes: a reviewer's holds
	// the whole diff and its context.
	first := slices.IndexFunc(req.Messages, func(m llm.Message) bool { return m.Role != llm.RoleSystem })
	if !c.CachePointInMessages || first < 0 || req.Messages[first].Role != llm.RoleUser {
		return
	}
	addConverseSharedPoint(body, req, c, prefix)
	// A point goes after text: one after an empty block is refused.
	content := req.Messages[first].Content
	if n := len(content); n == 0 || !isNonEmptyText(content[n-1]) {
		return
	}
	for _, blk := range content {
		if t, ok := blk.(llm.TextBlock); ok {
			prefix += len(t.Text)
		}
	}
	if longEnough() {
		body.Messages[0].Content = append(body.Messages[0].Content, defaultCachePoint)
	}
}

// addConverseSharedPoint ends the blocks of the first message that other
// requests share with a cache point. prefix is the bytes before that message.
// The last block is not one it marks: the point at the end of the message
// already covers it.
func addConverseSharedPoint(body *converseBody, req llm.Request, c llm.Capability, prefix int) {
	n := req.CachePrefixBlocks
	if n <= 0 || !c.CachePointInMessages || len(req.Messages) == 0 || req.Messages[0].Role != llm.RoleUser {
		return
	}
	content := req.Messages[0].Content
	if n >= len(content) || len(body.Messages[0].Content) != len(content) {
		return
	}
	for _, blk := range content[:n] {
		text, ok := blk.(llm.TextBlock)
		if !ok || strings.TrimSpace(text.Text) == "" {
			return
		}
		prefix += len(text.Text)
	}
	if prefix/cachePointBytesPerToken < c.CachePointMinTokens {
		return
	}
	body.Messages[0].Content = slices.Insert(body.Messages[0].Content, n, any(defaultCachePoint))
}

func isNonEmptyText(b llm.ContentBlock) bool {
	t, ok := b.(llm.TextBlock)
	return ok && strings.TrimSpace(t.Text) != ""
}
