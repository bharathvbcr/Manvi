package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	spendBreakersFile    = "spend-breakers.json"
	spendSnapshotFile    = "spend-snapshot.json"
	spendLiveJournalFile = "spend-live.jsonl"
	maxSpendConfigBytes  = 64 * 1024
	maxSpendSnapBytes    = 4 * 1024 * 1024
	maxSpendJournalBytes = 4 * 1024 * 1024
	nanoPerUSD           = 1_000_000_000.0
)

// ErrSpendBreakerTripped is returned when an armed Waylode solo AI spend
// circuit breaker blocks a turn or step, or when breaker/ledger state cannot
// be read while armed (fail closed).
var ErrSpendBreakerTripped = errors.New("spend_breaker_tripped")

var spendSessionSeq atomic.Uint64

// startHome is the home folder the process started with.
var startHome, _ = os.UserHomeDir()

// inTestWithRealHome reports a `go test` binary that would use the Waylode
// folder of whoever runs it. The tests price steps at will, so one that named no
// folder of its own wrote fake spend into the real journal, and read the real
// limits. Such a test records nothing and is held to no limit.
func inTestWithRealHome(explicit bool) bool {
	if explicit || !testing.Testing() {
		return false
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "APPDATA"} {
		if os.Getenv(key) != startEnv[key] {
			return false
		}
	}
	home, err := os.UserHomeDir()
	return err == nil && home == startHome
}

// startEnv is what the other variables that move the default folder held then.
var startEnv = map[string]string{
	"XDG_CONFIG_HOME": os.Getenv("XDG_CONFIG_HOME"),
	"XDG_STATE_HOME":  os.Getenv("XDG_STATE_HOME"),
	"APPDATA":         os.Getenv("APPDATA"),
}

func nextManviSessionID() string {
	for _, envKey := range []string{"WAYLODE_SESSION_ID", "MANVI_SESSION_ID"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return v
		}
	}
	seq := spendSessionSeq.Add(1)
	return fmt.Sprintf("manvi-%d-%d", os.Getpid(), seq)
}

// spendBreakerConfig mirrors GitPulse's SpendBreakerConfig JSON schema.
type spendBreakerConfig struct {
	Enabled       bool     `json:"enabled"`
	DailyCapUSD   *float64 `json:"daily_cap_usd"`
	SessionCapUSD *float64 `json:"session_cap_usd"`
}

func defaultSpendBreakerConfig() spendBreakerConfig {
	daily := 25.0
	session := 5.0
	return spendBreakerConfig{
		Enabled:       true,
		DailyCapUSD:   &daily,
		SessionCapUSD: &session,
	}
}

// liveSpendEvent mirrors GitPulse's LiveSpendEvent JSON schema so GitPulse's
// unified SQLite spend ledger drains Manvi's live step spend seamlessly.
type liveSpendEvent struct {
	EventKey            string `json:"event_key"`
	TsUTC               string `json:"ts_utc"`
	RepoPath            string `json:"repo_path"`
	SessionID           string `json:"session_id"`
	AgentKind           string `json:"agent_kind"`
	Model               string `json:"model"`
	InputTokens         uint64 `json:"input_tokens"`
	OutputTokens        uint64 `json:"output_tokens"`
	CacheReadTokens     uint64 `json:"cache_read_tokens"`
	CacheCreationTokens uint64 `json:"cache_creation_tokens"`
	CostNanoUSD         uint64 `json:"cost_nano_usd"`
	Source              string `json:"source"`
}

// spendSnapshot mirrors GitPulse's SpendSnapshot JSON schema published beside
// spend-breakers.json.
type spendSnapshot struct {
	DayUTC            string            `json:"day_utc"`
	TodayCostNanoUSD  uint64            `json:"today_cost_nano_usd"`
	Sessions          map[string]uint64 `json:"sessions"`
	LiveJournalOffset uint64            `json:"live_journal_offset"`
	UpdatedAtMs       uint64            `json:"updated_at_ms"`
}

