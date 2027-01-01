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
//
// These are changes for JMAP clients, which hear that an email is destroyed when
// all of its placements are marked \Deleted. If a mark is cleared, the email is
// created again, possibly without having been destroyed.
func (a *Account) EmailChanges(ctx context.Context, since State, limit int) (Changes[EmailID], error) {
	return changes(ctx, a, since, limit, func() ([]change[EmailID], error) {
		records, err := a.db.EmailsChangedAfter(ctx, since.ModSeq, limit+1)
		return emailChanges(records), err
	})
}

// MailboxChanges does the same for mailboxes.
func (a *Account) MailboxChanges(ctx context.Context, since State, limit int) (Changes[MailboxID], error) {
	return changes(ctx, a, since, limit, func() ([]change[MailboxID], error) {
		records, err := a.db.Mailboxes(ctx)
		var list []change[MailboxID]
		for _, r := range records {
			if r.Changed > since.ModSeq {
				c := change[MailboxID]{id: r.ID, created: r.Created, appeared: r.Created, changed: r.Changed, countsOnly: r.PropsChanged <= since.ModSeq}
				if !r.DestroyedAt.IsZero() {
					c.gone = r.Changed
				}
				list = append(list, c)
			}
		}
		slices.SortFunc(list, func(a, b change[MailboxID]) int { return cmp.Compare(a.changed, b.changed) })
		return list, err
	})
}

// base returns where the list of changes that leads to the next states began. An
// email from before since, but after base, may be new to the client: if it has
// changed again in the meantime, the earlier part of the list left it out.
func (s State) base() ModSeq {
	if s.Base != 0 {
		return s.Base
	}
	return s.ModSeq
}

// ThreadChanges does the same for threads. A thread changes when it gets or loses
// an email. The limit counts the changes to emails that it looks at.
func (a *Account) ThreadChanges(ctx context.Context, since State, limit int) (Changes[ThreadID], error) {
	var records []EmailRecord
	emails, err := changes(ctx, a, since, limit, func() ([]change[EmailID], error) {
		var err error
		records, err = a.db.EmailsChangedAfter(ctx, since.ModSeq, limit+1)
		return emailChanges(records), err
	})
	if err != nil {
		return Changes[ThreadID]{}, err
	}
	list := emailChanges(records[:min(len(records), limit)])

	base := since.base()
	var ids []ThreadID
	// existed has the threads that were there at the beginning, and heard those that
	// the client may have heard of since.
	existed, heard, lives := make(map[ThreadID]bool), make(map[ThreadID]bool), make(map[ThreadID]bool)
	for i, c := range list {
		thread := records[i].Thread
		if (c.gone > base || c.gone == 0 && c.appeared > base) && !slices.Contains(ids, thread) {
			ids = append(ids, thread)
		}
		if c.gone > base {
			existed[thread] = existed[thread] || c.created <= base
			heard[thread] = heard[thread] || c.created <= since.ModSeq
		}
	}
	rest, err := a.db.EmailsInThreads(ctx, ids)
	if err != nil {
		return Changes[ThreadID]{}, err
	}
	for i, c := range emailChanges(rest) {
		if c.gone != 0 {
			continue
		}
		thread := rest[i].Thread
		lives[thread] = true
		if c.appeared <= base {
			existed[thread] = true
		}
	}
	result := Changes[ThreadID]{New: emails.New, More: emails.More}
	for _, id := range ids {
		switch {
		case lives[id] && existed[id]:
			result.Updated = append(result.Updated, id)
		case lives[id]:
			result.Created = append(result.Created, id)
		case heard[id]:
			result.Destroyed = append(result.Destroyed, id)
		}
	}
	return result, nil
}

// ChangedEmails returns the threads of all emails that changed since a state, by
// email, including those that are gone. It returns ErrStateTooOld if it no longer knows
// them, or if there are more than limit.
func (a *Account) ChangedEmails(ctx context.Context, since State, limit int) (map[EmailID]ThreadID, error) {
	threads := make(map[EmailID]ThreadID)
	result, err := changes(ctx, a, since, limit, func() ([]change[EmailID], error) {
		records, err := a.db.EmailsChangedAfter(ctx, since.ModSeq, limit+1)
		for _, r := range records {
			threads[r.ID] = r.Thread
		}
		return emailChanges(records), err
	})
	if err == nil && result.More {
		err = ErrStateTooOld
	}
	return threads, err
}

func emailChanges(records []EmailRecord) []change[EmailID] {
	list := make([]change[EmailID], len(records))
	for i, r := range records {
		list[i] = change[EmailID]{id: r.ID, created: r.Created, appeared: max(r.Created, r.Toggled), changed: r.Changed}
		if len(r.Shown()) == 0 {
			list[i].gone = cmp.Or(r.Toggled, r.Changed)
		}
	}
	return list
}

type change[ID ~string] struct {
	id      ID
	created ModSeq
	// appeared is when clients could last begin to see it, and gone when they no
	// longer could, or 0.
	appeared, gone ModSeq
	changed        ModSeq
	countsOnly     bool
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

	base := since.base()
	result := Changes[ID]{New: before.state()}
	if len(list) > limit {
		list = list[:limit]
		result.More = true
		result.New.ModSeq, result.New.Base = list[limit-1].changed, base
	}
	for _, c := range list {
		switch {
		case c.gone != 0 && (c.gone <= base || c.created > since.ModSeq): // the client doesn't know it
		case c.gone == 0 && c.appeared > base:
			result.Created = append(result.Created, c.id)
		case c.gone != 0:
			result.Destroyed = append(result.Destroyed, c.id)
		default:
			result.CountsOnly = c.countsOnly && (result.CountsOnly || len(result.Updated) == 0)
			result.Updated = append(result.Updated, c.id)
		}
	}
	return result, nil
}
