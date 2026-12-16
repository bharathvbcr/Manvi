package cfgmerge

import "testing"

func TestMergeBasic(t *testing.T) {
	got := Merge(
		map[string]string{"host": "localhost", "port": "8080"},
		map[string]string{"port": "9090"},
		map[string]string{"env": "prod"},
	)
	if got["host"] != "localhost" || got["port"] != "9090" || got["env"] != "prod" {
		t.Fatalf("unexpected merged config: %+v", got)
	}
}
