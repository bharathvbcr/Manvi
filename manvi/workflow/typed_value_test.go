package workflow

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestStructuredObjectAndArrayValues(t *testing.T) {
	t.Run("object roundtrip", func(t *testing.T) {
		raw := []byte(`{"type":"object","json":{"company":"Acme","years":3}}`)
		var v Value
		if err := DecodeStrict(raw, &v); err != nil {
			t.Fatalf("DecodeStrict: %v", err)
		}
		if err := v.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if v.Type != "object" || string(v.JSON) != `{"company":"Acme","years":3}` {
			t.Fatalf("got %+v", v)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if string(out) != string(raw) {
			t.Fatalf("Marshal = %s, want %s", out, raw)
		}
	})

	t.Run("array roundtrip", func(t *testing.T) {
		raw := []byte(`{"type":"array","json":[{"company":"Acme","title":"Engineer"}]}`)
		var v Value
		if err := DecodeStrict(raw, &v); err != nil {
			t.Fatalf("DecodeStrict: %v", err)
		}
		if err := v.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if v.Type != "array" || string(v.JSON) != `[{"company":"Acme","title":"Engineer"}]` {
			t.Fatalf("got %+v", v)
		}
	})

	t.Run("rejects mismatched JSON shapes", func(t *testing.T) {
		cases := []Value{
			{Type: "object", JSON: JSONData(`[1,2,3]`)},
			{Type: "object", JSON: JSONData(``)},
			{Type: "object", JSON: JSONData(`{"a":1}`), Text: "extra"},
			{Type: "array", JSON: JSONData(`{"a":1}`)},
			{Type: "array", JSON: JSONData(``)},
			{Type: "string", Text: "ok", JSON: JSONData(`{"a":1}`)},
		}
		for i, tc := range cases {
			if err := tc.Validate(); err == nil {
				t.Errorf("case %d (%+v): expected error, got nil", i, tc)
			}
		}
	})

	t.Run("string value omits json and file on marshal", func(t *testing.T) {
		out, err := json.Marshal(Value{Type: "string", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != `{"type":"string","text":"hello"}` {
			t.Fatalf("got %s", out)
		}
	})
}

func TestFileAttachmentValueValidation(t *testing.T) {
	pdf := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	digest := hex.EncodeToString(sum[:])
	encoded := base64.StdEncoding.EncodeToString(pdf)

	valid := Value{
		Type: "file",
		File: FileAttachment{
			Filename: "resume.pdf",
			MIMEType: "application/pdf",
			Size:     int64(len(pdf)),
			SHA256:   digest,
			Data:     encoded,
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid file rejected: %v", err)
	}
	if valid.Display() != "resume.pdf" {
		t.Fatalf("Display = %q, want resume.pdf", valid.Display())
	}

	// Stored metadata (without inline Data) is valid when Size and SHA256 are present.
	stored := valid
	stored.File.Data = ""
	if err := stored.Validate(); err != nil {
		t.Fatalf("stored metadata rejected: %v", err)
	}

	badCases := map[string]Value{
		"bad_mime": {
			Type: "file",
			File: FileAttachment{Filename: "run.sh", MIMEType: "text/x-shellscript", Size: int64(len(pdf)), SHA256: digest, Data: encoded},
		},
		"path_traversal": {
			Type: "file",
			File: FileAttachment{Filename: "../resume.pdf", MIMEType: "application/pdf", Size: int64(len(pdf)), SHA256: digest, Data: encoded},
		},
		"sha_mismatch": {
			Type: "file",
			File: FileAttachment{Filename: "resume.pdf", MIMEType: "application/pdf", Size: int64(len(pdf)), SHA256: strings.Repeat("0", 64), Data: encoded},
		},
		"size_mismatch": {
			Type: "file",
			File: FileAttachment{Filename: "resume.pdf", MIMEType: "application/pdf", Size: 999, SHA256: digest, Data: encoded},
		},
		"not_pdf_header": {
			Type: "file",
			File: FileAttachment{Filename: "resume.pdf", MIMEType: "application/pdf", Data: base64.StdEncoding.EncodeToString([]byte("not a pdf"))},
		},
		"oversized": {
			Type: "file",
			File: FileAttachment{
				Filename: "big.pdf",
				MIMEType: "application/pdf",
				Data:     base64.StdEncoding.EncodeToString(append([]byte("%PDF-1.7\n"), make([]byte, MaxFileAttachmentBytes)...)),
			},
		},
		"missing_sha_without_data": {
			Type: "file",
			File: FileAttachment{Filename: "resume.pdf", MIMEType: "application/pdf", Size: 100},
		},
	}
	for name, tc := range badCases {
		t.Run(name, func(t *testing.T) {
			if err := tc.Validate(); err == nil {
				t.Fatalf("expected error for %s, got nil", name)
			}
		})
	}
}

func TestStructuredValueStaysEqualWhenReadBack(t *testing.T) {
	var v, again Value
	if err := json.Unmarshal([]byte(`{"type":"object","json":{ "a": "<b> & c" }}`), &v); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &again); err != nil {
		t.Fatal(err)
	}
	if v != again {
		t.Fatalf("%q read back as %q", v.JSON, again.JSON)
	}
}

func TestStructuredParameters(t *testing.T) {
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 0123456789"))
	file := Value{Type: "file", File: FileAttachment{Filename: "cv.pdf", MIMEType: "application/pdf", Data: pdf}}
	send := Step{ID: "send", Kind: "http_request", Effect: "change", HTTP: &HTTPRequestSpec{Method: "POST", URL: "https://a.test", Body: &Ref{Source: "input", Key: "p"}}}
	typeIt := Step{ID: "type", Kind: "type_text", Effect: "read", Target: "t", Input: Ref{Source: "input", Key: "p"}}
	check := Step{ID: "check", Kind: "assert", Effect: "read", Target: "t", Predicate: Predicate{Op: "exists"}}
	compile := func(version int, p Parameter, steps ...Step) (*Program, error) {
		raw, err := json.Marshal(Capability{
			SchemaVersion: version, ID: "x", Revision: "1", Application: "app", Parameters: []Parameter{p},
			Targets: map[string]Selector{"t": {Role: "text_field", Name: "CV"}}, Steps: steps, Limits: DefaultLimits(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return Compile(raw)
	}
	param := Parameter{Name: "p", Type: "file", MIMEType: "application/pdf", MaxBytes: 19}
	p, err := compile(2, param, send)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateInputs(map[string]Value{"p": file}); err != nil {
		t.Error(err)
	}
	param.MaxBytes = 18
	if p, err = compile(2, param, send); err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateInputs(map[string]Value{"p": file}); err == nil {
		t.Error("a file over max_bytes was accepted")
	}
	object := Parameter{Name: "p", Type: "object"}
	if _, err := compile(1, object, check); err == nil {
		t.Error("schema_version 1 took an object parameter")
	}
	if _, err := compile(2, object, typeIt, check); err == nil {
		t.Error("an object was accepted as text to type")
	}
	if _, err := compile(2, Parameter{Name: "p", Type: "string", MaxBytes: 5}, check); err == nil {
		t.Error("max_bytes was accepted where nothing reads it")
	}
}

func TestSecretsOfAStructuredValue(t *testing.T) {
	got := Value{Type: "object", JSON: `{"name":"Ada Lovelace","ids":[12345,7],"state":"CA"}`}.Secrets()
	joined := strings.Join(got[1:], "|")
	if !strings.Contains(joined, "Ada Lovelace") || !strings.Contains(joined, "12345") || strings.Contains(joined, "CA") {
		t.Errorf("secrets = %q", got)
	}
}
