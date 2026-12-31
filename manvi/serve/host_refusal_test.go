package serve

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestWarmDevmapPoolPropagatesRepoLocalAndSlowLookupErrors(t *testing.T) {
	t.Run("refused component setting returns refusal error without synthetic path", func(t *testing.T) {
		root := hp.Repo(t)
		for _, tc := range []struct {
			val  string
			want string
		}{
			{"off", "devmap: turned off by MANVI_MAP_BINARY"},
			{"devmap", "devmap: MANVI_MAP_BINARY is not a path"},
		} {
			t.Run(tc.val, func(t *testing.T) {
				comp := hostprogram.Setting("MANVI_MAP_BINARY", "devmap", tc.val)
				pool := NewWarmDevmapPoolComponent(comp)
				defer func() { _ = pool.Close() }()

				w := pool.ForRoot(t.Context(), root)
				_, err := w.Status(t.Context())
				if err == nil {
					t.Fatal("expected refusal error from Status, got nil")
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("Status err = %q, want substring %q", err.Error(), tc.want)
				}
				if strings.Contains(err.Error(), "/manvi-") {
					t.Errorf("Status err leaked synthetic path: %v", err)
				}
			})
		}
	})
	t.Run("repo-local binary returns proc.ErrRepositoryLocal without synthetic path", func(t *testing.T) {
		root := hp.Repo(t)
		standIn := hp.NewStandIn(t, filepath.Join(root, "target"), "devmap")
		binary := filepath.Join(standIn.Dir, "devmap")
		pool := NewWarmDevmapPool(binary)
		defer func() { _ = pool.Close() }()

		w := pool.ForRoot(t.Context(), root)
		_, err := w.Status(t.Context())
		if err == nil {
			t.Fatal("expected refusal error from Status, got nil")
		}
		if !errors.Is(err, proc.ErrRepositoryLocal) {
			t.Errorf("Status err = %v, want errors.Is(proc.ErrRepositoryLocal)", err)
		}
		if strings.Contains(err.Error(), "/manvi-") {
			t.Errorf("Status err leaked synthetic path: %v", err)
		}
		standIn.Untouched(t)

		// A refusal is not kept: a program that is fine by the next request runs.
		pool.mu.Lock()
		kept := len(pool.clients)
		pool.mu.Unlock()
		if w.pooled || kept != 0 {
			t.Errorf("a refused program is pooled (pooled=%v, entries=%d)", w.pooled, kept)
		}
	})

	t.Run("slow lookup returns *hostprogram.SlowLookup without synthetic path", func(t *testing.T) {
		root := hp.Repo(t)
		standIn := hp.NewStandIn(t, t.TempDir(), "devmap")
		binary := filepath.Join(standIn.Dir, "devmap")
		hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
		pool := NewWarmDevmapPool(binary)
		defer func() { _ = pool.Close() }()

		slowCtx := hostprogram.WithLookupLimit(t.Context(), 0)
		w := pool.ForRoot(slowCtx, root)
		_, err := w.Status(t.Context())
		if err == nil {
			t.Fatal("expected SlowLookup error from Status, got nil")
		}
		var slow *hostprogram.SlowLookup
		if !errors.As(err, &slow) {
			t.Errorf("Status err = %T (%v), want *hostprogram.SlowLookup", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Status err = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
		if strings.Contains(err.Error(), "/manvi-") {
			t.Errorf("Status err leaked synthetic path: %v", err)
		}
		standIn.Untouched(t)
	})

	t.Run("canceled context returns context.Canceled without synthetic path", func(t *testing.T) {
		root := hp.Repo(t)
		standIn := hp.NewStandIn(t, t.TempDir(), "devmap")
		binary := filepath.Join(standIn.Dir, "devmap")
		hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
		pool := NewWarmDevmapPool(binary)
		defer func() { _ = pool.Close() }()

		gone, cancel := context.WithCancel(t.Context())
		cancel()
		w := pool.ForRoot(gone, root)
		_, err := w.Status(t.Context())
		if err == nil {
			t.Fatal("expected context.Canceled error from Status, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Status err = %v, want errors.Is(context.Canceled)", err)
		}
		if strings.Contains(err.Error(), "/manvi-") {
			t.Errorf("Status err leaked synthetic path: %v", err)
		}
		standIn.Untouched(t)
	})
}

func TestResolvePRReviewGrepClientEnvRefusal(t *testing.T) {
	root := hp.Repo(t)
	for _, tc := range []struct {
		envVal string
		want   string
	}{
		{"off", "dcgrep: turned off by MANVI_GREP_BINARY"},
		{"dcgrep", "dcgrep: MANVI_GREP_BINARY is not a path"},
	} {
		t.Run(tc.envVal, func(t *testing.T) {
			t.Setenv("MANVI_GREP_BINARY", tc.envVal)
			m := &PRReviewModule{}
			client, status, reason := m.resolvePRReviewGrepClient(t.Context(), root)
			if client != nil || status != PRCheckNotRun {
				t.Fatalf("got client=%v status=%q, want nil, %q", client, status, PRCheckNotRun)
			}
			if !strings.Contains(reason, tc.want) {
				t.Errorf("reason = %q, want substring %q", reason, tc.want)
			}
			if strings.Contains(reason, "/manvi-") {
				t.Errorf("reason leaked synthetic path: %q", reason)
			}
		})
	}
}

func TestVerifyRunnerRunRigorRefusedSetting(t *testing.T) {
	root := hp.Repo(t)
	for _, tc := range []struct {
		val  string
		want string
	}{
		{"off", "dcverify: turned off by MANVI_VERIFY_BINARY"},
		{"dcverify", "dcverify: MANVI_VERIFY_BINARY is not a path"},
	} {
		t.Run(tc.val, func(t *testing.T) {
			comp := hostprogram.Setting("MANVI_VERIFY_BINARY", "dcverify", tc.val)
			asked := "unasked"
			r := &VerifyRunner{deps: VerifyDeps{
				VerifierBinary:  comp.Path,
				VerifierChosen:  comp.Chosen,
				VerifierRefused: comp.Refused,
				NewVerifier: func(_, bin, _ string) (devcouncil.PathChecker, error) {
					asked = bin
					return nil, errors.New("stop here")
				},
			}}
			var said []string
			r.runRigor(t.Context(), &VerifyRecord{Worktree: root}, nil, verifyScope{},
				func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) })
			joined := strings.Join(said, "\n")
			if asked != "" {
				t.Errorf("NewVerifier called with binary %q, want empty", asked)
			}
			if !strings.Contains(joined, tc.want) {
				t.Errorf("degraded = %q, want substring %q", joined, tc.want)
			}
			if strings.Contains(joined, "/manvi-") {
				t.Errorf("degraded leaked synthetic path: %q", joined)
			}
		})
	}
}

