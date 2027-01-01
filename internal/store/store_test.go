package store_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

const alice = "alice@example.com"

func open(t *testing.T, backend store.Backend, quota int64) (*store.Store, *store.Account) {
	t.Helper()
	return openAt(t, backend, quota, newClock())
}

func openAt(t *testing.T, backend store.Backend, quota int64, clock *clock) (*store.Store, *store.Account) {
	t.Helper()
	st := store.New(backend, quota)
	st.SetClock(clock.now)
	id, err := st.AddAccount(t.Context(), alice, store.Login{})
	if err != nil {
		t.Fatal(err)
	}
	account, err := st.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st, account
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("got error %v, want %v", err, want)
	}
}

func deliver(t *testing.T, a *store.Account, headers ...string) store.Email {
	t.Helper()
	return must[store.Email](t)(a.Deliver(t.Context(), delivery(headers...)))
}

func delivery(headers ...string) store.Delivery {
	return store.Delivery{
		Sender:  "bob@example.org",
		Trace:   []byte("Received: now\r\n"),
		Message: []byte(strings.Join(headers, "\r\n") + "\r\n\r\nHi\r\n"),
	}
}

func mailboxes(t *testing.T, a *store.Account) []store.Mailbox {
	t.Helper()
	list, _, err := a.Mailboxes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func index(t *testing.T, a *store.Account, id store.MailboxID) []store.IndexEntry {
	t.Helper()
	entries, _, err := a.Index(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func update(t *testing.T, a *store.Account, u store.EmailUpdate) (store.Email, error) {
	t.Helper()
	results, err := a.Update(t.Context(), []store.EmailUpdate{u})
	if err != nil {
		t.Fatal(err)
	}
	return results[0].Email, results[0].Err
}

func readRaw(t *testing.T, a *store.Account, id store.EmailID) (string, error) {
	t.Helper()
	r, err := a.Raw(t.Context(), id)
	if err != nil {
		return "", err
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	return string(raw), err
}

func TestDeliver(t *testing.T) { testservers.Each(t, testDeliver) }

func testDeliver(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	email := deliver(t, a, "Subject: Hello", "From: Bob <bob@example.org>", "Message-ID: <1@x>")
	inbox := mailboxes(t, a)[0]

	if inbox.Role != store.Inbox || inbox.Counts != (store.MailboxCounts{Emails: 1, UnreadEmails: 1, Threads: 1, UnreadThreads: 1}) {
		t.Errorf("INBOX = %+v", inbox)
	}
	if email.Envelope.Subject != "Hello" || email.Envelope.From[0] != (store.Address{Name: "Bob", Email: "bob@example.org"}) {
		t.Errorf("envelope = %+v", email.Envelope)
	}
	if want := []store.Placement{{Mailbox: inbox.ID, UID: 1}}; !slices.Equal(email.Placements, want) || inbox.UIDNext != 2 {
		t.Errorf("placements = %v, next UID %d", email.Placements, inbox.UIDNext)
	}
	raw := must[string](t)(readRaw(t, a, email.ID))
	if !strings.HasPrefix(raw, "Received: now\r\nSubject: Hello\r\n") || int64(len(raw)) != email.Size {
		t.Errorf("raw = %q, size %d", raw, email.Size)
	}
	if !regexp.MustCompile(`^m0[0-9a-hjkmnp-tv-z]{25}$`).MatchString(string(email.ID)) {
		t.Errorf("ID = %s", email.ID)
	}
	stored, _, err := a.Emails(t.Context(), []store.EmailID{"m0", email.ID})
	if err != nil || len(stored) != 1 || stored[0].Changed != email.Changed || stored[0].Created != email.Created {
		t.Errorf("stored %+v, %v, want %+v", stored, err, email)
	}
}

func TestRepeatedDelivery(t *testing.T) { testservers.Each(t, testRepeatedDelivery) }

func testRepeatedDelivery(t *testing.T, backend store.Backend) {
	clock := newClock()
	_, a := openAt(t, backend, 1<<20, clock)
	first := deliver(t, a, "Message-ID: <1@x>")
	if again := deliver(t, a, "Message-ID: <1@x>"); again.ID != first.ID {
		t.Error("a repeat was stored again")
	}
	inbox := first.Placements[0].Mailbox
	if _, err := update(t, a, store.EmailUpdate{ID: first.ID, RemoveFrom: []store.MailboxID{inbox}}); err != nil {
		t.Fatal(err)
	}
	clock.advance(7*24*time.Hour - time.Millisecond)
	deliver(t, a, "Message-ID: <1@x>")
	if n := len(index(t, a, inbox)); n != 0 {
		t.Error("a repeat brought back a destroyed email")
	}
	clock.advance(time.Millisecond)
	deliver(t, a, "Message-ID: <1@x>")
	deliver(t, a, "Subject: Backup failed")
	deliver(t, a, "Subject: Backup failed")
	if n := len(index(t, a, inbox)); n != 3 {
		t.Errorf("got %d emails, want 3", n)
	}
}

func TestQuota(t *testing.T) { testservers.Each(t, testQuota) }

func testQuota(t *testing.T, backend store.Backend) {
	size := int64(len(delivery("Subject: 1").Message) + len(delivery().Trace))
	_, a := open(t, backend, 2*size)
	first := deliver(t, a, "Subject: 1")
	deliver(t, a, "Subject: 2")
	_, err := a.Deliver(t.Context(), delivery("Subject: 3"))
	wantErr(t, err, store.ErrAccountFull)
	if _, err := update(t, a, store.EmailUpdate{ID: first.ID, RemoveFrom: []store.MailboxID{first.Placements[0].Mailbox}}); err != nil {
		t.Fatal(err)
	}
	deliver(t, a, "Subject: 3")
}

func TestThreads(t *testing.T) { testservers.Each(t, testThreads) }

func testThreads(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	lunch := deliver(t, a, "Message-ID: <1@x>", "Subject: Lunch")
	other := deliver(t, a, "Message-ID: <2@x>", "Subject: Lunch")
	if lunch.Thread == other.Thread {
		t.Error("the subject alone made a thread")
	}
	for name, tt := range map[string]struct {
		headers []string
		want    store.ThreadID
	}{
		"reply":         {[]string{"Message-ID: <3@x>", "In-Reply-To: <1@x>", "Subject: RE: Re[2]:  lunch"}, lunch.Thread},
		"references":    {[]string{"Message-ID: <4@x>", "References: <0@x>\r\n <2@x>", "Subject: Fwd: Lunch"}, other.Thread},
		"oldest of two": {[]string{"References: <2@x> <1@x>", "Subject: Lunch"}, lunch.Thread},
	} {
		if email := deliver(t, a, tt.headers...); email.Thread != tt.want {
			t.Errorf("%s: thread %s, want %s", name, email.Thread, tt.want)
		}
	}
	if email := deliver(t, a, "In-Reply-To: <1@x>", "Subject: Dinner"); email.Thread == lunch.Thread {
		t.Error("a new subject did not start a new thread")
	}
}

func TestAddMessageID(t *testing.T) { testservers.Each(t, testAddMessageID) }

func testAddMessageID(t *testing.T, backend store.Backend) {
	ctx := t.Context()
	_, a := open(t, backend, 1<<20)
	var references strings.Builder
	for i := range 200 { // more than are kept
		fmt.Fprintf(&references, " <r%d@x>", i)
	}
	sent := deliver(t, a, "Message-ID: <own@x>", "References:"+references.String(), "Subject: Lunch")
	before := must[store.State](t)(a.State(ctx))
	for range 2 {
		if !must[bool](t)(a.AddMessageID(ctx, "own@x", "seen@x")) {
			t.Error("the email wasn't found")
		}
	}
	if must[bool](t)(a.AddMessageID(ctx, "r199@x", "other@x")) {
		t.Error("an email that only refers to a message was taken for it")
	}
	if after := must[store.State](t)(a.State(ctx)); after != before {
		t.Errorf("state = %v, want %v, because clients can't see a difference", after, before)
	}
	for _, id := range []string{"seen@x", "own@x"} {
		if reply := deliver(t, a, "In-Reply-To: <"+id+">", "Subject: Re: Lunch", "X: "+id); reply.Thread != sent.Thread {
			t.Errorf("a reply to %s is in another thread", id)
		}
	}
}

func TestUpdate(t *testing.T) { testservers.Each(t, testUpdate) }

func testUpdate(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	email := deliver(t, a, "Subject: 1")
	inbox := email.Placements[0].Mailbox
	work := must[store.Mailbox](t)(a.CreateMailbox(t.Context(), store.NewMailbox{Name: "Work"}))

	email = must[store.Email](t)(update(t, a, store.EmailUpdate{ID: email.ID, AddKeywords: []store.Keyword{"$Seen", "b", "B"}, AddTo: []store.MailboxID{work.ID}}))
	if !slices.Equal(email.Keywords, []store.Keyword{"$seen", "b"}) || len(email.Placements) != 2 {
		t.Errorf("email = %+v", email)
	}
	before := must[store.State](t)(a.State(t.Context()))
	same := must[store.Email](t)(update(t, a, store.EmailUpdate{ID: email.ID, AddKeywords: []store.Keyword{"b"}, AddTo: []store.MailboxID{work.ID}}))
	if after := must[store.State](t)(a.State(t.Context())); after != before || same.Changed != email.Changed {
		t.Errorf("an update that changed nothing led from %v to %v", before, after)
	}

	// Refused updates change nothing.
	_, err := update(t, a, store.EmailUpdate{ID: email.ID, IfUnchangedSince: email.Changed - 1, AddKeywords: []store.Keyword{"c"}})
	wantErr(t, err, store.ErrChanged)
	_, err = update(t, a, store.EmailUpdate{ID: email.ID, AddKeywords: []store.Keyword{"c"}, AddTo: []store.MailboxID{work.ID, "f0"}})
	wantErr(t, err, store.ErrNoMailbox)
	_, err = update(t, a, store.EmailUpdate{ID: "m0"})
	wantErr(t, err, store.ErrNoEmail)
	_, err = update(t, a, store.EmailUpdate{ID: email.ID, IfPlaced: store.Placement{Mailbox: inbox, UID: 9}, RemoveFrom: []store.MailboxID{inbox}})
	wantErr(t, err, store.ErrNoEmail)
	if after := must[store.State](t)(a.State(t.Context())); after != before {
		t.Error("a refused update changed something")
	}

	// \Deleted belongs to one mailbox, and Expunge respects a change of mind.
	email = must[store.Email](t)(update(t, a, store.EmailUpdate{ID: email.ID, SetDeleted: map[store.MailboxID]bool{inbox: true}}))
	if err := a.Expunge(t.Context(), work.ID, []store.EmailID{email.ID, "m0"}); err != nil {
		t.Fatal(err)
	}
	if len(index(t, a, inbox)) != 1 || len(index(t, a, work.ID)) != 1 {
		t.Error("Expunge removed an email that is not marked there")
	}
	if err := a.Expunge(t.Context(), inbox, []store.EmailID{email.ID}); err != nil {
		t.Fatal(err)
	}
	if len(index(t, a, inbox)) != 0 || len(index(t, a, work.ID)) != 1 {
		t.Error("Expunge must remove the email from INBOX only")
	}
}

func TestAdd(t *testing.T) { testservers.Each(t, testAdd) }

func testAdd(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 100)
	ctx := t.Context()
	work := must[store.Mailbox](t)(a.CreateMailbox(ctx, store.NewMailbox{Name: "Work"}))
	message := "Message-ID: <1@x>\nSubject: Hello\n\nHi\n"
	add := store.NewEmail{
		Mailboxes:  []store.MailboxID{work.ID},
		Message:    []byte(message),
		ReceivedAt: time.Date(2020, 2, 3, 4, 5, 6, 7, time.FixedZone("", 3600)),
		Keywords:   []store.Keyword{"$Seen", "b", "B"},
		Deleted:    true,
	}
	first := must[store.Email](t)(a.Add(ctx, add))
	if want := []store.Placement{{Mailbox: work.ID, UID: 1, Deleted: true}}; !slices.Equal(first.Placements, want) {
		t.Errorf("placements = %v", first.Placements)
	}
	if !slices.Equal(first.Keywords, []store.Keyword{"$seen", "b"}) || first.Envelope.Subject != "Hello" ||
		!first.ReceivedAt.Equal(time.Date(2020, 2, 3, 3, 5, 6, 0, time.UTC)) {
		t.Errorf("email = %+v", first)
	}
	if raw := must[string](t)(readRaw(t, a, first.ID)); raw != message {
		t.Errorf("message was changed: %q", raw)
	}
	stored, _, err := a.Emails(ctx, []store.EmailID{first.ID})
	if err != nil || !reflect.DeepEqual(stored[0].Placements, first.Placements) || stored[0].Changed != first.Changed {
		t.Errorf("stored %+v, %v, want %+v", stored, err, first)
	}

	// Unlike a delivery, the same message can be added twice.
	second := must[store.Email](t)(a.Add(ctx, add))
	if second.ID == first.ID || second.Thread != first.Thread || second.Placements[0].UID != 2 {
		t.Errorf("second = %+v", second)
	}
	_, err = a.Add(ctx, add)
	wantErr(t, err, store.ErrAccountFull)
	add.Mailboxes = []store.MailboxID{"f0"}
	_, err = a.Add(ctx, add)
	wantErr(t, err, store.ErrNoMailbox)
	if n := len(index(t, a, work.ID)); n != 2 {
		t.Errorf("%d emails, want 2", n)
	}
}

// TestPagesOfChanges checks that a client hears of a new email that changes again
// while the client reads the changes page by page.
func TestPagesOfChanges(t *testing.T) { testservers.Each(t, testPagesOfChanges) }

func testPagesOfChanges(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	start := must[store.State](t)(a.State(t.Context()))
	first, second := deliver(t, a, "Subject: 1"), deliver(t, a, "Subject: 2")
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: first.ID, AddKeywords: []store.Keyword{store.Seen}}))

	page := must[store.Changes[store.EmailID]](t)(a.EmailChanges(t.Context(), start, 1))
	if !page.More || !slices.Equal(page.Created, []store.EmailID{second.ID}) {
		t.Errorf("first page = %+v", page)
	}
	page = must[store.Changes[store.EmailID]](t)(a.EmailChanges(t.Context(), page.New, 1))
	if page.More || !slices.Equal(page.Created, []store.EmailID{first.ID}) {
		t.Errorf("second page = %+v", page)
	}
	if want := must[store.State](t)(a.State(t.Context())); page.New != want {
		t.Errorf("the pages lead to %+v, want %+v", page.New, want)
	}
}

