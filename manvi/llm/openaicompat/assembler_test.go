package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestCallAssemblerChunkedFunctionNameAccumulation(t *testing.T) {
	t.Run("explicit index", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"devcouncil_"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"file"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		var chunks []llm.Chunk
		for {
			ch, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			chunks = append(chunks, ch)
		}

		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks (start + delta), got %d: %+v", len(chunks), chunks)
		}
		if chunks[0].Kind != llm.ChunkToolCallStart || chunks[0].ToolName != "devcouncil_read_file" || chunks[0].ArgumentsRaw != `{"path":` {
			t.Errorf("start chunk = %+v", chunks[0])
		}
		if chunks[1].Kind != llm.ChunkToolCallDelta || chunks[1].ToolName != "devcouncil_read_file" || chunks[1].ArgumentsRaw != `"a.go"}` {
			t.Errorf("delta chunk = %+v", chunks[1])
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		var calls []llm.ToolCallBlock
		for _, b := range resp.Message.Content {
			if c, ok := b.(llm.ToolCallBlock); ok {
				calls = append(calls, c)
			}
		}
		if len(calls) != 1 || calls[0].Name != "devcouncil_read_file" || string(calls[0].Arguments) != `{"path":"a.go"}` {
			t.Fatalf("settled calls = %+v", calls)
		}
	})

	t.Run("omitted index", func(t *testing.T) {
		var a callAssembler
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		if got := a.apply([]wireToolCall{{ID: "c1", Function: wireCallFunc{Name: "read_"}}}, alloc); len(got) != 0 {
			t.Fatalf("expected no chunks during opening, got %+v", got)
		}
		if got := a.apply([]wireToolCall{{Function: wireCallFunc{Name: "file"}}}, alloc); len(got) != 0 {
			t.Fatalf("expected no chunks while still opening, got %+v", got)
		}
		got := a.apply([]wireToolCall{{Function: wireCallFunc{Arguments: `{"path":"b.go"}`}}}, alloc)
		if len(got) != 1 || got[0].Kind != llm.ChunkToolCallStart || got[0].ToolName != "read_file" {
			t.Fatalf("expected start chunk with full name, got %+v", got)
		}
		if a.count() != 1 {
			t.Fatalf("expected 1 accumulator, got %d", a.count())
		}
	})
}

func TestCallAssemblerArgumentBeforeNameBuffering(t *testing.T) {
	var a callAssembler
	nextBlock := 0
	alloc := func() int { b := nextBlock; nextBlock++; return b }

	// Arguments arrive before the function name: must be buffered, not emitted
	// as ChunkToolCallDelta before ChunkToolCallStart.
	if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Arguments: `{"a":`}}}, alloc); len(ch) != 0 {
		t.Fatalf("emitted chunk before name arrived: %+v", ch)
	}
	if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Arguments: `1`}}}, alloc); len(ch) != 0 {
		t.Fatalf("emitted chunk before name arrived: %+v", ch)
	}

	// Name arrives in fragments: stays buffered until the next argument delta
	// (or flush) so chunked names finish assembling before ChunkToolCallStart.
	if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "alp"}}}, alloc); len(ch) != 0 {
		t.Fatalf("emitted chunk before name finished or next arg arrived: %+v", ch)
	}
	if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "ha"}}}, alloc); len(ch) != 0 {
		t.Fatalf("emitted chunk before next arg arrived: %+v", ch)
	}

	// Next argument delta emits single ChunkToolCallStart with full name and all buffered args.
	start := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Arguments: `,"b":`}}}, alloc)
	if len(start) != 1 || start[0].Kind != llm.ChunkToolCallStart {
		t.Fatalf("expected 1 start chunk, got %+v", start)
	}
	if start[0].ToolName != "alpha" || start[0].ArgumentsRaw != `{"a":1,"b":` {
		t.Errorf("start chunk = %+v, want name=alpha args={\"a\":1,\"b\":", start[0])
	}

	// Subsequent argument delta emits ChunkToolCallDelta with only the new bytes.
	delta := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Arguments: `2}`}}}, alloc)
	if len(delta) != 1 || delta[0].Kind != llm.ChunkToolCallDelta || delta[0].ArgumentsRaw != `2}` {
		t.Fatalf("delta chunk = %+v", delta)
	}

	if got := a.ordered()[0].args.String(); got != `{"a":1,"b":2}` {
		t.Errorf("accumulated args = %q, want %q", got, `{"a":1,"b":2}`)
	}
}

