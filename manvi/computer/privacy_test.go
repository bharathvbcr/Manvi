package computer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func observationFixture(t *testing.T) Observation {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			m.Set(x, y, color.White)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	value := "synthetic-member-42"
	bounds := Bounds{10, 10, 40, 20}
	return Observation{ID: "o", Epoch: 1, Complete: true, Surface: OSWindowSurface(Window{PID: 1, ID: 2, Bounds: Bounds{0, 0, 100, 80}}), Nodes: []Node{{ID: "n", Role: "text_field", Name: "Member ID", Value: &value, Bounds: &bounds}}, Screenshot: &Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString(b.Bytes()), Width: 100, Height: 80}}
}
func TestPrivacyMasksBeforeSerializationAndOwnsData(t *testing.T) {
	raw := observationFixture(t)
	p := PrivacyPolicy{PID: 1, WindowID: 2, Watched: []string{"synthetic-member-42"}, SensitiveTargets: []Selector{{Name: "Member ID"}}}
	safe, err := Sanitize(raw, p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(safe)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "synthetic-member-42") {
		t.Fatal("sensitive value exported")
	}
	decoded, err := base64.StdEncoding.DecodeString(safe.Screenshot.Base64)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(decoded))
	if err != nil {
		t.Fatal(err)
	}
	r, _, _, _ := img.At(20, 20).RGBA()
	if r > 10000 {
		t.Fatal("pixels not masked")
	}
	*safe.Nodes[0].Value = "modified"
	safe.Nodes[0].Bounds.X = 90
	if *raw.Nodes[0].Value != "synthetic-member-42" || raw.Nodes[0].Bounds.X != 10 {
		t.Fatal("raw observation aliases sanitized result")
	}
}
func TestPrivacyWithholdsUnknownSensitiveGeometry(t *testing.T) {
	raw := observationFixture(t)
	raw.Nodes[0].Bounds = nil
	if safe, err := Sanitize(raw, PrivacyPolicy{PID: 1, WindowID: 2, SensitiveTargets: []Selector{{Name: "Member ID"}}}); err == nil || safe.ID != "" {
		t.Fatal("unsafe fallback screenshot returned")
	}
}
func TestPrivacyRejectsForeignAndIncompleteCapture(t *testing.T) {
	raw := observationFixture(t)
	if _, err := Sanitize(raw, PrivacyPolicy{PID: 4, WindowID: 2}); err == nil {
		t.Fatal("foreign window accepted")
	}
	raw.Complete = false
	if _, err := Sanitize(raw, PrivacyPolicy{PID: 1, WindowID: 2}); err == nil {
		t.Fatal("incomplete tree establishes privacy")
	}
}

func TestPrivacySemanticScrubsWithoutScreenshot(t *testing.T) {
	val := "secret-ssn-999"
	id := "field-secret-ssn-999"
	raw := Observation{
		ID:       "o-sem",
		Epoch:    1,
		Mode:     ObservationModeSemantic,
		Complete: true,
		Surface:  OSWindowSurface(Window{PID: 1, ID: 2, Title: "Account for secret-ssn-999", Bounds: Bounds{0, 0, 100, 80}}),
		Nodes: []Node{
			{ID: "n1", Role: "text_field", Name: "Member ID secret-ssn-999", Value: &val, Identifier: &id, Bounds: nil, Actions: []string{"set_value"}, Handle: OSPathHandle(0, 1)},
		},
	}
	policy := PrivacyPolicy{
		PID:              1,
		WindowID:         2,
		Watched:          []string{"secret-ssn-999"},
		SensitiveTargets: []Selector{{Role: "text_field"}},
	}
	safe, digests, err := sanitizeFrame(raw, policy, true)
	if err != nil {
		t.Fatalf("semantic sanitizeFrame failed: %v", err)
	}
	if safe.Mode != ObservationModeSemantic || safe.Screenshot != nil {
		t.Fatalf("unexpected semantic screenshot/mode: %+v", safe.Screenshot)
	}
	b, err := json.Marshal(safe)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret-ssn-999") {
		t.Fatalf("sensitive text leaked in semantic observation: %s", string(b))
	}
	if digests.semantic == ([32]byte{}) {
		t.Fatal("semantic digest must be non-zero")
	}
	if digests.frame != ([32]byte{}) {
		t.Fatal("semantic observation must not produce a pixel frame digest")
	}
	// Verify deep ownership: mutating safe does not mutate raw.
	*safe.Nodes[0].Value = "mutated"
	if *raw.Nodes[0].Value != "secret-ssn-999" {
		t.Fatal("semantic sanitize aliased raw node value")
	}
}

func TestPrivacySemanticRejectsIncompleteAndScreenshotBytes(t *testing.T) {
	policy := PrivacyPolicy{PID: 1, WindowID: 2}
	sem := Observation{
		ID:       "o-sem",
		Epoch:    1,
		Mode:     ObservationModeSemantic,
		Complete: false,
		Surface:  OSWindowSurface(Window{PID: 1, ID: 2, Bounds: Bounds{0, 0, 100, 80}}),
	}
	if _, err := Sanitize(sem, policy); err == nil {
		t.Fatal("incomplete semantic observation accepted")
	}
	sem.Complete = true
	sem.Screenshot = &Screenshot{MIMEType: "image/png", Base64: "AAAA", Width: 10, Height: 10}
	if _, err := Sanitize(sem, policy); err == nil {
		t.Fatal("semantic observation carrying screenshot bytes accepted")
	}
	// Bracketed mode still enforces PNG screenshot presence and masking.
	bracketed := Observation{
		ID:       "o-brk",
		Epoch:    1,
		Mode:     ObservationModeBracketed,
		Complete: true,
		Surface:  OSWindowSurface(Window{PID: 1, ID: 2, Bounds: Bounds{0, 0, 100, 80}}),
	}
	if _, err := Sanitize(bracketed, policy); err == nil {
		t.Fatal("bracketed observation without PNG screenshot accepted")
	}
}
