package codingagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	manviWorkerSubcommand     = "_local-worker"
	manviMethodInitialize     = "initialize"
	manviMethodTurnStart      = "turn/start"
	manviMethodTurnContinue   = "turn/continue"
	manviMethodSetModel       = "session/set_model"
	manviMethodEvent          = "event"
	manviMethodRegisterPGID   = "memguard/register_pgid"
	manviMethodUnregisterPGID = "memguard/unregister_pgid"
)

type manviWorkerInitParams struct {
	Cwd               string `json:"cwd"`
	Mode              string `json:"mode"`
	AcknowledgeBypass bool   `json:"acknowledge_bypass,omitempty"`
	MaxTurns          int    `json:"max_turns,omitempty"`
	Model             string `json:"model,omitempty"`
	BaseURL           string `json:"base_url,omitempty"`
}

// manviWorkerInitParamsFor is what the host sends the worker: every Options
// field the session's loop reads (see manviLoopConfig). Fields it leaves out
// are host-side only: Provider and Program pick and start the worker,
// ExtraEnv becomes the worker's environment, OnChildPGID is relayed over the
// wire, and Resume, McpServers, MaxBudgetUSD, Temperature, TopP and Seed are
// not read by a native session. TestManviWorkerOptionsAreAccountedFor keeps
// that list complete.
func manviWorkerInitParamsFor(opts Options, model, baseURL string) manviWorkerInitParams {
	return manviWorkerInitParams{
		Cwd:               opts.Cwd,
		Mode:              opts.Mode,
		AcknowledgeBypass: opts.AcknowledgeBypass,
		MaxTurns:          opts.MaxTurns,
		Model:             model,
		BaseURL:           baseURL,
	}
}

// options rebuilds, inside the worker, the Options the host validated.
func (p manviWorkerInitParams) options(onChildPGID func(pgid int, active bool)) Options {
	return Options{
		Provider:          "manvi",
		Cwd:               p.Cwd,
		Mode:              p.Mode,
		AcknowledgeBypass: p.AcknowledgeBypass,
		MaxTurns:          p.MaxTurns,
		Model:             p.Model,
		BaseURL:           p.BaseURL,
		OnChildPGID:       onChildPGID,
	}
}

type manviWorkerInitResult struct {
	Effective Effective `json:"effective"`
}

type manviWorkerStartTurnParams struct {
	Prompt string `json:"prompt"`
}

type manviWorkerContinueTurnParams struct {
	Message string `json:"message"`
}

type manviWorkerSetModelParams struct {
	Model string `json:"model"`
}

type manviWorkerSetModelResult struct {
	Model     string    `json:"model"`
	Effective Effective `json:"effective"`
}