func TestCallAssemblerZeroArgumentCallFlushedAtEOF(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"list_"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"files"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
	defer s.Close()

	var chunks []llm.Chunk
	for {
		ch, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		chunks = append(chunks, ch)
	}

	if len(chunks) != 1 || chunks[0].Kind != llm.ChunkToolCallStart || chunks[0].ToolName != "list_files" {
		t.Fatalf("expected 1 flushed start chunk for list_files, got %+v", chunks)
	}

	resp, err := s.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if len(resp.Malformed) != 0 {
		t.Fatalf("unexpected malformed: %+v", resp.Malformed)
	}
	var calls []llm.ToolCallBlock
	for _, b := range resp.Message.Content {
		if c, ok := b.(llm.ToolCallBlock); ok {
			calls = append(calls, c)
		}
	}
	if len(calls) != 1 || calls[0].Name != "list_files" || string(calls[0].Arguments) != `{}` {
		t.Fatalf("settled calls = %+v", calls)
	}
}

func TestCallAssemblerUnindexedNewIDAfterReceivingArgsOpensNewSlot(t *testing.T) {
	var a callAssembler
	nextBlock := 0
	alloc := func() int { b := nextBlock; nextBlock++; return b }

	// First unindexed call with no wire ID enters receiving_args.
	a.apply([]wireToolCall{{Function: wireCallFunc{Name: "alpha", Arguments: `{"a":1}`}}}, alloc)
	// Second unindexed delta carries a new wire ID (even before its name arrives).
	a.apply([]wireToolCall{{ID: "c2", Function: wireCallFunc{Arguments: `{"b":2}`}}}, alloc)
	a.apply([]wireToolCall{{Function: wireCallFunc{Name: "beta"}}}, alloc)

	if a.count() != 2 {
		t.Fatalf("expected 2 isolated accumulators, got %d", a.count())
	}
	ordered := a.ordered()
	if ordered[0].name != "alpha" || ordered[0].args.String() != `{"a":1}` {
		t.Errorf("call 0 = %q %q", ordered[0].name, ordered[0].args.String())
	}
	if ordered[1].id != "c2" || ordered[1].name != "beta" || ordered[1].args.String() != `{"b":2}` {
		t.Errorf("call 1 = id=%q name=%q args=%q", ordered[1].id, ordered[1].name, ordered[1].args.String())
	}
}

func TestCallAssemblerRetainedBytesAccounting(t *testing.T) {
	var a callAssembler
	a.setIDGenerator(newCallIDGenerator("sess_t1_s1"))
	nextBlock := 0
	alloc := func() int { b := nextBlock; nextBlock++; return b }

	a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "read_"}}}, alloc)
	a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "file"}}}, alloc)
	a.apply([]wireToolCall{{Index: wireIndex(0), ID: "wire_1", Function: wireCallFunc{Arguments: `{"p":"x"}`}}}, alloc)

	want := transport.RetainedAccumulatorBytes + len("wire_1") + len("read_file") + len(`{"p":"x"}`)
	if got := a.retainedBytes(); got != want {
		t.Errorf("retainedBytes() = %d, want %d", got, want)
	}
}