// resolveSpendConfigDir returns the Waylode config directory and whether it was
// explicitly configured (via Config.SpendConfigDir or env override).
func resolveSpendConfigDir(override string) (dir string, explicit bool, err error) {
	cfgDir, _, isExplicit, rerr := resolveSpendDirs(override)
	return cfgDir, isExplicit, rerr
}

// readAbsEnv reads a variable that must hold an absolute path when it is set.
func readAbsEnv(key string) (val string, isSet bool, err error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(raw) {
		return "", true, fmt.Errorf("%w: %s must be an absolute path (%q)", ErrSpendBreakerTripped, key, raw)
	}
	return filepath.Clean(raw), true, nil
}

// resolveSpendDirs returns the Waylode config directory (spend-breakers.json)
// and durable state directory (spend-snapshot.json, spend-live.jsonl), matching
// Waylode's PathLayout precedence:
//  1. Explicit override argument (`Config.SpendConfigDir`)
//  2. `WAYLODE_TOOL_CONFIG` / `GITPULSE_TOOL_CONFIG`
//  3. Explicit category overrides (`WAYLODE_CONFIG_DIR`, `WAYLODE_STATE_DIR`)
//  4. `WAYLODE_HOME` (`<home>/config`, `<home>/state`)
//  5. Platform defaults (macOS/Windows unified; Linux XDG_CONFIG_HOME / XDG_STATE_HOME)
func resolveSpendDirs(override string) (configDir, stateDir string, explicit bool, err error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		if !filepath.IsAbs(trimmed) {
			return "", "", true, fmt.Errorf("%w: SpendConfigDir must be an absolute path (%q)", ErrSpendBreakerTripped, trimmed)
		}
		clean := filepath.Clean(trimmed)
		return clean, clean, true, nil
	}

	waylodeHome, hasHome, err := readAbsEnv("WAYLODE_HOME")
	if err != nil {
		return "", "", true, err
	}
	waylodeCfg, hasCfg, err := readAbsEnv("WAYLODE_CONFIG_DIR")
	if err != nil {
		return "", "", true, err
	}
	waylodeState, hasState, err := readAbsEnv("WAYLODE_STATE_DIR")
	if err != nil {
		return "", "", true, err
	}

	for _, envKey := range []string{"WAYLODE_TOOL_CONFIG", "GITPULSE_TOOL_CONFIG"} {
		if raw := strings.TrimSpace(os.Getenv(envKey)); raw != "" {
			parent := filepath.Dir(raw)
			if parent == "" || parent == "." {
				return "", "", true, fmt.Errorf("%w: invalid %s path %q", ErrSpendBreakerTripped, envKey, raw)
			}
			sDir := parent
			if hasState {
				sDir = waylodeState
			} else if hasHome {
				sDir = filepath.Join(waylodeHome, "state")
			}
			return parent, sDir, true, nil
		}
	}

	explicit = hasHome || hasCfg || hasState

	if hasCfg {
		configDir = waylodeCfg
	} else if hasHome {
		configDir = filepath.Join(waylodeHome, "config")
	} else {
		configDir, err = platformWaylodeConfigDir()
		if err != nil {
			return "", "", explicit, err
		}
	}

	if hasState {
		stateDir = waylodeState
	} else if hasHome {
		stateDir = filepath.Join(waylodeHome, "state")
	} else {
		stateDir, err = platformWaylodeStateDir()
		if err != nil {
			return "", "", explicit, err
		}
	}

	return configDir, stateDir, explicit, nil
}

// spendHomeDir is the home directory, or an error naming what could not be
// resolved. A home that is set but blank is an error of its own: there is no
// underlying one to report.
func spendHomeDir(what string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s directory: %w", what, err)
	}
	if strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("cannot resolve %s directory: it is blank", what)
	}
	return home, nil
}