func TestDestroy(t *testing.T) { testservers.Each(t, testDestroy) }

func testDestroy(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	inbox, drafts := mailboxes(t, a)[0], mailboxes(t, a)[1]
	email := must[store.Email](t)(a.Add(t.Context(), store.NewEmail{
		Mailboxes: []store.MailboxID{inbox.ID, drafts.ID}, Message: []byte("Subject: x\r\n\r\n<b>Hi</b>"),
	}))
	if len(email.Placements) != 2 || email.Content.Preview != "<b>Hi</b>" {
		t.Errorf("email = %+v", email)
	}
	_, err := update(t, a, store.EmailUpdate{ID: email.ID, RemoveFrom: []store.MailboxID{inbox.ID, drafts.ID}, HideDeleted: true})
	wantErr(t, err, store.ErrLastMailbox)
	_, err = update(t, a, store.EmailUpdate{ID: email.ID, SetMailboxes: &[]store.MailboxID{"f0"}})
	wantErr(t, err, store.ErrNoMailbox)

	list, _, err := a.List(t.Context(), drafts.ID)
	if err != nil || len(list) != 1 || list[0].ID != email.ID || list[0].Thread != email.Thread || list[0].Content.Parser == 0 {
		t.Errorf("list = %+v, %v", list, err)
	}
	missing, err := a.Destroy(t.Context(), []store.EmailID{"m0", email.ID})
	if err != nil || !slices.Equal(missing, []store.EmailID{"m0"}) {
		t.Errorf("missing = %v, %v", missing, err)
	}
	if list, _, err := a.List(t.Context(), ""); err != nil || len(list) != 0 {
		t.Errorf("list = %+v, %v", list, err)
	}
	for _, m := range mailboxes(t, a) {
		if m.Counts != (store.MailboxCounts{}) {
			t.Errorf("counts of %s = %+v", m.Name, m.Counts)
		}
	}
}