func TestCallIDGeneratorSessionScopedAndFallback(t *testing.T) {
	var capturedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n")+"\n\n")
	}))
	defer server.Close()

	adapter := New(Options{
		Name:             "local",
		BaseURL:          server.URL,
		TextToolFallback: true,
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})

	req := llm.Request{
		Model:        "qwen",
		CallIDPrefix: "sess_abc_t1_s1",
		Tools:        []llm.ToolSchema{{Name: "read_file"}},
	}
	st, err := adapter.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close()
	for {
		if _, err := st.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := st.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}

	// Wire request must not carry CallIDPrefix.
	for k := range capturedBody {
		if strings.Contains(strings.ToLower(k), "call_id") || strings.Contains(strings.ToLower(k), "callid") {
			t.Errorf("unexpected call id field in wire request: %q", k)
		}
	}

	var ids []llm.CallID
	for _, b := range resp.Message.Content {
		if c, ok := b.(llm.ToolCallBlock); ok {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(ids))
	}
	if ids[0] != "call_local_sess_abc_t1_s1_1" || ids[1] != "call_local_sess_abc_t1_s1_2" {
		t.Errorf("streamed session-scoped ids = %v", ids)
	}

	// Fallback extraction also uses the request-scoped generator.
	fbGen := newCallIDGenerator("sess_abc_t2_s1")
	_, fbCalls, _, format := extractFallbackToolCallsWithIDs(
		`<tool_call>{"name":"read_file","arguments":{"path":"c.go"}}</tool_call>`,
		[]llm.ToolSchema{{Name: "read_file"}},
		fbGen,
		"",
	)
	if format != FallbackHermes || len(fbCalls) != 1 || fbCalls[0].ID != "call_fallback_sess_abc_t2_s1_1" {
		t.Errorf("fallback call = format=%v calls=%+v", format, fbCalls)
	}

	// Empty prefix falls back to process-random nonce and stays unique.
	g1 := newCallIDGenerator("")
	g2 := newCallIDGenerator("")
	id1, id2 := g1.next("local"), g2.next("local")
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Errorf("fallback ids not unique: %q vs %q", id1, id2)
	}
	if !strings.HasPrefix(id1, "call_local_"+processNonce+"_") {
		t.Errorf("fallback id %q does not carry process nonce %q", id1, processNonce)
	}
}

func FuzzCallAssemblerInvariants(f *testing.F) {
	f.Add([]byte{0x01, 0x00, 0x01, 0x01, 0x00, 0x02, 0x03, 0x01})
	f.Add([]byte{0x00, 0x02, 0x00, 0x00, 0x01, 0x03, 0x02, 0x02})
	f.Add([]byte{0x03, 0x01, 0x02, 0x00, 0x03, 0x01, 0x02, 0x01})

	names := []string{"", "read_", "file", "alpha", "beta"}
	ids := []string{"", "dup", "id1", "id2"}
	args := []string{"", `{"a":`, `1}`, `{"b":2}`, `x`}

	f.Fuzz(func(t *testing.T, data []byte) {
		var a callAssembler
		a.setIDGenerator(newCallIDGenerator("fuzz_t1_s1"))
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		var emitted []llm.Chunk
		for i := 0; i+3 < len(data); i += 4 {
			flags := data[i]
			var idx *int
			if flags&1 != 0 {
				v := int((flags >> 1) & 3)
				idx = &v
			}
			d := wireToolCall{
				Index: idx,
				ID:    ids[int(data[i+1])%len(ids)],
				Function: wireCallFunc{
					Name:      names[int(data[i+2])%len(names)],
					Arguments: args[int(data[i+3])%len(args)],
				},
			}
			emitted = append(emitted, a.apply([]wireToolCall{d}, alloc)...)
			if a.retainedBytes() < 0 {
				t.Fatalf("retainedBytes went negative: %d", a.retainedBytes())
			}
		}
		emitted = append(emitted, a.flush()...)

		// Verify chunk ordering invariants per block:
		// - ChunkToolCallStart appears at most once per BlockIndex
		// - ChunkToolCallDelta never precedes ChunkToolCallStart
		// - Every emitted start chunk carries non-empty ToolName and ToolCallID
		started := map[int]bool{}
		emittedArgs := map[int]*strings.Builder{}
		for _, ch := range emitted {
			switch ch.Kind {
			case llm.ChunkToolCallStart:
				if started[ch.BlockIndex] {
					t.Fatalf("duplicate ChunkToolCallStart for block %d", ch.BlockIndex)
				}
				if ch.ToolName == "" || ch.ToolCallID == "" {
					t.Fatalf("start chunk missing name or id: %+v", ch)
				}
				started[ch.BlockIndex] = true
				var b strings.Builder
				b.WriteString(ch.ArgumentsRaw)
				emittedArgs[ch.BlockIndex] = &b
			case llm.ChunkToolCallDelta:
				if !started[ch.BlockIndex] {
					t.Fatalf("ChunkToolCallDelta before ChunkToolCallStart for block %d", ch.BlockIndex)
				}
				_, _ = emittedArgs[ch.BlockIndex].WriteString(ch.ArgumentsRaw)
			}
		}

		// Every started accumulator's emitted argument stream must match its
		// settled accumulated arguments byte-for-byte.
		for _, acc := range a.ordered() {
			if acc == nil {
				continue
			}
			if acc.id == "" {
				t.Fatalf("ordered accumulator has empty id")
			}
			if acc.name != "" && !started[acc.block] {
				t.Fatalf("named accumulator %q (block %d) never emitted ChunkToolCallStart", acc.name, acc.block)
			}
			if started[acc.block] {
				if got, want := emittedArgs[acc.block].String(), acc.args.String(); got != want {
					t.Fatalf("block %d emitted args %q != accumulated args %q", acc.block, got, want)
				}
			}
		}
	})
}

