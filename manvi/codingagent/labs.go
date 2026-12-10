package codingagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
)

// Labs owns a metered Waylode Labs managed session backed by a `manvi` child
// process that receives its short-lived MANVI_LABS_TOKEN exclusively over
// MANVI_CREDENTIAL_FD (never in the process environment).
type Labs struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	done      chan struct{}
	exit      Exit
	effective Effective
	closed    bool
	events    chan Event
	err       error
}

// StartLabs starts a metered Labs session. The token is written into a closed
// pipe inherited at FD 3 and named by MANVI_CREDENTIAL_FD; childenv.Inherit
// guarantees MANVI_LABS_TOKEN never appears in the child environment.
func StartLabs(ctx context.Context, options Options, resolve func() (credentials.Secret, error)) (*Labs, error) {
	if resolve == nil {
		return nil, beforeStart(errors.New("labs managed session: no credential resolver"))
	}
	secret, err := resolve()
	if err != nil {
		return nil, beforeStart(err)
	}
	if !secret.Present() {
		return nil, beforeStart(errors.New("labs managed session: missing MANVI_LABS_TOKEN"))
	}
	program := strings.TrimSpace(options.Program)
	if program == "" {
		return nil, beforeStart(errors.New("labs managed session: empty program path"))
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return nil, beforeStart(fmt.Errorf("labs managed session: creating credential pipe: %w", err))
	}
	writeErr := secret.RevealBytes(func(raw []byte) error {
		payload, merr := json.Marshal(map[string]string{credentials.LabsTokenEnv: string(raw)})
		if merr != nil {
			return merr
		}
		_, werr := wPipe.Write(payload)
		return werr
	})
	_ = wPipe.Close()
	if writeErr != nil {
		_ = rPipe.Close()
		return nil, beforeStart(fmt.Errorf("labs managed session: writing credential pipe: %w", writeErr))
	}

	args := []string{"run", "--provider", labs.Name}
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // operator-configured manvi binary
	if options.Cwd != "" {
		cmd.Dir = options.Cwd
	}
	// Scrub all provider credentials (including MANVI_LABS_TOKEN) before
	// adding the non-secret descriptor number and provider selection.
	env := childenv.Inherit()
	env = append(env,
		credentials.CredentialFDEnv+"=3",
		"MANVI_LLM_DEFAULT_PROVIDER="+labs.Name,
	)
	if gw := strings.TrimSpace(os.Getenv(labs.EnvGatewayURL)); gw != "" {
		env = append(env, labs.EnvGatewayURL+"="+gw)
	}
	if sid := strings.TrimSpace(os.Getenv(labs.EnvSessionID)); sid != "" {
		env = append(env, labs.EnvSessionID+"="+sid)
	}
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{rPipe}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = rPipe.Close()
		return nil, beforeStart(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = rPipe.Close()
		_ = stdin.Close()
		return nil, beforeStart(err)
	}
	if err := cmd.Start(); err != nil {
		_ = rPipe.Close()
		_ = stdin.Close()
		return nil, beforeStart(err)
	}
	// Parent closes its copy of the read end immediately after Start so only
	// the child holds the pipe.
	_ = rPipe.Close()

	s := &Labs{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		done:   make(chan struct{}),
		events: make(chan Event, 32),
		effective: Effective{
			Cwd:           options.Cwd,
			ModelProvider: labs.Name,
			Model:         labs.DefaultModel,
			Sandbox:       Sandbox{Type: "none"},
		},
	}
	go s.wait()
	return s, nil
}

func (s *Labs) wait() {
	defer close(s.done)
	defer close(s.events)
	err := s.cmd.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			s.exit = Exit{Reaped: true, Code: ee.ExitCode()}
		} else {
			s.exit = Exit{Reaped: true, Code: 1}
		}
		s.err = err
		return
	}
	s.exit = Exit{Reaped: true, Code: 0}
}

func (s *Labs) PID() int {
	if s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *Labs) Initialize(context.Context) error { return nil }

func (s *Labs) Effective() Effective { return s.effective }

func (s *Labs) StartTurn(_ context.Context, prompt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("labs session closed")
	}
	_, err := io.WriteString(s.stdin, prompt+"\n")
	return err
}

func (s *Labs) ContinueTurn(ctx context.Context, prompt string) error {
	return s.StartTurn(ctx, prompt)
}

func (s *Labs) Done() <-chan struct{} { return s.done }

func (s *Labs) Next(ctx context.Context) (Event, error) {
	select {
	case <-ctx.Done():
		return neutraliseEvent(Event{}), ctx.Err()
	case ev, ok := <-s.events:
		if !ok {
			return neutraliseEvent(Event{}), io.EOF
		}
		return neutraliseEvent(ev), nil
	}
}

func (s *Labs) ValidateResponse(Request, Response) error { return nil }

func (s *Labs) Respond(context.Context, Request, Response) error { return nil }

func (s *Labs) Close() (Exit, error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		_ = s.stdin.Close()
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
	}
	s.mu.Unlock()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exit, nil
}