func platformWaylodeConfigDir() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		home, err := spendHomeDir("home")
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "Waylode"), nil
	case "windows":
		if appdata := strings.TrimSpace(os.Getenv("APPDATA")); appdata != "" && filepath.IsAbs(appdata) {
			return filepath.Join(appdata, "Waylode"), nil
		}
		home, err := spendHomeDir("APPDATA/home")
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "AppData", "Roaming", "Waylode"), nil
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(xdg, "waylode"), nil
		}
		home, err := spendHomeDir("XDG/home")
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config", "waylode"), nil
	}
}

func platformWaylodeStateDir() (string, error) {
	switch runtime.GOOS {
	case "darwin", "windows":
		return platformWaylodeConfigDir()
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(xdg, "waylode"), nil
		}
		home, err := spendHomeDir("XDG/home")
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "state", "waylode"), nil
	}
}

func validateSpendBreakerConfig(cfg spendBreakerConfig) error {
	checkCap := func(label string, cap *float64) error {
		if cap == nil {
			return nil
		}
		v := *cap
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 100_000.0 {
			return fmt.Errorf("%s must be between $0.01 and $100000", label)
		}
		return nil
	}
	if err := checkCap("Daily USD cap", cfg.DailyCapUSD); err != nil {
		return err
	}
	return checkCap("Per-session USD cap", cfg.SessionCapUSD)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", filepath.Base(path), maxBytes)
	}
	return os.ReadFile(path)
}

// loadSpendBreakerConfig reads the breaker file in configDir. A missing file
// yields the default caps with present false; an unreadable or invalid one
// fails closed.
func loadSpendBreakerConfig(configDir string) (cfg spendBreakerConfig, present bool, err error) {
	cfg = defaultSpendBreakerConfig()
	raw, rerr := readBoundedFile(filepath.Join(configDir, spendBreakersFile), maxSpendConfigBytes)
	if errors.Is(rerr, os.ErrNotExist) {
		return cfg, false, nil
	}
	if rerr != nil {
		return cfg, true, fmt.Errorf(
			"%w: could not read %s (%v); failing closed. Disable the breaker in Waylode Settings to resume",
			ErrSpendBreakerTripped, spendBreakersFile, rerr,
		)
	}
	if uerr := json.Unmarshal(raw, &cfg); uerr != nil {
		return cfg, true, fmt.Errorf(
			"%w: could not parse %s (%v); failing closed. Fix or disable the breaker in Waylode Settings to resume",
			ErrSpendBreakerTripped, spendBreakersFile, uerr,
		)
	}
	if verr := validateSpendBreakerConfig(cfg); verr != nil {
		return cfg, true, fmt.Errorf(
			"%w: invalid %s (%v); failing closed",
			ErrSpendBreakerTripped, spendBreakersFile, verr,
		)
	}
	return cfg, true, nil
}

// SpendCapSet reports whether a breaker file someone wrote arms a daily or
// per-session dollar cap for CheckSpendBreaker to enforce. The defaults that
// apply when Waylode is installed without that file do not count: nobody chose
// them.
func SpendCapSet(configDirOverride string) (bool, error) {
	configDir, _, explicit, err := resolveSpendDirs(configDirOverride)
	if err != nil {
		return false, err
	}
	if inTestWithRealHome(explicit) {
		return false, nil
	}
	cfg, present, err := loadSpendBreakerConfig(configDir)
	if err != nil || !present || !cfg.Enabled {
		return false, err
	}
	return (cfg.DailyCapUSD != nil && *cfg.DailyCapUSD > 0) ||
		(cfg.SessionCapUSD != nil && *cfg.SessionCapUSD > 0), nil
}

