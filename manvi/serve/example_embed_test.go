package serve_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// [embed-snippet:start]
type hostPingModule struct{}

func (hostPingModule) Configure(r *serve.Router) error {
	return r.Register("host.ping", func(_ context.Context, _ json.RawMessage) (any, *serve.Error) {
		return map[string]bool{"pong": true}, nil
	})
}

// [embed-snippet:end]

func ExampleServer_embed() {
	var stdout bytes.Buffer
	stdin := strings.NewReader(`{"id":"0","op":"hello","params":{"protocol":1}}` + "\n" + `{"id":"1","op":"host.ping"}` + "\n")
	ctx := context.Background()

	// [embed-snippet-main:start]
	srv := serve.New(&stdout, serve.Options{
		HardRules: true,
		Posture:   serve.PostureHost,
		Modules: []serve.Module{
			hostPingModule{},
		},
	})
	if err := srv.Serve(ctx, stdin); err != nil {
		panic(err)
	}
	// [embed-snippet-main:end]

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	fmt.Println(lines[len(lines)-1])
	// Output:
	// {"id":"1","ok":true,"result":{"pong":true}}
}
