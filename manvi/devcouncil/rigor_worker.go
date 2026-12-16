package devcouncil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/rpcworker"
)

const (
	maxRigorWorkers       = 16
	defaultRigorMaxFrame  = 32 << 20
	rigorWorkerIdleExpiry = 2 * time.Minute
	rigorProbeTimeout     = 2 * time.Second
)

type rigorWorkerKey struct {
	id                rpcworker.BinaryIdentity
	leanKernelMode    string
	leanKernelTimeout string
}

var (
	rigorWorkersMu sync.Mutex
	rigorWorkers   = make(map[rigorWorkerKey]*rpcworker.Supervisor)
	rigorServeCap  = make(map[rpcworker.BinaryIdentity]bool)
)

func currentRigorWorkerKey(binary, root string) (rigorWorkerKey, bool) {
	id, ok := rpcworker.ResolveBinaryIdentity(binary, root)
	if !ok {
		return rigorWorkerKey{}, false
	}
	return rigorWorkerKey{
		id:                id,
		leanKernelMode:    strings.TrimSpace(os.Getenv("DC_VERIFY_LEAN_KERNEL")),
		leanKernelTimeout: strings.TrimSpace(os.Getenv("DC_LEAN_KERNEL_TIMEOUT_MS")),
	}, true
}

// probeRigorServe checks once per BinaryIdentity whether binary supports
// `dcverify serve` by running `binary serve --help` with /dev/null stdin so
// legacy CLI binaries or test stand-ins that drain stdin to EOF never hang on
// a persistent stdio handshake.
//
// Returns (supported, timedOut).
func probeRigorServe(ctx context.Context, binary string, id rpcworker.BinaryIdentity) (bool, bool) {
	rigorWorkersMu.Lock()
	if supported, cached := rigorServeCap[id]; cached {
		rigorWorkersMu.Unlock()
		return supported, false
	}
	rigorWorkersMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, rigorProbeTimeout)
	defer cancel()

	// #nosec G204 -- binary is the operator-configured dcverify executable.
	cmd := exec.CommandContext(probeCtx, binary, "serve", "--help")
	proc.ConfigureGroup(cmd)
	cmd.Env = childenv.Inherit()
	cmd.Stdin = nil
	outBuf := &proc.CappedBuffer{Limit: 16 << 10}
	cmd.Stdout = outBuf
	cmd.Stderr = &proc.CappedBuffer{Limit: 4 << 10}
	cmd.WaitDelay = 500 * time.Millisecond

	err := cmd.Run()
	if probeCtx.Err() != nil {
		// If the caller's deadline expired (e.g. a hung binary), surface the
		// timeout without caching a false negative.
		return false, errors.Is(probeCtx.Err(), context.DeadlineExceeded) && ctx.Err() != nil
	}
	supported := err == nil && (bytes.Contains(bytes.ToLower(outBuf.Bytes()), []byte("json-rpc")) ||
		bytes.Contains(bytes.ToLower(outBuf.Bytes()), []byte("serve")))

	rigorWorkersMu.Lock()
	rigorServeCap[id] = supported
	rigorWorkersMu.Unlock()
	return supported, false
}

func getRigorSupervisor(ctx context.Context, binary, root string) (*rpcworker.Supervisor, bool, bool) {
	key, ok := currentRigorWorkerKey(binary, root)
	if !ok {
		return nil, false, false
	}
	supported, timedOut := probeRigorServe(ctx, binary, key.id)
	if timedOut {
		return nil, false, true
	}
	if !supported {
		return nil, false, false
	}
	rigorWorkersMu.Lock()
	defer rigorWorkersMu.Unlock()
	if sup, exists := rigorWorkers[key]; exists {
		return sup, true, false
	}
	if len(rigorWorkers) >= maxRigorWorkers {
		for k, old := range rigorWorkers {
			delete(rigorWorkers, k)
			go old.Close()
			break
		}
	}
	sup := rpcworker.New(rpcworker.Config{
		Binary:           binary,
		Args:             []string{"serve"},
		Env:              childenv.Inherit(),
		MaxFrameBytes:    defaultRigorMaxFrame,
		HandshakeTimeout: 5 * time.Second,
		IdleTimeout:      rigorWorkerIdleExpiry,
		OnSpawn: func() {
			procSpawns.Add(1)
		},
		Handshake: func(ctx context.Context, call rpcworker.CallFunc, _ rpcworker.NotifyFunc) error {
			raw, err := call(ctx, "initialize", map[string]any{
				"clientInfo": map[string]any{"name": "manvi", "version": "1"},
			})
			if err != nil {
				return err
			}
			var resp struct {
				OK              bool   `json:"ok"`
				SchemaVersion   int    `json:"schema_version"`
				ProtocolVersion string `json:"protocolVersion"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return errors.New("unexpected dcverify serve initialize response")
			}
			if !resp.OK && strings.TrimSpace(resp.ProtocolVersion) == "" && resp.SchemaVersion == 0 {
				return errors.New("unexpected dcverify serve initialize response")
			}
			return nil
		},
	})
	rigorWorkers[key] = sup
	return sup, true, false
}

// closeRigorWorker shuts down any persistent dcverify worker for binary.
func closeRigorWorker(binary, root string) {
	key, ok := currentRigorWorkerKey(binary, root)
	if !ok {
		return
	}
	rigorWorkersMu.Lock()
	sup, exists := rigorWorkers[key]
	if exists {
		delete(rigorWorkers, key)
	}
	rigorWorkersMu.Unlock()
	if exists {
		sup.Close()
	}
}