// TestHidden checks that JMAP clients don't see emails that are marked \Deleted.
func TestHidden(t *testing.T) { testservers.Each(t, testHidden) }

func testHidden(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	ctx := t.Context()
	first, second := deliver(t, a, "Message-ID: <1@x>"), deliver(t, a, "References: <1@x>")
	inbox := first.Placements[0].Mailbox
	work := must[store.Mailbox](t)(a.CreateMailbox(ctx, store.NewMailbox{Name: "Work"})).ID
	mark := func(id store.EmailID, in store.MailboxID, deleted bool) {
		t.Helper()
		must[store.Email](t)(update(t, a, store.EmailUpdate{ID: id, SetDeleted: map[store.MailboxID]bool{in: deleted}}))
	}
	check := func(since store.State, want store.Changes[store.EmailID], wantThreads store.Changes[store.ThreadID]) {
		t.Helper()
		emails := must[store.Changes[store.EmailID]](t)(a.EmailChanges(ctx, since, 10))
		want.New = emails.New
		if !reflect.DeepEqual(emails, want) {
			t.Errorf("email changes = %+v, want %+v", emails, want)
		}
		threads := must[store.Changes[store.ThreadID]](t)(a.ThreadChanges(ctx, since, 10))
		wantThreads.New = threads.New
		if !reflect.DeepEqual(threads, wantThreads) {
			t.Errorf("thread changes = %+v, want %+v", threads, wantThreads)
		}
	}
	type (
		emails  = store.Changes[store.EmailID]
		threads = store.Changes[store.ThreadID]
	)
	firstID, secondID, thread := []store.EmailID{first.ID}, []store.EmailID{second.ID}, []store.ThreadID{first.Thread}

	start := must[store.State](t)(a.State(ctx))
	mark(first.ID, inbox, true)
	check(start, emails{Destroyed: firstID}, threads{Updated: thread})
	if c := mailboxes(t, a)[0].Counts; c != (store.MailboxCounts{Emails: 1, UnreadEmails: 1, Threads: 1, UnreadThreads: 1, Deleted: 1}) {
		t.Errorf("counts = %+v", c)
	}
	if list, _, err := a.Threads(ctx, thread); err != nil || !slices.Equal(list[first.Thread], secondID) {
		t.Errorf("threads = %v, %v", list, err)
	}
	hidden := must[store.State](t)(a.State(ctx))

	// For a JMAP client, it can't be changed or destroyed. What others do to it is
	// no change.
	_, err := update(t, a, store.EmailUpdate{ID: first.ID, HideDeleted: true, AddTo: []store.MailboxID{work}})
	wantErr(t, err, store.ErrNoEmail)
	if missing, err := a.Destroy(ctx, firstID); err != nil || len(missing) != 1 {
		t.Errorf("missing = %v, %v", missing, err)
	}
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: first.ID, AddKeywords: []store.Keyword{"x"}}))
	check(hidden, emails{}, threads{})
	check(start, emails{Destroyed: firstID}, threads{Updated: thread})

	mark(first.ID, inbox, false)
	check(hidden, emails{Created: firstID}, threads{Updated: thread})
	mark(first.ID, inbox, true)
	mark(second.ID, inbox, true)
	check(start, emails{Destroyed: []store.EmailID{first.ID, second.ID}}, threads{Destroyed: thread})
	check(hidden, emails{Destroyed: []store.EmailID{first.ID, second.ID}}, threads{Destroyed: thread})
	gone := must[store.State](t)(a.State(ctx))
	if err := a.Expunge(ctx, inbox, firstID); err != nil {
		t.Fatal(err)
	}
	check(gone, emails{}, threads{})

	// An email stays as long as it isn't marked in one of its mailboxes.
	mark(second.ID, inbox, false)
	check(gone, emails{Created: secondID}, threads{Created: thread})
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: second.ID, AddTo: []store.MailboxID{work}}))
	before := must[store.State](t)(a.State(ctx))
	mark(second.ID, inbox, true)
	check(before, emails{Updated: secondID}, threads{})
	_, err = update(t, a, store.EmailUpdate{ID: second.ID, HideDeleted: true, RemoveFrom: []store.MailboxID{work}})
	wantErr(t, err, store.ErrLastMailbox)
	moved := must[store.Email](t)(update(t, a, store.EmailUpdate{
		ID: second.ID, HideDeleted: true, RemoveFrom: []store.MailboxID{work}, AddTo: []store.MailboxID{inbox},
	}))
	if want := []store.Placement{{Mailbox: inbox, UID: 2}}; !slices.Equal(moved.Placements, want) {
		t.Errorf("placements = %v, want %v", moved.Placements, want)
	}

	// A mailbox that looks empty can be destroyed.
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: second.ID, AddTo: []store.MailboxID{work}, SetDeleted: map[store.MailboxID]bool{work: true}}))
	wantErr(t, a.DestroyMailbox(ctx, work, false), nil)
	if stored, _, err := a.Emails(ctx, secondID); err != nil || len(stored) != 1 || len(stored[0].Placements) != 1 {
		t.Errorf("stored = %+v, %v", stored, err)
	}
}