func TestWireCallFuncUnmarshalArguments(t *testing.T) {
	t.Run("object arguments in stream", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":{"path": "a.go", "limit": 10}}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		var chunks []llm.Chunk
		for {
			ch, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			chunks = append(chunks, ch)
		}

		if len(chunks) != 1 || chunks[0].Kind != llm.ChunkToolCallStart || chunks[0].ToolName != "read_file" || chunks[0].ArgumentsRaw != `{"path":"a.go","limit":10}` {
			t.Fatalf("chunks = %+v", chunks)
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		var calls []llm.ToolCallBlock
		for _, b := range resp.Message.Content {
			if c, ok := b.(llm.ToolCallBlock); ok {
				calls = append(calls, c)
			}
		}
		if len(calls) != 1 || calls[0].ID != "c1" || calls[0].Name != "read_file" || string(calls[0].Arguments) != `{"path":"a.go","limit":10}` {
			t.Fatalf("settled calls = %+v", calls)
		}
	})

	t.Run("null arguments in stream", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_files","arguments":null}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		for {
			_, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		var calls []llm.ToolCallBlock
		for _, b := range resp.Message.Content {
			if c, ok := b.(llm.ToolCallBlock); ok {
				calls = append(calls, c)
			}
		}
		if len(calls) != 1 || calls[0].Name != "list_files" || string(calls[0].Arguments) != `{}` {
			t.Fatalf("settled calls = %+v", calls)
		}
	})

	t.Run("compacts non-string non-object arguments", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{name: "array", raw: `{"name":"read_file","arguments":[1, 2]}`, want: `[1,2]`},
			{name: "number", raw: `{"name":"read_file","arguments":42}`, want: `42`},
			{name: "boolean", raw: `{"name":"read_file","arguments":true}`, want: `true`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var fn wireCallFunc
				if err := json.Unmarshal([]byte(tc.raw), &fn); err != nil {
					t.Fatalf("unexpected error for %s arguments: %v", tc.name, err)
				}
				if fn.Name != "read_file" || fn.Arguments != tc.want {
					t.Fatalf("got %+v, want name=read_file arguments=%q", fn, tc.want)
				}
			})
		}
	})

	t.Run("non-object arguments in stream settle as malformed and preserve sibling calls", func(t *testing.T) {
		cases := []struct {
			name    string
			rawArgs string
		}{
			{name: "array", rawArgs: `[1, 2]`},
			{name: "number", rawArgs: `42`},
			{name: "boolean", rawArgs: `true`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := strings.Join([]string{
					fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"bad","type":"function","function":{"name":"read_file","arguments":%s}}]}}]}`, tc.rawArgs),
					`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"good","type":"function","function":{"name":"list_files","arguments":{"path":"."}}}]}}]}`,
					`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
					`data: [DONE]`,
				}, "\n\n") + "\n\n"

				s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
				defer s.Close()

				for {
					_, err := s.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Fatalf("Next: %v", err)
					}
				}

				resp, err := s.Response()
				if err != nil {
					t.Fatalf("Response: %v", err)
				}
				if len(resp.Malformed) != 1 {
					t.Fatalf("Malformed = %+v, want 1 entry", resp.Malformed)
				}
				if resp.Malformed[0].ID != "bad" || resp.Malformed[0].Name != "read_file" || !strings.Contains(resp.Malformed[0].Reason, "not a JSON object") {
					t.Fatalf("Malformed[0] = %+v", resp.Malformed[0])
				}
				var calls []llm.ToolCallBlock
				for _, b := range resp.Message.Content {
					if c, ok := b.(llm.ToolCallBlock); ok {
						calls = append(calls, c)
					}
				}
				if len(calls) != 1 || calls[0].ID != "good" || calls[0].Name != "list_files" || string(calls[0].Arguments) != `{"path":"."}` {
					t.Fatalf("settled calls = %+v, want only sibling valid call", calls)
				}
			})
		}
	})

	t.Run("marshal preserves string encoding for outgoing requests", func(t *testing.T) {
		data, err := json.Marshal(wireCallFunc{Name: "read_file", Arguments: `{"path":"a.go"}`})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		want := `{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}`
		if string(data) != want {
			t.Fatalf("Marshal = %s, want %s", data, want)
		}
	})
}

