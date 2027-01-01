package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const transcriptTestSecret = "sk-transcript-test-0123456789abcdef"

func transcriptLogQuoting(t *testing.T, secret string) *session.Log {
	t.Helper()
	log := session.NewLog()
	if _, err := log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "the token is " + secret}); err != nil {
		t.Fatal(err)
	}
	return log
}

func secretScrub(secret string) func(string) string {
	return func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
}

// Scrubbed transcripts are enabled by default and can be explicitly disabled
// via DisableTranscripts (--transcripts=false).
func TestEpisodeTranscriptDefaultsOnAndCanBeDisabled(t *testing.T) {
	out := t.TempDir()
	tr := &episodeTranscript{log: transcriptLogQuoting(t, transcriptTestSecret), scrub: secretScrub(transcriptTestSecret)}
	path, err := writeEpisodeTranscript(RunnerConfig{DisableTranscripts: true}, out, "binsearch", 0, "m", tr)
	if err != nil {
		t.Fatalf("writeEpisodeTranscript (disabled): %v", err)
	}
	if path != "" {
		t.Fatalf("wrote %s with DisableTranscripts=true", path)
	}
	if _, err := os.Stat(filepath.Join(out, transcriptDirName)); !os.IsNotExist(err) {
		t.Fatalf("transcripts dir exists with DisableTranscripts=true (stat err=%v)", err)
	}

	path, err = writeEpisodeTranscript(RunnerConfig{}, out, "binsearch", 0, "m", tr)
	if err != nil || path == "" {
		t.Fatalf("default write: path=%q err=%v", path, err)
	}
}

// Every transcript line passes through the credential scrubber, the file is
// 0600, the directory 0700 and self-ignoring.
func TestWriteTranscriptScrubsAndRestrictsMode(t *testing.T) {
	out := t.TempDir()
	path, err := WriteTranscript(out, "binsearch", 0, "m", transcriptLogQuoting(t, transcriptTestSecret), llm.Usage{InputTokens: 3}, secretScrub(transcriptTestSecret))
	if err != nil {
		t.Fatalf("WriteTranscript: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), transcriptTestSecret) {
		t.Fatalf("transcript leaks the credential:\n%s", raw)
	}
	if !strings.Contains(string(raw), "[redacted]") {
		t.Fatalf("transcript did not carry the scrubbed text:\n%s", raw)
	}
	ignore, err := os.ReadFile(filepath.Join(out, transcriptDirName, ".gitignore"))
	if err != nil || !strings.Contains(string(ignore), "\n*\n") {
		t.Fatalf("transcripts dir is not self-ignoring: %q err=%v", ignore, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("transcript mode = %v, want 0600", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Join(out, transcriptDirName))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("transcripts dir mode = %v, want 0700", di.Mode().Perm())
	}
}

// An unarmed scrubber (one that answers credentials.Withheld) and a missing
// scrubber both refuse the write rather than storing unscrubbed text.
func TestWriteTranscriptFailsClosed(t *testing.T) {
	out := t.TempDir()
	unarmed := func(string) string { return credentials.Withheld + ": test]" }
	if _, err := WriteTranscript(out, "t", 0, "m", transcriptLogQuoting(t, transcriptTestSecret), llm.Usage{}, unarmed); err == nil {
		t.Fatal("unarmed scrubber: want error, got nil")
	}
	if _, err := os.Stat(filepath.Join(out, transcriptDirName, "t.rep0.ndjson")); !os.IsNotExist(err) {
		t.Fatalf("unarmed scrubber still wrote a transcript (stat err=%v)", err)
	}
	if _, err := WriteTranscript(out, "t", 0, "m", nil, llm.Usage{}, nil); err == nil {
		t.Fatal("nil scrubber: want error, got nil")
	}
}

func TestWriteTranscriptExcludesDiscardedStreamRetryChunks(t *testing.T) {
	out := t.TempDir()
	log := session.NewLog()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.StepStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "discarded partial fragment"}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.StreamRetried, session.StreamRetryData{
		Step:        1,
		Attempt:     1,
		Of:          2,
		TurnAttempt: 1,
		TurnOf:      4,
		Reason:      "stream truncated",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "final settled answer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "final settled answer"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.StepEnd, session.StepEndData{}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	path, err := WriteTranscript(out, "retry-task", 0, "m", log, llm.Usage{InputTokens: 10, OutputTokens: 5}, func(s string) string { return s })
	if err != nil {
		t.Fatalf("WriteTranscript: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if strings.Contains(content, "discarded partial fragment") {
		t.Fatalf("NDJSON transcript leaked discarded partial chunk:\n%s", content)
	}
	if !strings.Contains(content, "discarded partial output") {
		t.Fatalf("NDJSON transcript missing StreamRetried notice:\n%s", content)
	}
	if !strings.Contains(content, "final settled answer") {
		t.Fatalf("NDJSON transcript missing replacement answer:\n%s", content)
	}
}