func TestUpload(t *testing.T) { testservers.Each(t, testUpload) }

func testUpload(t *testing.T, backend store.Backend) {
	st, a := open(t, backend, 1<<20)
	id := must[store.BlobID](t)(a.Upload(t.Context(), []byte("data")))
	r := must[io.ReadCloser](t)(a.Blob(t.Context(), id))
	defer r.Close()
	if data, err := io.ReadAll(r); err != nil || string(data) != "data" {
		t.Errorf("data = %q, %v", data, err)
	}

	other := must[store.AccountID](t)(st.AddAccount(t.Context(), "bob@example.com", store.Login{}))
	b := must[*store.Account](t)(st.Open(t.Context(), other))
	mine := must[store.AccountID](t)(st.ByAddress(t.Context(), alice))
	for _, blob := range []store.BlobID{id, "", "b0", store.BlobID("../" + string(mine) + "/" + string(id))} {
		_, err := b.Blob(t.Context(), blob)
		wantErr(t, err, store.ErrNoBlob)
	}
}

func TestMailboxRules(t *testing.T) { testservers.Each(t, testMailboxRules) }

func testMailboxRules(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	ctx := t.Context()
	inbox := mailboxes(t, a)[0]
	create := func(name string, parent store.MailboxID) (store.Mailbox, error) {
		return a.CreateMailbox(ctx, store.NewMailbox{Name: name, ParentID: parent})
	}
	work := must[store.Mailbox](t)(create("Work", ""))
	invoices := must[store.Mailbox](t)(create("Invoices", work.ID))
	must[store.Mailbox](t)(create("Work", work.ID))
	must[store.Mailbox](t)(create("Inbox", work.ID))
	if work.UIDValidity <= inbox.UIDValidity || invoices.UIDValidity <= work.UIDValidity {
		t.Error("UIDVALIDITY does not go up")
	}
	for _, tt := range []struct {
		name   string
		parent store.MailboxID
		want   error
	}{
		{"Work", "", store.ErrMailboxExists},
		{"inbox", "", store.ErrMailboxExists},
		{"", "", store.ErrMailboxName},
		{"a/b", "", store.ErrMailboxName},
		{"a\nb", "", store.ErrMailboxName},
		{"\xff", "", store.ErrMailboxName},
		{"x", "f0", store.ErrMailboxParent},
	} {
		_, err := create(tt.name, tt.parent)
		wantErr(t, err, tt.want)
	}

	name := "Jobs"
	renamed := must[store.Mailbox](t)(a.UpdateMailbox(ctx, work.ID, store.MailboxUpdate{Name: &name}))
	if renamed.Name != name || renamed.UIDValidity != work.UIDValidity {
		t.Errorf("renamed to %+v", renamed)
	}
	_, err := a.UpdateMailbox(ctx, work.ID, store.MailboxUpdate{ParentID: &invoices.ID})
	wantErr(t, err, store.ErrMailboxParent)
	_, err = a.UpdateMailbox(ctx, inbox.ID, store.MailboxUpdate{Name: &name})
	wantErr(t, err, store.ErrMailboxInbox)

	wantErr(t, a.DestroyMailbox(ctx, inbox.ID, true), store.ErrMailboxInbox)
	wantErr(t, a.DestroyMailbox(ctx, work.ID, true), store.ErrMailboxChildren)
	email := deliver(t, a, "Subject: 1")
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: email.ID, AddTo: []store.MailboxID{invoices.ID}}))
	wantErr(t, a.DestroyMailbox(ctx, invoices.ID, false), store.ErrMailboxEmails)
	wantErr(t, a.DestroyMailbox(ctx, invoices.ID, true), nil)
	if len(index(t, a, inbox.ID)) != 1 {
		t.Error("the email was destroyed, although it is also in INBOX")
	}
	again := must[store.Mailbox](t)(create("Invoices", work.ID))
	if again.UIDValidity <= invoices.UIDValidity {
		t.Error("a new mailbox with an old name has an old UIDVALIDITY")
	}
}