// CheckSpendBreaker evaluates the Waylode solo AI spend circuit breakers for
// sessionID. When breakers are armed (enabled == true), any unreadable or
// corrupt breaker config, snapshot, or live spend journal fails CLOSED.
// Disabling the breaker (`enabled: false`) takes effect immediately.
func CheckSpendBreaker(configDirOverride, sessionID string) error {
	configDir, stateDir, explicit, err := resolveSpendDirs(configDirOverride)
	if err != nil {
		if explicit {
			return err
		}
		// Default platform dir could not be resolved; fail closed so a broken
		// environment cannot silently waive armed breakers.
		return fmt.Errorf("%w: could not resolve Waylode config directory: %w", ErrSpendBreakerTripped, err)
	}

	if inTestWithRealHome(explicit) {
		return nil
	}

	cfg, present, err := loadSpendBreakerConfig(configDir)
	if err != nil {
		return err
	}
	if !present && !explicit {
		// If neither Waylode config dir nor state dir exists on a standalone
		// host, there are no armed user breakers or spend files yet.
		_, cerr := os.Stat(configDir)
		_, serr := os.Stat(stateDir)
		if errors.Is(cerr, os.ErrNotExist) && errors.Is(serr, os.ErrNotExist) {
			return nil
		}
	}

	if !cfg.Enabled {
		return nil
	}

	todayUTC := time.Now().UTC().Format("2006-01-02")
	sid := strings.TrimSpace(sessionID)

	var todayNano uint64
	var sessionNano uint64
	var journalOffset uint64

	snapPath := filepath.Join(stateDir, spendSnapshotFile)
	rawSnap, serr := readBoundedFile(snapPath, maxSpendSnapBytes)
	if serr != nil && errors.Is(serr, os.ErrNotExist) && stateDir != configDir {
		legacySnap := filepath.Join(configDir, spendSnapshotFile)
		if lraw, lerr := readBoundedFile(legacySnap, maxSpendSnapBytes); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			rawSnap, serr = lraw, lerr
		}
	}
	if serr != nil {
		if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf(
				"%w: could not read %s (%v); failing closed",
				ErrSpendBreakerTripped, spendSnapshotFile, serr,
			)
		}
	} else {
		var snap spendSnapshot
		if uerr := json.Unmarshal(rawSnap, &snap); uerr != nil {
			return fmt.Errorf(
				"%w: could not parse %s (%v); failing closed",
				ErrSpendBreakerTripped, spendSnapshotFile, uerr,
			)
		}
		journalOffset = snap.LiveJournalOffset
		if snap.DayUTC == todayUTC {
			todayNano = snap.TodayCostNanoUSD
			if sid != "" && snap.Sessions != nil {
				sessionNano = snap.Sessions[sid]
			}
		}
	}

	journalPath := filepath.Join(stateDir, spendLiveJournalFile)
	f, oerr := os.Open(journalPath)
	if oerr != nil && errors.Is(oerr, os.ErrNotExist) && stateDir != configDir {
		legacyJournal := filepath.Join(configDir, spendLiveJournalFile)
		if lf, lerr := os.Open(legacyJournal); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			f, oerr = lf, lerr
		}
	}
	if oerr != nil {
		if !errors.Is(oerr, os.ErrNotExist) {
			return fmt.Errorf(
				"%w: could not open %s (%v); failing closed",
				ErrSpendBreakerTripped, spendLiveJournalFile, oerr,
			)
		}
	} else {
		defer f.Close()
		info, stErr := f.Stat()
		if stErr != nil {
			return fmt.Errorf(
				"%w: could not stat %s (%v); failing closed",
				ErrSpendBreakerTripped, spendLiveJournalFile, stErr,
			)
		}
		if journalOffset > uint64(info.Size()) {
			journalOffset = 0
		}
		if journalOffset > 0 {
			if _, seekErr := f.Seek(int64(journalOffset), io.SeekStart); seekErr != nil {
				return fmt.Errorf(
					"%w: could not seek %s (%v); failing closed",
					ErrSpendBreakerTripped, spendLiveJournalFile, seekErr,
				)
			}
		}
		lr := io.LimitReader(f, maxSpendJournalBytes)
		scanner := bufio.NewScanner(lr)
		scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var ev liveSpendEvent
			if uerr := json.Unmarshal([]byte(line), &ev); uerr != nil {
				return fmt.Errorf(
					"%w: corrupt entry in %s (%v); failing closed",
					ErrSpendBreakerTripped, spendLiveJournalFile, uerr,
				)
			}
			evDay := ""
			if len(ev.TsUTC) >= 10 {
				evDay = ev.TsUTC[:10]
			}
			if evDay == todayUTC {
				todayNano += ev.CostNanoUSD
				if sid != "" && strings.TrimSpace(ev.SessionID) == sid {
					sessionNano += ev.CostNanoUSD
				}
			}
		}
		if serr := scanner.Err(); serr != nil {
			return fmt.Errorf(
				"%w: error reading %s (%v); failing closed",
				ErrSpendBreakerTripped, spendLiveJournalFile, serr,
			)
		}
	}

	todayUSD := float64(todayNano) / nanoPerUSD
	if cfg.DailyCapUSD != nil && *cfg.DailyCapUSD > 0 && todayUSD >= *cfg.DailyCapUSD {
		return fmt.Errorf(
			"%w: Daily AI spend cap reached ($%.2f / $%.2f). Adjust or disable the cap in Waylode Settings to resume",
			ErrSpendBreakerTripped, todayUSD, *cfg.DailyCapUSD,
		)
	}

	if sid != "" && cfg.SessionCapUSD != nil && *cfg.SessionCapUSD > 0 {
		sessionUSD := float64(sessionNano) / nanoPerUSD
		if sessionUSD >= *cfg.SessionCapUSD {
			return fmt.Errorf(
				"%w: Session %s reached the $%.2f per-session runaway cap ($%.2f). Adjust or disable the cap in Waylode Settings to resume",
				ErrSpendBreakerTripped, sid, *cfg.SessionCapUSD, sessionUSD,
			)
		}
	}

	return nil
}

