package flags

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/flagreg"
)

func testRegistry(t *testing.T) *flagreg.Registry {
	t.Helper()
	r := flagreg.New(flagreg.WithEnvPrefix(EnvPrefix))
	if err := DefineHarnessFlags(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestManviDefinesThirtySixOwnFlags(t *testing.T) {
	r := flagreg.New(flagreg.WithEnvPrefix(EnvPrefix))
	if err := DefineManviFlags(r); err != nil {
		t.Fatal(err)
	}
	if got := len(r.Keys()); got != 36 {
		t.Fatalf("DefineManviFlags registered %d keys, want 36: %v", got, r.Keys())
	}
}

func TestLocalSamplingDefaultsMatchWhatTheCatalogueClaims(t *testing.T) {
	reg := testRegistry(t)

	for key, want := range map[string]string{
		LLMLocalTopK: "20",
		LLMLocalTopP: "0.95",
	} {
		d, ok := reg.Def(key)
		if !ok {
			t.Fatalf("%s is not defined", key)
		}
		if d.Default != want {
			t.Errorf("%s default = %q, want %q", key, d.Default, want)
		}
	}

	d, ok := reg.Def(LLMLocalTemperature)
	if !ok {
		t.Fatal("llm.local.temperature is not defined")
	}
	if d.Default != "0.7" {
		t.Errorf("temperature default = %q, want 0.7", d.Default)
	}
	for _, want := range []string{"0.7", "1.0"} {
		if !strings.Contains(d.Description, want) {
			t.Errorf("the temperature Description does not mention %q", want)
		}
	}
}

func TestTheDelegationBoundsHaveCeilings(t *testing.T) {
	for _, tc := range []struct {
		name, key, value string
	}{
		{"fanout past the ceiling", AgentsMaxFanout, "100000"},
		{"fanout below one", AgentsMaxFanout, "0"},
		{"fanout negative", AgentsMaxFanout, "-1"},
		{"depth past the ceiling", AgentsMaxSpawnDepth, "99"},
		{"depth negative", AgentsMaxSpawnDepth, "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := testRegistry(t)
			err := reg.LoadConfig(map[string]string{tc.key: tc.value})
			if err == nil {
				v, _ := reg.Lookup(tc.key)
				t.Fatalf("%s = %q was accepted (now %q)", tc.key, tc.value, v.Raw)
			}
			for _, want := range []string{tc.key, tc.value} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to mention %q", err, want)
				}
			}
			if v, _ := reg.Lookup(tc.key); v.Origin != flagreg.OriginDefault {
				t.Errorf("%s = %q (%s) after a refused load", tc.key, v.Raw, v.Origin)
			}
		})
	}

	reg := testRegistry(t)
	if err := reg.LoadConfig(map[string]string{
		AgentsMaxFanout:     "32",
		AgentsMaxSpawnDepth: "0",
	}); err != nil {
		t.Fatalf("the legal ends of the ranges were refused: %v", err)
	}
}

func TestBoundsOnlyBindWhereTheyAreDeclared(t *testing.T) {
	reg := testRegistry(t)
	if err := reg.LoadConfig(map[string]string{LLMLocalSeed: "-9223372036854775808"}); err != nil {
		t.Errorf("an unbounded flag rejected a value: %v", err)
	}
}