func TestCleanUp(t *testing.T) { testservers.Each(t, testCleanUp) }

func testCleanUp(t *testing.T, backend store.Backend) {
	clock := newClock()
	st, a := openAt(t, backend, 1<<20, clock)
	start := must[store.State](t)(a.State(t.Context()))
	kept := deliver(t, a, "Subject: 1")
	known := must[store.State](t)(a.State(t.Context()))
	gone := deliver(t, a, "Subject: 2")
	inbox := gone.Placements[0].Mailbox
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: gone.ID, RemoveFrom: []store.MailboxID{inbox}}))
	latest := must[store.State](t)(a.State(t.Context()))
	cleanUp := func() {
		t.Helper()
		if err := st.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	clock.advance(24 * time.Hour)
	cleanUp()
	must[string](t)(readRaw(t, a, gone.ID))
	clock.advance(time.Millisecond)
	cleanUp()
	_, err := readRaw(t, a, gone.ID)
	wantErr(t, err, store.ErrNoEmail)
	must[store.Changes[store.EmailID]](t)(a.EmailChanges(t.Context(), start, 10))

	clock.advance(29 * 24 * time.Hour)
	cleanUp()
	_, err = a.EmailChanges(t.Context(), known, 10)
	wantErr(t, err, store.ErrStateTooOld)
	must[store.Changes[store.EmailID]](t)(a.EmailChanges(t.Context(), latest, 10))
	must[string](t)(readRaw(t, a, kept.ID))

	latest.History = "other"
	_, err = a.EmailChanges(t.Context(), latest, 10)
	wantErr(t, err, store.ErrStateTooOld)
}

