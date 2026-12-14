package bedrock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/syncdir"
)

// AWS Bedrock ModelInvocationJobStatus values.
const (
	StatusSubmitted          = "Submitted"
	StatusValidating         = "Validating"
	StatusScheduled          = "Scheduled"
	StatusInProgress         = "InProgress"
	StatusCompleted          = "Completed"
	StatusPartiallyCompleted = "PartiallyCompleted"
	StatusFailed             = "Failed"
	StatusStopping           = "Stopping"
	StatusStopped            = "Stopped"
	StatusExpired            = "Expired"
)

// IsTerminalStatus reports whether status is a terminal Bedrock batch job state.
func IsTerminalStatus(status string) bool {
	switch status {
	case StatusCompleted, StatusPartiallyCompleted, StatusFailed, StatusStopped, StatusExpired:
		return true
	default:
		return false
	}
}

// Checkpoint is the durable local state for one submitted Bedrock Batch job.
// Persisting it before exiting lets a later worker process resume polling,
// download results, clean up staged S3 objects, and settle budget.Ledger.
type Checkpoint struct {
	JobName         string    `json:"job_name"`
	JobARN          string    `json:"job_arn"`
	Model           string    `json:"model"`
	InputURI        string    `json:"input_uri"`
	OutputURI       string    `json:"output_uri"`
	InputBucket     string    `json:"input_bucket"`
	InputKey        string    `json:"input_key"`
	OutputBucket    string    `json:"output_bucket"`
	OutputPrefix    string    `json:"output_prefix"`
	BudgetAttemptID uint64    `json:"budget_attempt_id,omitempty"`
	ReservedNanoUSD int64     `json:"reserved_nano_usd,omitempty"`
	SettledNanoUSD  int64     `json:"settled_nano_usd,omitempty"`
	BudgetResolved  bool      `json:"budget_resolved,omitempty"`
	Status          string    `json:"status"`
	Message         string    `json:"message,omitempty"`
	RecordCount     int       `json:"record_count"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	CleanedUp       bool      `json:"cleaned_up,omitempty"`
}

// NeedsResume reports whether this checkpoint still requires polling,
// settlement, or S3 cleanup.
func (c Checkpoint) NeedsResume() bool {
	if !IsTerminalStatus(c.Status) {
		return true
	}
	if c.BudgetAttemptID != 0 && !c.BudgetResolved {
		return true
	}
	return !c.CleanedUp
}

// CheckpointStore persists Checkpoint JSON files atomically in a directory.
type CheckpointStore struct {
	dir string
}

// NewCheckpointStore creates a durable checkpoint store rooted at dir.
func NewCheckpointStore(dir string) (*CheckpointStore, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("batch/bedrock: state directory is required")
	}
	// #nosec G703 -- operator-configured state directory.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("batch/bedrock: create state dir: %w", err)
	}
	return &CheckpointStore{dir: dir}, nil
}

func (s *CheckpointStore) pathFor(jobARN string) string {
	sum := sha256.Sum256([]byte(jobARN))
	return filepath.Join(s.dir, "job-"+hex.EncodeToString(sum[:12])+".json")
}

// Save atomically persists cp to disk.
func (s *CheckpointStore) Save(cp Checkpoint) error {
	if strings.TrimSpace(cp.JobARN) == "" {
		return errors.New("batch/bedrock: checkpoint missing job_arn")
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("batch/bedrock: marshal checkpoint: %w", err)
	}
	target := s.pathFor(cp.JobARN)
	f, err := os.CreateTemp(s.dir, ".job-*.tmp")
	if err != nil {
		return fmt.Errorf("batch/bedrock: create temp checkpoint: %w", err)
	}
	tmpName := f.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("batch/bedrock: write checkpoint: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("batch/bedrock: sync checkpoint: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("batch/bedrock: close checkpoint: %w", err)
	}
	// #nosec G703 -- target is derived from a fixed-length hex hash inside s.dir.
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("batch/bedrock: rename checkpoint: %w", err)
	}
	return syncdir.Dir(s.dir)
}

// Load reads the checkpoint for jobARN.
func (s *CheckpointStore) Load(jobARN string) (Checkpoint, error) {
	if strings.TrimSpace(jobARN) == "" {
		return Checkpoint{}, errors.New("batch/bedrock: job_arn is required")
	}
	// #nosec G304 G703 -- pathFor hashes jobARN into s.dir.
	raw, err := os.ReadFile(s.pathFor(jobARN))
	if err != nil {
		return Checkpoint{}, err
	}
	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return Checkpoint{}, fmt.Errorf("batch/bedrock: decode checkpoint: %w", err)
	}
	return cp, nil
}

// ListAll returns all persisted checkpoints ordered by CreatedAt ascending.
func (s *CheckpointStore) ListAll() ([]Checkpoint, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("batch/bedrock: read state dir: %w", err)
	}
	var out []Checkpoint
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "job-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		// #nosec G304 G703 -- entry.Name() is a direct child of s.dir.
		raw, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("batch/bedrock: read checkpoint %s: %w", entry.Name(), err)
		}
		var cp Checkpoint
		if err := json.Unmarshal(raw, &cp); err != nil {
			return nil, fmt.Errorf("batch/bedrock: decode checkpoint %s: %w", entry.Name(), err)
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].JobARN < out[j].JobARN
	})
	return out, nil
}

// ListPending returns all checkpoints that still need polling, settlement, or cleanup.
func (s *CheckpointStore) ListPending() ([]Checkpoint, error) {
	all, err := s.ListAll()
	if err != nil {
		return nil, err
	}
	var pending []Checkpoint
	for _, cp := range all {
		if cp.NeedsResume() {
			pending = append(pending, cp)
		}
	}
	return pending, nil
}