func TestCallAssemblerRepeatedFunctionNameDeduplication(t *testing.T) {
	t.Run("repeated name before call start does not double name or retainedBytes", func(t *testing.T) {
		var a callAssembler
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read_file"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks before args, got %+v", ch)
		}
		before := a.retainedBytes()
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read_file"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks on repeated name before args, got %+v", ch)
		}
		if after := a.retainedBytes(); after != before {
			t.Fatalf("retainedBytes changed on repeated identical name: %d -> %d", before, after)
		}
		got := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read_file", Arguments: `{"path":"a.go"}`}}}, alloc)
		if len(got) != 1 || got[0].Kind != llm.ChunkToolCallStart || got[0].ToolName != "read_file" {
			t.Fatalf("start chunk = %+v", got)
		}
		if a.count() != 1 {
			t.Fatalf("expected 1 accumulator, got %d", a.count())
		}
		wantBytes := transport.RetainedAccumulatorBytes + len("c1") + len("read_file") + len(`{"path":"a.go"}`)
		if gotBytes := a.retainedBytes(); gotBytes != wantBytes {
			t.Fatalf("retainedBytes() = %d, want %d", gotBytes, wantBytes)
		}
	})

	t.Run("repeated name after call start with matching wire ID continues explicit-index call", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"\"a.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		var chunks []llm.Chunk
		for {
			ch, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			chunks = append(chunks, ch)
		}

		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks (start + delta), got %d: %+v", len(chunks), chunks)
		}
		if chunks[0].Kind != llm.ChunkToolCallStart || chunks[0].ToolName != "read_file" || chunks[0].ArgumentsRaw != `{"path":` {
			t.Errorf("start chunk = %+v", chunks[0])
		}
		if chunks[1].Kind != llm.ChunkToolCallDelta || chunks[1].ToolName != "read_file" || chunks[1].ArgumentsRaw != `"a.go"}` {
			t.Errorf("delta chunk = %+v", chunks[1])
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if resp.Decoding.DuplicateIDsRefused {
			t.Fatalf("unexpected DuplicateIDsRefused: %+v", resp.Decoding)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		var calls []llm.ToolCallBlock
		for _, b := range resp.Message.Content {
			if c, ok := b.(llm.ToolCallBlock); ok {
				calls = append(calls, c)
			}
		}
		if len(calls) != 1 || calls[0].ID != "c1" || calls[0].Name != "read_file" || string(calls[0].Arguments) != `{"path":"a.go"}` {
			t.Fatalf("settled calls = %+v", calls)
		}
		wantBytes := transport.RetainedAccumulatorBytes + len("c1") + len("read_file") + len(`{"path":"a.go"}`)
		if gotBytes := s.assembler.retainedBytes(); gotBytes != wantBytes {
			t.Fatalf("retainedBytes() = %d, want %d", gotBytes, wantBytes)
		}
	})

	t.Run("different name on started explicit-index call with same ID still refuses duplicate IDs", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"dup","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"dup","function":{"name":"write_file","arguments":"{\"path\":\"b.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		for {
			_, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if !resp.Decoding.DuplicateIDsRefused {
			t.Fatalf("expected DuplicateIDsRefused=true, got %+v", resp.Decoding)
		}
		if len(resp.Malformed) != 2 {
			t.Fatalf("expected 2 refused calls, got %+v", resp.Malformed)
		}
		for _, b := range resp.Message.Content {
			if tc, ok := b.(llm.ToolCallBlock); ok {
				t.Fatalf("duplicate-id call dispatched: %+v", tc)
			}
		}
	})

	t.Run("omitted index repeating same name and ID still refuses duplicate IDs", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"id":"dup","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"id":"dup","function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		s := newStream(io.NopCloser(strings.NewReader(body)), "m", nil, Options{Name: "local"}, 0)
		defer s.Close()

		for {
			_, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}

		resp, err := s.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		if !resp.Decoding.DuplicateIDsRefused {
			t.Fatalf("expected DuplicateIDsRefused=true, got %+v", resp.Decoding)
		}
		if len(resp.Malformed) != 2 {
			t.Fatalf("expected 2 refused calls, got %+v", resp.Malformed)
		}
		for _, b := range resp.Message.Content {
			if tc, ok := b.(llm.ToolCallBlock); ok {
				t.Fatalf("duplicate-id omitted-index call dispatched: %+v", tc)
			}
		}
	})
}