func TestSignIn(t *testing.T) { testservers.Each(t, testSignIn) }

func testSignIn(t *testing.T, backend store.Backend) {
	st := store.New(backend, 1<<20)
	ctx := t.Context()
	login := func(sub string) store.Login { return store.Login{Issuer: "https://id", Subject: sub} }
	a := must[store.AccountID](t)(st.AddAccount(ctx, "A@x", store.Login{}))
	b := must[store.AccountID](t)(st.AddAccount(ctx, "b@x", login("b")))
	if again := must[store.AccountID](t)(st.AddAccount(ctx, "a@x", store.Login{})); again != a {
		t.Error("adding an account again made another one")
	}
	_, err := st.AddAccount(ctx, "a@x", login("b"))
	wantErr(t, err, store.ErrConflict)

	for _, tt := range []struct {
		address, sub, email string
		want                store.AccountID
		err                 error
	}{
		{"a@x", "a", "", "", store.ErrNotOwner},
		{"a@x", "", "a@x", "", store.ErrNotOwner},
		{"a@x", "b", "a@x", "", store.ErrConflict},
		{"a@x", "a", "A@X", a, nil},
		{"a@x", "a", "new@x", a, nil},
		{"a@x", "a2", "a@x", "", store.ErrNotOwner},
		{"b@x", "b2", "b@x", "", store.ErrNotOwner},
		{"B@x", "b", "", b, nil},
		{"c@x", "c", "c@x", "", store.ErrNoAccount},
	} {
		id, err := st.SignIn(ctx, tt.address, login(tt.sub), tt.email)
		if !errors.Is(err, tt.err) || err == nil && id != tt.want {
			t.Errorf("%+v: got %s, %v", tt, id, err)
		}
	}
}

// failingMeta makes transactions fail at the very end.
type failingMeta struct {
	store.MetaStore
	fail bool
}

type failingDB struct {
	store.MetaDB
	meta *failingMeta
}

var errBroken = errors.New("broken")

func (f *failingMeta) Open(ctx context.Context, id store.AccountID) (store.MetaDB, error) {
	db, err := f.MetaStore.Open(ctx, id)
	return failingDB{db, f}, err
}

func (db failingDB) Update(ctx context.Context, fn func(store.MetaTx) error) error {
	return db.MetaDB.Update(ctx, func(tx store.MetaTx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if db.meta.fail {
			return errBroken
		}
		return nil
	})
}

func TestFailedWriteChangesNothing(t *testing.T) { testservers.Each(t, testFailedWriteChangesNothing) }

func testFailedWriteChangesNothing(t *testing.T, backend store.Backend) {
	meta := &failingMeta{MetaStore: backend.Meta}
	backend.Meta = meta
	_, a := open(t, backend, 1<<20)
	email := deliver(t, a, "Message-ID: <1@x>")
	inbox := email.Placements[0].Mailbox
	before := snapshot(t, a)
	changed, stop := a.Watch()
	defer stop()

	meta.fail = true
	_, err := a.Deliver(t.Context(), delivery("Message-ID: <2@x>", "References: <1@x>"))
	wantErr(t, err, errBroken)
	results, err := a.Update(t.Context(), []store.EmailUpdate{{ID: email.ID, RemoveFrom: []store.MailboxID{inbox}}})
	wantErr(t, err, errBroken)
	wantErr(t, results[0].Err, errBroken)
	if after := snapshot(t, a); after != before {
		t.Errorf("got %s, want %s", after, before)
	}
	select {
	case <-changed:
		t.Error("watchers were told about a change")
	default:
	}

	meta.fail = false
	deliver(t, a, "Message-ID: <2@x>", "References: <1@x>")
	<-changed
	if c := mailboxes(t, a)[0].Counts; c.Emails != 2 || c.Threads != 1 {
		t.Errorf("counts = %+v", c)
	}
}