func TestPRReviewModulePropagatesRefusedGrepAndVerifier(t *testing.T) {
	root := hp.Repo(t)

	for _, tc := range []struct {
		val  string
		want string
	}{
		{"off", "dcgrep: turned off by MANVI_GREP_BINARY"},
		{"dcgrep", "dcgrep: MANVI_GREP_BINARY is not a path"},
	} {
		t.Run("grep_"+tc.val, func(t *testing.T) {
			comp := hostprogram.Setting("MANVI_GREP_BINARY", "dcgrep", tc.val)
			m := &PRReviewModule{Deps: PRReviewDeps{
				GrepBinary:  comp.Path,
				GrepChosen:  comp.Chosen,
				GrepRefused: comp.Refused,
			}}
			client, status, reason := m.resolvePRReviewGrepClient(t.Context(), root)
			if client != nil || status != PRCheckNotRun {
				t.Fatalf("got client=%v status=%q, want nil, %q", client, status, PRCheckNotRun)
			}
			if !strings.Contains(reason, tc.want) {
				t.Errorf("reason = %q, want substring %q", reason, tc.want)
			}
			if strings.Contains(reason, "/manvi-") {
				t.Errorf("reason leaked synthetic path: %q", reason)
			}
		})
	}

	t.Run("verifier_refused_in_autofix", func(t *testing.T) {
		comp := hostprogram.Setting("MANVI_VERIFY_BINARY", "dcverify", "off")
		var asked []string
		m := &PRReviewModule{Deps: PRReviewDeps{
			VerifierBinary:  comp.Path,
			VerifierChosen:  comp.Chosen,
			VerifierRefused: comp.Refused,
			NewVerifier: func(_, bin, _ string) (devcouncil.PathChecker, error) {
				asked = append(asked, bin)
				return nil, nil
			},
		}}
		_, err := m.verifyAutoFixWorktreeWithDevmap(t.Context(), root, root, []string{"a"}, nil, nil)
		if err == nil || len(asked) != 0 {
			t.Fatalf("err=%v, asked=%v; want refusal error without calling NewVerifier", err, asked)
		}
		if !strings.Contains(err.Error(), "dcverify: turned off by MANVI_VERIFY_BINARY") {
			t.Errorf("err = %q, want refusal reason", err.Error())
		}
		if strings.Contains(err.Error(), "/manvi-") {
			t.Errorf("err leaked synthetic path: %q", err.Error())
		}
	})
}