func TestCallAssemblerRepeatedInitialNameTokensAndCumulativePrefixes(t *testing.T) {
	t.Run("pure name-only repeated initial token appends instead of dropping", func(t *testing.T) {
		var a callAssembler
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "go"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks before args, got %+v", ch)
		}
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "go"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks on repeated pure name token, got %+v", ch)
		}
		got := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Arguments: `{"x":1}`}}}, alloc)
		if len(got) != 1 || got[0].Kind != llm.ChunkToolCallStart || got[0].ToolName != "gogo" {
			t.Fatalf("start chunk = %+v, want ToolName=gogo", got)
		}
		if a.count() != 1 {
			t.Fatalf("expected 1 accumulator, got %d", a.count())
		}
		wantBytes := transport.RetainedAccumulatorBytes + len("c1") + len("gogo") + len(`{"x":1}`)
		if gotBytes := a.retainedBytes(); gotBytes != wantBytes {
			t.Fatalf("retainedBytes() = %d, want %d", gotBytes, wantBytes)
		}
	})

	t.Run("repeated initial token works after argument-before-name buffering", func(t *testing.T) {
		var a callAssembler
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Arguments: `{"a":`}}}, alloc); len(ch) != 0 {
			t.Fatalf("emitted chunk before name arrived: %+v", ch)
		}
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "ha"}}}, alloc); len(ch) != 0 {
			t.Fatalf("emitted chunk before args resumed: %+v", ch)
		}
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "ha"}}}, alloc); len(ch) != 0 {
			t.Fatalf("emitted chunk on repeated name token before args resumed: %+v", ch)
		}
		start := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Arguments: `1}`}}}, alloc)
		if len(start) != 1 || start[0].Kind != llm.ChunkToolCallStart || start[0].ToolName != "haha" {
			t.Fatalf("start chunk = %+v, want ToolName=haha", start)
		}
		wantBytes := transport.RetainedAccumulatorBytes + len("c1") + len("haha") + len(`{"a":1}`)
		if gotBytes := a.retainedBytes(); gotBytes != wantBytes {
			t.Fatalf("retainedBytes() = %d, want %d", gotBytes, wantBytes)
		}
	})

	t.Run("cumulative prefix name updates replace prefix and keep exact retainedBytes", func(t *testing.T) {
		var a callAssembler
		nextBlock := 0
		alloc := func() int { b := nextBlock; nextBlock++; return b }

		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks before args, got %+v", ch)
		}
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), Function: wireCallFunc{Name: "read_"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks on intermediate cumulative prefix, got %+v", ch)
		}
		if ch := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read_file"}}}, alloc); len(ch) != 0 {
			t.Fatalf("expected no chunks on full cumulative name, got %+v", ch)
		}
		got := a.apply([]wireToolCall{{Index: wireIndex(0), ID: "c1", Function: wireCallFunc{Name: "read_file", Arguments: `{"path":"a.go"}`}}}, alloc)
		if len(got) != 1 || got[0].Kind != llm.ChunkToolCallStart || got[0].ToolName != "read_file" {
			t.Fatalf("start chunk = %+v, want ToolName=read_file", got)
		}
		if a.count() != 1 {
			t.Fatalf("expected 1 accumulator, got %d", a.count())
		}
		wantBytes := transport.RetainedAccumulatorBytes + len("c1") + len("read_file") + len(`{"path":"a.go"}`)
		if gotBytes := a.retainedBytes(); gotBytes != wantBytes {
			t.Fatalf("retainedBytes() = %d, want %d", gotBytes, wantBytes)
		}
	})
}