// snapshot describes everything in an account.
func snapshot(t *testing.T, a *store.Account) string {
	t.Helper()
	var b strings.Builder
	list, state, err := a.Mailboxes(t.Context())
	fmt.Fprint(&b, state, err)
	for _, m := range list {
		fmt.Fprintf(&b, "\n%+v %+v", m, index(t, a, m.ID))
	}
	return b.String()
}

func TestConcurrentWriters(t *testing.T) { testservers.Each(t, testConcurrentWriters) }

func testConcurrentWriters(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 1<<20)
	inbox := mailboxes(t, a)[0].ID
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 25 {
				email, err := a.Deliver(t.Context(), delivery("Subject: x"))
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := a.Update(t.Context(), []store.EmailUpdate{{ID: email.ID, AddKeywords: []store.Keyword{store.Seen}}}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for range 100 {
			index(t, a, inbox)
		}
	})
	wg.Wait()
	for i, entry := range index(t, a, inbox) {
		if entry.UID != store.UID(i+1) {
			t.Fatalf("entry %d has UID %d", i, entry.UID)
		}
	}
	if c := mailboxes(t, a)[0].Counts; c != (store.MailboxCounts{Emails: 100, Threads: 100}) {
		t.Errorf("counts = %+v", c)
	}
}

// TestRandomChanges makes random changes, and checks after each one that the
// counts are right, that UIDs only go up, and that a client that follows the
// changes ends up with the same mail.
func TestRandomChanges(t *testing.T) { testservers.Each(t, testRandomChanges) }

