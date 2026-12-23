package local

import (
	"errors"
	"testing"
)

// The compiler is reached after schemas are checked, but it does not rely on
// that: a shape it cannot read is an unsupported schema, not a panic.
func TestCompilerRefusesNonObjectSubschemas(t *testing.T) {
	for name, compile := range map[string]func(*gbnfBuilder) (string, error){
		"items": func(b *gbnfBuilder) (string, error) {
			return b.compileArray("a", map[string]any{"items": true}, 0)
		},
		"anyOf not a list": func(b *gbnfBuilder) (string, error) {
			return b.compileSchema("a", map[string]any{"anyOf": "x"}, 0)
		},
		"anyOf variant": func(b *gbnfBuilder) (string, error) {
			return b.compileSchema("a", map[string]any{"anyOf": []any{true}}, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if expr, err := compile(&gbnfBuilder{}); !errors.Is(err, errUnsupportedSchema) {
				t.Errorf("compiled to %q, %v; want errUnsupportedSchema", expr, err)
			}
		})
	}
}
