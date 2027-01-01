package imapd

import (
	"cmp"
	"errors"
	"io"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/m0wfo/plume/internal/store"
)

func (s *session) Copy(numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	return s.copy(numSet, dest, false)
}

func (s *session) Move(w *imapserver.MoveWriter, numSet imap.NumSet, dest string) error {
	if s.readOnly {
		return errReadOnly
	}
	data, err := s.copy(numSet, dest, true)
	if err != nil || data == nil {
		return err
	}
	// The library calls Poll next, which tells the client what has left the folder.
	return w.WriteCopyData(data)
}

// copy files messages in another folder too, or moves them there. If the folder
// has a message already, it keeps its UID there. The result is nil if there was
// nothing to copy.
func (s *session) copy(numSet imap.NumSet, dest string, move bool) (*imap.CopyData, error) {
	to, err := s.target(dest)
	if err != nil {
		return nil, err
	}
	if to.ID == s.mailbox {
		// It would be the same message. A client that then deletes the "original"
		// would lose it.
		return nil, errSameFolder
	}
	indexes := s.resolve(numSet)
	updates := make([]store.EmailUpdate, len(indexes))
	for j, i := range indexes {
		updates[j] = store.EmailUpdate{
			ID:       s.view[i].ID,
			IfPlaced: s.placement(i),
			AddTo:    []store.MailboxID{to.ID},
			// If the message is there already, but about to be expunged, keep it.
			SetDeleted: map[store.MailboxID]bool{to.ID: false},
		}
		if move {
			updates[j].RemoveFrom = []store.MailboxID{s.mailbox}
		}
	}
	results, err := s.account.Update(s.ctx, updates)
	if err := firstError(results, err); errors.Is(err, store.ErrNoMailbox) {
		return nil, errTryCreate // deleted just now
	} else if err != nil {
		return nil, imapError(err)
	}

	data := &imap.CopyData{UIDValidity: to.UIDValidity}
	for j, result := range results {
		if result.Err != nil {
			continue // gone from this folder, which the next Poll says
		}
		for _, p := range result.Email.Placements {
			if p.Mailbox == to.ID {
				data.SourceUIDs = appendUID(data.SourceUIDs, s.view[indexes[j]].UID)
				data.DestUIDs = appendUID(data.DestUIDs, p.UID)
			}
		}
	}
	if len(data.SourceUIDs) == 0 {
		return nil, nil
	}
	return data, nil
}

// appendUID adds a UID at the end of a set. The client pairs up the two sets of a
// COPYUID response by position, so they must not be sorted, as AddNum does.
func appendUID(set imap.UIDSet, uid store.UID) imap.UIDSet {
	if last := len(set) - 1; last >= 0 && set[last].Stop+1 == imap.UID(uid) {
		set[last].Stop++
		return set
	}
	return append(set, imap.UIDRange{Start: imap.UID(uid), Stop: imap.UID(uid)})
}

// firstError returns the first error of an update that isn't about a message that
// is gone.
func firstError(results []store.Result, err error) error {
	for _, result := range results {
		if !errors.Is(result.Err, store.ErrNoEmail) {
			err = cmp.Or(err, result.Err)
		}
	}
	return err
}

func (s *session) Append(path string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	to, err := s.target(path)
	if err != nil {
		return nil, err
	}
	if r.Size() > int64(s.maxMessageBytes) {
		// The library could refuse it before the client sends it, but then it also
		// closes the connection.
		return nil, errTooBig
	}
	message, err := io.ReadAll(r)
	if err == nil && int64(len(message)) != r.Size() {
		err = io.ErrUnexpectedEOF // the library doesn't notice if the connection breaks
	}
	if err != nil {
		return nil, err
	}
	keywords, deleted := storeFlags(options.Flags)
	email, err := s.account.Add(s.ctx, store.NewEmail{
		Mailboxes:  []store.MailboxID{to.ID},
		Message:    message,
		ReceivedAt: options.Time,
		Keywords:   keywords,
		Deleted:    deleted,
	})
	if errors.Is(err, store.ErrNoMailbox) {
		return nil, errTryCreate // deleted just now
	} else if err != nil {
		return nil, imapError(err)
	}
	return &imap.AppendData{UID: imap.UID(email.Placements[0].UID), UIDValidity: to.UIDValidity}, nil
}

// placement returns where the client knows the message at an index in the view to
// be.
func (s *session) placement(i int) store.Placement {
	return store.Placement{Mailbox: s.mailbox, UID: s.view[i].UID}
}
