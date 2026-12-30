package store

import (
	"cmp"
	"context"
	"slices"
)

// Changes says what happened to one kind of object since a state. An object may
// be listed although the client has already seen the change.
type Changes[ID ~string] struct {
	Created, Updated, Destroyed []ID
	// CountsOnly means that only the UIDNext and Counts of the updated mailboxes
	// changed.
	CountsOnly bool
	// New is the state that the changes lead to. If More is set, ask again from
	// there.
	New  State
	More bool
}

// EmailChanges returns up to limit changes to emails since a state. The limit
// must be at least 1. It returns ErrStateTooOld if it no longer knows all of the
// changes.
func (a *Account) EmailChanges(ctx context.Context, since State, limit int) (Changes[EmailID], error) {
	return changes(ctx, a, since, limit, func() ([]change[EmailID], error) {
		records, err := a.db.EmailsChangedAfter(ctx, since.ModSeq, limit+1)
		list := make([]change[EmailID], len(records))
		for i, r := range records {
			list[i] = change[EmailID]{r.ID, r.Created, r.Changed, !r.DestroyedAt.IsZero(), false}
		}
		return list, err
	})
}

// MailboxChanges does the same for mailboxes.
func (a *Account) MailboxChanges(ctx context.Context, since State, limit int) (Changes[MailboxID], error) {
	return changes(ctx, a, since, limit, func() ([]change[MailboxID], error) {
		records, err := a.db.Mailboxes(ctx)
		var list []change[MailboxID]
		for _, r := range records {
			if r.Changed > since.ModSeq {
				countsOnly := r.PropsChanged <= since.ModSeq
				list = append(list, change[MailboxID]{r.ID, r.Created, r.Changed, !r.DestroyedAt.IsZero(), countsOnly})
			}
		}
		slices.SortFunc(list, func(a, b change[MailboxID]) int { return cmp.Compare(a.changed, b.changed) })
		return list, err
	})
}

type change[ID ~string] struct {
	id               ID
	created, changed ModSeq
	destroyed        bool
	countsOnly       bool
}

// changes sorts out what load returns: the objects that changed after since, in
// order, and more than limit of them if there are more.
func changes[ID ~string](ctx context.Context, a *Account, since State, limit int, load func() ([]change[ID], error)) (Changes[ID], error) {
	before, err := a.db.Account(ctx)
	if err != nil {
		return Changes[ID]{}, err
	}
	list, err := load()
	if err != nil {
		return Changes[ID]{}, err
	}
	// Read the floor last, in case some changes were forgotten in the meantime.
	after, err := a.db.Account(ctx)
	if err != nil {
		return Changes[ID]{}, err
	}
	if since.History != after.History || since.ModSeq < after.ChangesFloor || since.ModSeq > after.ModSeq {
		return Changes[ID]{}, ErrStateTooOld
	}

	result := Changes[ID]{New: before.state()}
	if len(list) > limit {
		list = list[:limit]
		result.More = true
		result.New.ModSeq = list[limit-1].changed
	}
	for _, c := range list {
		isNew := c.created > since.ModSeq
		switch {
		case isNew && c.destroyed: // the client never knew it
		case isNew:
			result.Created = append(result.Created, c.id)
		case c.destroyed:
			result.Destroyed = append(result.Destroyed, c.id)
		default:
			result.CountsOnly = c.countsOnly && (result.CountsOnly || len(result.Updated) == 0)
			result.Updated = append(result.Updated, c.id)
		}
	}
	return result, nil
}