func testRandomChanges(t *testing.T, backend store.Backend) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))
	ctx := t.Context()
	_, a := open(t, backend, 1<<30)

	state := must[store.State](t)(a.State(ctx))
	knownEmails := make(map[store.EmailID]store.Email)
	knownMailboxes := make(map[store.MailboxID]store.Mailbox)
	knownThreads := make(map[store.ThreadID][]store.EmailID)
	for _, m := range mailboxes(t, a) {
		knownMailboxes[m.ID] = m
	}
	lastUID := make(map[store.MailboxID]store.UID)
	uidOwner := make(map[string]store.EmailID)
	pick := func() store.MailboxID {
		list := mailboxes(t, a)
		return list[rng.IntN(len(list))].ID
	}

	steps := 1500
	if !isMemory(backend) {
		steps = 200 // each one takes many round trips
	}
	for step := range steps {
		var ids []store.EmailID
		for _, entry := range index(t, a, pick()) {
			if rng.IntN(4) == 0 {
				ids = append(ids, entry.ID)
			}
		}
		switch n := rng.IntN(25); {
		case n >= 22:
			in := pick()
			for _, id := range ids {
				if _, err := update(t, a, store.EmailUpdate{ID: id, SetDeleted: map[store.MailboxID]bool{in: n > 22}}); err != nil {
					t.Fatal(err)
				}
			}
		case n == 20:
			if _, err := a.Destroy(ctx, ids); err != nil {
				t.Fatal(err)
			}
		case n == 21:
			set := []store.MailboxID{pick()}
			for _, id := range ids {
				if email, err := update(t, a, store.EmailUpdate{ID: id, SetMailboxes: &set}); err != nil || len(email.Placements) != 1 {
					t.Fatal(email, err)
				}
			}
		case n == 0:
			email, err := a.Add(ctx, store.NewEmail{Mailboxes: []store.MailboxID{pick()}, Message: []byte("Subject: x\r\n\r\n"), Keywords: []store.Keyword{store.Draft}})
			if err != nil || len(email.Placements) != 1 {
				t.Fatal(email, err)
			}
		case n < 8:
			deliver(t, a, fmt.Sprintf("Message-ID: <%d@x>", step), fmt.Sprintf("References: <%d@x>", rng.IntN(step+1)))
		case n < 10:
			_, err := a.CreateMailbox(ctx, store.NewMailbox{Name: fmt.Sprint(rng.IntN(6))})
			if err != nil && !errors.Is(err, store.ErrMailboxExists) {
				t.Fatal(err)
			}
		case n == 10:
			if err := a.DestroyMailbox(ctx, pick(), true); err != nil && !errors.Is(err, store.ErrMailboxInbox) {
				t.Fatal(err)
			}
		default:
			keywords := []store.Keyword{store.Seen, store.Draft, "x"}
			updates := make([]store.EmailUpdate, len(ids))
			for i, id := range ids {
				updates[i].ID = id
				switch rng.IntN(4) {
				case 0:
					updates[i].AddKeywords = keywords[rng.IntN(3):]
				case 1:
					updates[i].RemoveKeywords = keywords[rng.IntN(3):]
				case 2:
					updates[i].AddTo = []store.MailboxID{pick()}
				case 3:
					updates[i].RemoveFrom = []store.MailboxID{pick()}
				}
			}
			if _, err := a.Update(ctx, updates); err != nil {
				t.Fatal(err)
			}
		}

		// Follow the changes, a few at a time.
		target := must[store.State](t)(a.State(ctx))
		for from := state; ; {
			c := must[store.Changes[store.EmailID]](t)(a.EmailChanges(ctx, from, 3))
			for _, id := range c.Updated {
				if _, ok := knownEmails[id]; !ok {
					t.Fatalf("step %d: %s is listed as updated, but the client never heard of it", step, id)
				}
			}
			emails, _, err := a.Emails(ctx, slices.Concat(c.Created, c.Updated))
			if err != nil {
				t.Fatal(err)
			}
			for _, email := range emails {
				knownEmails[email.ID] = email
			}
			for _, id := range c.Destroyed {
				delete(knownEmails, id)
			}
			if from = c.New; !c.More {
				if from != target {
					t.Fatalf("changes led to %v, want %v", from, target)
				}
				break
			}
		}
		for from := state; ; {
			c := must[store.Changes[store.ThreadID]](t)(a.ThreadChanges(ctx, from, 3))
			for _, id := range c.Updated {
				if _, ok := knownThreads[id]; !ok {
					t.Fatalf("step %d: %s is listed as updated, but the client never heard of it", step, id)
				}
			}
			threads, _, err := a.Threads(ctx, slices.Concat(c.Created, c.Updated))
			if err != nil {
				t.Fatal(err)
			}
			maps.Copy(knownThreads, threads)
			for _, id := range c.Destroyed {
				delete(knownThreads, id)
			}
			if from = c.New; !c.More {
				break
			}
		}
		inThreads := 0
		for _, emails := range knownThreads {
			inThreads += len(emails)
		}
		shown, _, err := a.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		shown = slices.DeleteFunc(shown, func(e store.Email) bool { return len(e.Shown()) == 0 })
		if len(shown) != len(knownEmails) {
			t.Fatalf("step %d: the client has %d emails, want %d", step, len(knownEmails), len(shown))
		}
		for id, email := range knownEmails {
			if !slices.Contains(knownThreads[email.Thread], id) {
				t.Fatalf("step %d: the client's thread %s lacks %s", step, email.Thread, id)
			}
		}
		if inThreads != len(knownEmails) {
			t.Fatalf("step %d: %d emails in threads, want %d", step, inThreads, len(knownEmails))
		}
		c := must[store.Changes[store.MailboxID]](t)(a.MailboxChanges(ctx, state, 100))
		current := make(map[store.MailboxID]store.Mailbox)
		for _, m := range mailboxes(t, a) {
			current[m.ID] = m
			if slices.Contains(c.Created, m.ID) || slices.Contains(c.Updated, m.ID) {
				knownMailboxes[m.ID] = m
			}
		}
		for _, id := range c.Destroyed {
			delete(knownMailboxes, id)
		}
		if !maps.Equal(knownMailboxes, current) {
			t.Fatalf("step %d: a client has mailboxes %v, want %v", step, knownMailboxes, current)
		}
		state = target

		// Compare each mailbox with what the client worked out.
		placements := 0
		for id, m := range current {
			var want store.MailboxCounts
			threads, unread := make(map[store.ThreadID]bool), make(map[store.ThreadID]bool)
			for _, entry := range index(t, a, id) {
				key := fmt.Sprint(id, entry.UID)
				if owner := cmp.Or(uidOwner[key], entry.ID); owner != entry.ID {
					t.Fatalf("step %d: UID %d was used twice", step, entry.UID)
				} else if uidOwner[key] == "" && entry.UID <= lastUID[id] {
					t.Fatalf("step %d: UID %d came after %d", step, entry.UID, lastUID[id])
				}
				uidOwner[key] = entry.ID
				if entry.Deleted {
					want.Deleted++
					continue
				}

				email, ok := knownEmails[entry.ID]
				if !ok || email.Changed != entry.Changed || !slices.Equal(email.Keywords, entry.Keywords) {
					t.Fatalf("step %d: the client has %+v, want %+v", step, email, entry)
				}
				placements++
				want.Emails++
				threads[email.Thread] = true
				if !slices.Contains(email.Keywords, store.Seen) && !slices.Contains(email.Keywords, store.Draft) {
					want.UnreadEmails++
					unread[email.Thread] = true
				}
			}
			lastUID[id] = m.UIDNext - 1
			want.Threads, want.UnreadThreads = int64(len(threads)), int64(len(unread))
			if m.Counts != want {
				t.Fatalf("step %d: counts of %s are %+v, want %+v", step, m.Name, m.Counts, want)
			}
		}
		for _, email := range knownEmails {
			placements -= len(email.Shown())
			if len(email.Shown()) == 0 {
				t.Fatalf("step %d: %s is in no mailbox", step, email.ID)
			}
		}
		if placements != 0 {
			t.Fatalf("step %d: emails and mailboxes disagree", step)
		}
	}
	if len(knownEmails) == 0 {
		t.Error("no emails were left to check")
	}
}
