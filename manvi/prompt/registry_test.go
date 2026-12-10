package prompt

import (
	"strings"
	"testing"
)

func TestRegistryCompileOmitsUnsatisfiedRequirements(t *testing.T) {
	reg := NewRegistry()
	err := reg.Register(
		SectionDescriptor{
			Name:      "base",
			Order:     10,
			Essential: true,
			Text:      "Base contract.",
		},
		SectionDescriptor{
			Name:          "write-only",
			Order:         20,
			RequiresWrite: true,
			Text:          "Run stress tests and edit files.",
		},
		SectionDescriptor{
			Name:          "needs-grep",
			Order:         30,
			RequiresTools: []string{"devcouncil_grep"},
			Text:          "Use devcouncil_grep with include_ignored.",
		},
		SectionDescriptor{
			Name:           "needs-nav",
			Order:          40,
			RequiresGroups: []string{"nav"},
			Text:           "Use devcouncil_code for navigation.",
		},
		SectionDescriptor{
			Name:      "local-only",
			Order:     50,
			Providers: []string{"local"},
			Text:      "Local scaffolding.",
		},
	)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	surface := NewSurface("anthropic", DensityFull, []string{"devcouncil_read_file"}, []string{"core"}, false)
	text, report := reg.Compile(surface, 0)

	if text != "Base contract." {
		t.Fatalf("compiled text = %q, want only Base contract.", text)
	}
	if len(report.Included) != 1 || report.Included[0].Name != "base" {
		t.Fatalf("included = %+v, want only base", report.Included)
	}

	omitted := make(map[string]Omitted, len(report.Omitted))
	for _, o := range report.Omitted {
		omitted[o.Name] = o
	}
	wantReasons := map[string]string{
		"write-only": "write permission",
		"needs-grep": "devcouncil_grep",
		"needs-nav":  "nav",
		"local-only": "provider",
	}
	for name, substr := range wantReasons {
		o, ok := omitted[name]
		if !ok {
			t.Errorf("section %q was not recorded in Report.Omitted: %+v", name, report.Omitted)
			continue
		}
		if !IsCapabilityOmission(o) {
			t.Errorf("section %q omitted reason %q is not marked as a capability omission", name, o.Reason)
		}
		if !strings.Contains(o.Reason, substr) {
			t.Errorf("section %q omitted reason = %q, want substring %q", name, o.Reason, substr)
		}
	}
}

func TestRegistryCompileIncludesWhenCapabilitiesSatisfied(t *testing.T) {
	reg := NewRegistry()
	err := reg.Register(
		SectionDescriptor{
			Name:      "base",
			Order:     10,
			Essential: true,
			Text:      "Base.",
		},
		SectionDescriptor{
			Name:           "full-cap",
			Order:          20,
			RequiresTools:  []string{"devcouncil_grep", "devcouncil_write_file"},
			RequiresGroups: []string{"core", "nav"},
			RequiresWrite:  true,
			Providers:      []string{"local"},
			Render: func(s CapabilitySurface) string {
				return "Rendered for " + s.Provider() + " (" + string(s.Density()) + ")."
			},
		},
	)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	surface := NewSurface("local", DensityCompact, []string{"devcouncil_grep", "devcouncil_write_file"}, []string{"core", "nav"}, true)
	text, report := reg.Compile(surface, 0)

	want := "Base.\n\nRendered for local (compact)."
	if text != want {
		t.Fatalf("compiled text = %q, want %q", text, want)
	}
	if len(report.Omitted) != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected omitted/failed: %+v", report)
	}
}

func TestRegistryCompileIsDeterministicAndRespectsBudget(t *testing.T) {
	build := func() (string, Report) {
		reg := NewRegistry()
		_ = reg.Register(
			SectionDescriptor{Name: "b", Order: 20, Essential: false, Text: strings.Repeat("word ", 100)},
			SectionDescriptor{Name: "a", Order: 10, Essential: true, Text: "Essential contract."},
		)
		return reg.Compile(NewSurface("local", DensityCompact, nil, nil, false), 20)
	}

	first, rep1 := build()
	second, rep2 := build()
	if first != second {
		t.Fatalf("output not byte-identical:\n%q\nvs\n%q", first, second)
	}
	if !strings.Contains(first, "Essential contract.") {
		t.Fatalf("essential section dropped: %q", first)
	}
	if strings.Contains(first, "word word") {
		t.Fatalf("non-essential oversized section was not dropped: %q", first)
	}
	if len(rep1.Omitted) != 1 || rep1.Omitted[0].Name != "b" || IsCapabilityOmission(rep1.Omitted[0]) {
		t.Fatalf("budget drop should be recorded as non-capability omission, got %+v", rep1.Omitted)
	}
	if len(rep1.Omitted) != len(rep2.Omitted) {
		t.Fatalf("report not deterministic: %+v vs %+v", rep1, rep2)
	}
}

func TestRegistryRejectsDuplicateAndNamelessDescriptors(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(SectionDescriptor{Name: ""}); err == nil {
		t.Fatal("expected error for empty descriptor name")
	}
	if err := reg.Register(SectionDescriptor{Name: "dup", Text: "a"}); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if err := reg.Register(SectionDescriptor{Name: "dup", Text: "b"}); err == nil {
		t.Fatal("expected error for duplicate descriptor name")
	}
	if err := reg.AddSource(Static("dup", 10, false, "c")); err == nil {
		t.Fatal("expected error for source colliding with descriptor name")
	}
}

func TestRegistryCompileHandlesNilSurface(t *testing.T) {
	reg := NewRegistry()
	_ = reg.Register(
		SectionDescriptor{Name: "base", Order: 10, Essential: true, Text: "Hello."},
		SectionDescriptor{Name: "write", Order: 20, RequiresWrite: true, Text: "Write."},
	)
	text, report := reg.Compile(nil, 0)
	if text != "Hello." {
		t.Fatalf("got %q, want Hello.", text)
	}
	if len(report.Omitted) != 1 || report.Omitted[0].Name != "write" {
		t.Fatalf("omitted = %+v, want write", report.Omitted)
	}
}
