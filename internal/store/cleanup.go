package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	// keepRaw is how long the raw message of a destroyed email stays readable.
	keepRaw = 24 * time.Hour
	// keepMarkers is how long clients can learn that something was destroyed.
	keepMarkers = 30 * 24 * time.Hour
)

// CleanUp deletes what is left of emails and mailboxes that were destroyed long
// enough ago. Call it now and then. If one account fails, it does the others.
func (s *Store) CleanUp(ctx context.Context) error {
	ids, err := s.backend.Directory.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		account, err := s.Open(ctx, id)
		if err == nil {
			err = account.cleanUp(ctx, time.Now())
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (a *Account) cleanUp(ctx context.Context, now time.Time) error {
	emails, err := a.db.EmailsDestroyedBefore(ctx, now.Add(-keepRaw))
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(emails, updateBatch) {
		// Delete the blobs first. If this stops halfway, the next run does it again.
		// A destroyed email never comes back, so nothing can need them.
		for _, email := range batch {
			if email.Blob != "" {
				if err := a.blobs.Delete(ctx, a.blobKey(email.Blob)); err != nil {
					return err
				}
			}
		}
		err := a.write(ctx, func(t *txn) error {
			for _, email := range batch {
				if email.DestroyedAt.Before(now.Add(-keepMarkers)) {
					t.forget(email.Changed)
					if err := t.tx.DeleteEmail(ctx, email.ID); err != nil {
						return err
					}
				} else if email.Blob != "" {
					// Clients can't see this, so it doesn't count as a change.
					email.Blob = ""
					if err := t.tx.PutEmail(ctx, email); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	return a.write(ctx, func(t *txn) error {
		for _, m := range t.mailboxes {
			if !m.DestroyedAt.IsZero() && m.DestroyedAt.Before(now.Add(-keepMarkers)) {
				t.forget(m.Changed)
				if err := t.tx.DeleteMailbox(ctx, m.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// forget records that a change can no longer be told to clients.
func (t *txn) forget(change ModSeq) {
	t.account.ChangesFloor = max(t.account.ChangesFloor, change)
}
