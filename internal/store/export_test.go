package store

import "time"

// SetClock replaces the clock. Call it before opening any account.
func (s *Store) SetClock(now func() time.Time) { s.now = now }
