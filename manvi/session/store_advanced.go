package session

import (
	"database/sql"
	"errors"
	"fmt"
)

// Advanced reports whether the stored session has moved on from what this Store
// last loaded or saved, which is how a second process's turns are noticed, and
// returns the last event sequence this Store knew. A session this Store has
// never read or written has not advanced; one that has since been removed has,
// so that loading it says why.
func (s *Store) Advanced(id string) (sinceSeq int, advanced bool, err error) {
	s.mu.Lock()
	known, sinceSeq := s.knownGen[id], s.knownLastSeq[id]
	s.mu.Unlock()
	if known == 0 {
		return 0, false, nil
	}
	db, err := s.openDB(false)
	if err != nil {
		return sinceSeq, false, err
	}
	var generation int
	switch err := db.QueryRow(`SELECT generation FROM sessions WHERE id = ?`, id).Scan(&generation); {
	case errors.Is(err, sql.ErrNoRows):
		return sinceSeq, true, nil
	case err != nil:
		return sinceSeq, false, fmt.Errorf("session: reading the generation of %s: %w", id, err)
	}
	return sinceSeq, generation != known, nil
}
