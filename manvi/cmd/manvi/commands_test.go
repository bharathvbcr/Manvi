package main

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

func TestCommandRegistryCoversEveryCLICommand(t *testing.T) {
	seen := make(map[string]bool)
	for _, spec := range clidocs.Commands() {
		seen[spec.Name] = true
		if spec.PreDispatch {
			continue
		}
		if cliCommandHandlers[spec.Name] == nil {
			t.Errorf("clidocs command %q has no handler in cliCommandHandlers", spec.Name)
		}
	}
	for name := range cliCommandHandlers {
		if !seen[name] {
			t.Errorf("cliCommandHandlers registers %q, which is absent from clidocs.Commands()", name)
		}
	}
}
