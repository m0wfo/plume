package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// keepRaw is how long the raw message of a destroyed email stays readable.
	keepRaw = 24 * time.Hour
	// keepMarkers is how long clients can learn that something was destroyed.
	keepMarkers = 30 * 24 * time.Hour
	// blobBatch is how many blobs to look up at once.
	blobBatch = 500
)

// CleanUp deletes what is left of emails and mailboxes that were destroyed long
// enough ago. Call it now and then. If one account fails, it does the others.
func (s *Store) CleanUp(ctx context.Context) error {
	return s.forAll(ctx, (*Account).cleanUp)
}

// DeleteUnusedBlobs deletes the raw messages that a crash has left without an
// email. It looks at every blob, so call it less often than CleanUp.
func (s *Store) DeleteUnusedBlobs(ctx context.Context) error {
	return s.forAll(ctx, (*Account).deleteUnusedBlobs)
}

func (s *Store) forAll(ctx context.Context, do func(*Account, context.Context) error) error {
	entries, err := s.backend.Directory.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		account, err := s.Open(ctx, entry.ID)
		if err == nil {
			err = do(account, ctx)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", entry.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (a *Account) cleanUp(ctx context.Context) error {
	now := a.now()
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

func (a *Account) deleteUnusedBlobs(ctx context.Context) error {
	// A newer blob may belong to a delivery that is still going on.
	before := a.now().Add(-keepRaw)
	prefix := a.blobKey("")
	var batch []BlobID
	deleteUnused := func() error {
		emails, err := a.db.EmailsByBlob(ctx, batch)
		if err != nil {
			return err
		}
		used := make(map[BlobID]bool)
		for _, email := range emails {
			used[email.Blob] = true
		}
		for _, id := range batch {
			if !used[id] {
				if err := a.blobs.Delete(ctx, a.blobKey(id)); err != nil {
					return err
				}
			}
		}
		batch = batch[:0]
		return nil
	}
	for blob, err := range a.blobs.List(ctx, prefix) {
		if err != nil {
			return err
		}
		if !blob.ModifiedAt.Before(before) {
			continue
		}
		batch = append(batch, BlobID(strings.TrimPrefix(blob.Key, prefix)))
		if len(batch) == blobBatch {
			if err := deleteUnused(); err != nil {
				return err
			}
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return deleteUnused()
}

// forget records that a change can no longer be told to clients.
func (t *txn) forget(change ModSeq) {
	t.account.ChangesFloor = max(t.account.ChangesFloor, change)
}