type manviWorkerEventParams struct {
	TurnID           string  `json:"turn_id,omitempty"`
	Text             string  `json:"text,omitempty"`
	Status           string  `json:"status,omitempty"`
	Tools            []Tool  `json:"tools,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	TruncatedBySteps bool    `json:"truncated_by_steps,omitempty"`
}

type manviWorkerPGIDParams struct {
	PGID int `json:"pgid"`
}

type manviWorkerError struct {
	Message string `json:"message"`
}

// validateManviWorkerFrame validates JSON-RPC frames emitted by the local
// Manvi worker process: bounded, valid UTF-8, single JSON object with no
// duplicate keys, and strictly either a notification (method) or a response
// (id + exactly one of result/error).
func validateManviWorkerFrame(raw []byte) error {
	seen, err := validateFrameShape(raw, "Manvi")
	if err != nil {
		return err
	}
	if !seen["method"] && (!seen["id"] || seen["result"] == seen["error"]) {
		return errors.New("Manvi worker frame is neither a notification nor a response")
	}
	if seen["method"] && (seen["result"] || seen["error"]) {
		return errors.New("Manvi worker frame mixes a notification and response")
	}
	return nil
}

// RunManviWorker runs the isolated local ManviSession worker loop over stdio
// JSON-RPC. It is invoked by the internal `manvi _local-worker` subcommand,
// spawned by StartManvi in its own process group.
func RunManviWorker(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return runManviWorker(ctx, stdin, stdout, nil, "")
}

// RunManviWorkerWithProvider runs the worker loop backed by an explicit
// llm.Provider (for deterministic tests of the JSON-RPC worker protocol).
func RunManviWorkerWithProvider(ctx context.Context, stdin io.Reader, stdout io.Writer, provider llm.Provider, model string) error {
	return runManviWorker(ctx, stdin, stdout, provider, model)
}

func runManviWorker(parent context.Context, stdin io.Reader, stdout io.Writer, injectedProvider llm.Provider, injectedModel string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var writeMu sync.Mutex
	writeFrame := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = stdout.Write(data)
		return err
	}

	writeNotify := func(method string, params any) {
		raw, err := json.Marshal(params)
		if err != nil {
			return
		}
		_ = writeFrame(packet{
			Method: method,
			Params: raw,
		})
	}

	writeResult := func(id json.RawMessage, result any) error {
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return writeFrame(packet{
			ID:     id,
			Result: raw,
		})
	}

	writeError := func(id json.RawMessage, err error) error {
		raw, mErr := json.Marshal(manviWorkerError{Message: err.Error()})
		if mErr != nil {
			return mErr
		}
		return writeFrame(packet{
			ID:    id,
			Error: raw,
		})
	}

	onChildPGID := func(pgid int, active bool) {
		if pgid <= 0 {
			return
		}
		if active {
			writeNotify(manviMethodRegisterPGID, manviWorkerPGIDParams{PGID: pgid})
		} else {
			writeNotify(manviMethodUnregisterPGID, manviWorkerPGIDParams{PGID: pgid})
		}
	}

	// Child PGIDs reach the host through Options.OnChildPGID below: the session
	// wraps each turn's context with childgroup.With, so only
	// children started by this worker's turns are reported.

	type scanLine struct {
		data []byte
		err  error
	}
	lines := make(chan scanLine, 8)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 4096), MaxFrameBytes+1)
		for scanner.Scan() {
			cp := append([]byte(nil), scanner.Bytes()...)
			select {
			case lines <- scanLine{data: cp}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- scanLine{err: err}:
			case <-ctx.Done():
			}
		}
	}()

	var (
		sess    *ManviSession
		eventWG sync.WaitGroup
	)
	cleanup := func() {
		cancel()
		if sess != nil {
			_, _ = sess.Close()
		}
		eventWG.Wait()
	}
	defer cleanup()

	for {
		select {
		case <-ctx.Done():
			return nil
		case item, ok := <-lines:
			if !ok {
				return nil
			}
			if item.err != nil {
				return item.err
			}
			var req packet
			if err := json.Unmarshal(item.data, &req); err != nil {
				return fmt.Errorf("decode worker request: %w", err)
			}
			switch req.Method {
			case manviMethodInitialize:
				if sess != nil {
					if err := writeResult(req.ID, manviWorkerInitResult{Effective: sess.Effective()}); err != nil {
						return err
					}
					continue
				}
				var params manviWorkerInitParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					if wErr := writeError(req.ID, fmt.Errorf("invalid initialize params: %w", err)); wErr != nil {
						return wErr
					}
					continue
				}
				opts := params.options(onChildPGID)
				model := injectedModel
				if model == "" {
					model = params.Model
				}
				s, err := newManviSession(ctx, opts, injectedProvider, model)
				if err != nil {
					if wErr := writeError(req.ID, err); wErr != nil {
						return wErr
					}
					continue
				}
				if err := s.Initialize(ctx); err != nil {
					_, _ = s.Close()
					if wErr := writeError(req.ID, err); wErr != nil {
						return wErr
					}
					continue
				}
				sess = s
				eventWG.Add(1)
				go func(local *ManviSession) {
					defer eventWG.Done()
					for {
						ev, err := local.Next(ctx)
						if err != nil {
							return
						}
						writeNotify(manviMethodEvent, manviWorkerEventParams{
							TurnID:           ev.TurnID,
							Text:             ev.Text,
							Status:           ev.Status,
							Tools:            ev.Tools,
							CostUSD:          ev.CostUSD,
							TruncatedBySteps: ev.TruncatedBySteps,
						})
					}
				}(sess)
				if err := writeResult(req.ID, manviWorkerInitResult{Effective: sess.Effective()}); err != nil {
					return err
				}

			case manviMethodTurnStart:
				if sess == nil {
					if wErr := writeError(req.ID, errors.New("manvi worker session is not initialized")); wErr != nil {
						return wErr
					}
					continue
				}
				var params manviWorkerStartTurnParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					if wErr := writeError(req.ID, fmt.Errorf("invalid turn/start params: %w", err)); wErr != nil {
						return wErr
					}
					continue
				}
				if err := sess.StartTurn(ctx, params.Prompt); err != nil {
					if wErr := writeError(req.ID, err); wErr != nil {
						return wErr
					}
					continue
				}
				if err := writeResult(req.ID, struct{}{}); err != nil {
					return err
				}

			case manviMethodTurnContinue:
				if sess == nil {
					if wErr := writeError(req.ID, errors.New("manvi worker session is not initialized")); wErr != nil {
						return wErr
					}
					continue
				}
				var params manviWorkerContinueTurnParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					if wErr := writeError(req.ID, fmt.Errorf("invalid turn/continue params: %w", err)); wErr != nil {
						return wErr
					}
					continue
				}
				if err := sess.ContinueTurn(ctx, params.Message); err != nil {
					if wErr := writeError(req.ID, err); wErr != nil {
						return wErr
					}
					continue
				}
				if err := writeResult(req.ID, struct{}{}); err != nil {
					return err
				}

			case manviMethodSetModel:
				if sess == nil {
					if wErr := writeError(req.ID, errors.New("manvi worker session is not initialized")); wErr != nil {
						return wErr
					}
					continue
				}
				var params manviWorkerSetModelParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					if wErr := writeError(req.ID, fmt.Errorf("invalid session/set_model params: %w", err)); wErr != nil {
						return wErr
					}
					continue
				}
				model, err := sess.SetModel(ctx, params.Model)
				if err != nil {
					if wErr := writeError(req.ID, err); wErr != nil {
						return wErr
					}
					continue
				}
				if err := writeResult(req.ID, manviWorkerSetModelResult{
					Model:     model,
					Effective: sess.Effective(),
				}); err != nil {
					return err
				}

			default:
				if len(req.ID) > 0 {
					if wErr := writeError(req.ID, fmt.Errorf("unknown worker method %q", req.Method)); wErr != nil {
						return wErr
					}
				}
			}
		}
	}
}
