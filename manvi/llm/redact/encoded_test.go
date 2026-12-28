package redact

import (
	"context"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
)

// encodedShapes are a token on its own line, a token after a tab and a quoted
// password, for testing in their JSON-encoded form. Each is assembled here, so
// no such literal is in the source.
func encodedShapes() map[string][2]string {
	token := "gh" + "p_" + strings.Repeat("aB3", 12)
	word := "Xk9fQ2" + strings.Repeat("mT7", 4)
	return map[string][2]string{
		"first on a line": {"see below\n" + token, token},
		"after a tab":     {"token\t" + token, token},
		"quoted password": {`db_password = "` + word + `"`, word},
	}
}

func requireEncodedRedacted(t *testing.T, p *Provider) {
	t.Helper()
	for name, shape := range encodedShapes() {
		encoded, err := json.Marshal(map[string]string{"diff": shape[0]})
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.ScrubText(context.Background(), string(encoded))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(got, shape[1]) {
			t.Errorf("%s: the value is still there", name)
		}
	}
}

func TestScrubTextLooksBehindJSONEscapes(t *testing.T) {
	requireEncodedRedacted(t, &Provider{})
}

func TestScrubTextKeepsBackslashesWhenNothingIsFound(t *testing.T) {
	source := "path := `C:\\new\\table`\nre := regexp.MustCompile(`\\d+\\n\\t\\\"x`)\nfmt.Printf(\"a\\nb\")"
	encoded, err := json.Marshal(map[string]string{"content": source})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{source, string(encoded)} {
		got, err := (&Provider{}).ScrubText(context.Background(), text)
		if err != nil || got != text {
			t.Errorf("changed with nothing found: %q became %q (%v)", text, got, err)
		}
	}
}

// The same text through a real dcredact, which has its own patterns. Run it with
// MANVI_TEST_DCREDACT naming a dcredact.
func TestScrubTextLooksBehindJSONEscapesWithDcredact(t *testing.T) {
	binary := os.Getenv("MANVI_TEST_DCREDACT")
	if binary == "" {
		t.Skip("MANVI_TEST_DCREDACT is not set")
	}
	requireEncodedRedacted(t, &Provider{DCRedact: &dcredact.Scrubber{Client: dcredact.New(binary), RequireBinary: true}})
}

// Only the matched place changes, and the escapes around it are kept.
func TestScrubTextChangesOnlyWhatTheSecondLookMatched(t *testing.T) {
	word := "Xk9fQ2" + strings.Repeat("mT7", 4)
	encoded, err := json.Marshal(map[string]string{"diff": "fmt.Printf(\"a\\nb\")\n\tdb_password = \"" + word + "\"\n\tdone()\n"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := (&Provider{}).ScrubText(context.Background(), string(encoded))
	want := strings.Replace(string(encoded), word, "[REDACTED:credential]", 1)
	if err != nil || got != want {
		t.Fatalf("got %q (%v), want %q", got, err, want)
	}
}

// Matches that span lines and matches that do not, with escaped text between
// them that stays as written.
func TestInPlaceKeepsTheEscapesBetweenMatches(t *testing.T) {
	text := `first\nKEY-A\nKEY-B\nsay \"hi\"\n\tmore\npassword=hunter\nlast\n`
	plain, from := unescapeJSON(text)
	redacted := strings.NewReplacer("KEY-A\nKEY-B", "[K]", "hunter", "[P]").Replace(plain)
	want := strings.NewReplacer(`KEY-A\nKEY-B`, "[K]", "hunter", "[P]").Replace(text)
	if got := inPlace(text, plain, redacted, from); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