// RecordSpendStep appends one priced Manvi step to the shared Waylode live
// spend journal (`spend-live.jsonl`) so GitPulse hooks, workbench launchers,
// and subsequent Manvi turns/steps observe spend immediately.
func RecordSpendStep(
	configDirOverride string,
	sessionID string,
	repoPath string,
	model string,
	usage llm.Usage,
	costNanoUSD int64,
	turn int,
	step int,
) error {
	if costNanoUSD <= 0 {
		return nil
	}
	configDir, stateDir, explicit, err := resolveSpendDirs(configDirOverride)
	if err != nil {
		return err
	}
	if inTestWithRealHome(explicit) {
		return nil
	}
	if !explicit {
		_, cerr := os.Stat(configDir)
		_, serr := os.Stat(stateDir)
		if errors.Is(cerr, os.ErrNotExist) && errors.Is(serr, os.ErrNotExist) {
			// Avoid creating ~/.local/state/waylode on hosts where Waylode is not configured.
			return nil
		}
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}

	now := time.Now().UTC()
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = nextManviSessionID()
	}
	ev := liveSpendEvent{
		EventKey:            fmt.Sprintf("manvi:%s:t%d:s%d:%d", sid, turn, step, now.UnixNano()),
		TsUTC:               now.Format(time.RFC3339Nano),
		RepoPath:            strings.TrimSpace(repoPath),
		SessionID:           sid,
		AgentKind:           "manvi",
		Model:               strings.TrimSpace(model),
		InputTokens:         nonNegUint64(usage.InputTokens),
		OutputTokens:        nonNegUint64(usage.OutputTokens),
		CacheReadTokens:     nonNegUint64(usage.CacheReadTokens),
		CacheCreationTokens: nonNegUint64(usage.CacheWriteTokens),
		CostNanoUSD:         uint64(costNanoUSD),
		Source:              "manvi",
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	journalPath := filepath.Join(stateDir, spendLiveJournalFile)
	f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(line)
	// A close that fails can mean the line never reached the disk, and the
	// breaker counts spend from this file.
	return errors.Join(werr, f.Close())
}

func nonNegUint64(v int) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}
