package store_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/store/mongodb"
	"github.com/m0wfo/plume/internal/store/s3"
)

// servers returns where the servers for the tests are. The tests run in memory,
// and also on real servers if these are set. Each test uses databases of its own
// and deletes them. The README says how to start the servers.
//
// Tests have to call it themselves. If the variables were read before the tests
// start, Go would reuse old results after they change.
func servers() (databaseURI, bucket, endpoint string) {
	return os.Getenv("PLUME_TEST_DATABASE_URI"), os.Getenv("PLUME_TEST_S3_BUCKET"), os.Getenv("PLUME_TEST_S3_ENDPOINT")
}

func eachBackend(t *testing.T, test func(t *testing.T, backend store.Backend)) {
	t.Parallel()
	t.Run("memory", func(t *testing.T) { test(t, memory.New()) })
	t.Run("servers", func(t *testing.T) { test(t, connect(t, newPrefix(t))) })
}

func isMemory(backend store.Backend) bool {
	return reflect.TypeOf(backend.Blobs) == reflect.TypeOf(memory.New().Blobs)
}

// newPrefix returns a prefix for the databases of one test, and deletes them when
// it ends. It skips the test if there are no servers.
func newPrefix(t *testing.T) string {
	t.Helper()
	databaseURI, bucket, _ := servers()
	if databaseURI == "" || bucket == "" {
		t.Skip("PLUME_TEST_DATABASE_URI and PLUME_TEST_S3_BUCKET are not set")
	}
	prefix := fmt.Sprintf("plumetest%d", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.Background()
		client, err := mongo.Connect(options.Client().ApplyURI(databaseURI))
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Disconnect(ctx)
		names, err := client.ListDatabaseNames(ctx, bson.D{})
		for _, name := range names {
			if name == prefix || strings.HasPrefix(name, prefix+"_") {
				err = errors.Join(err, client.Database(name).Drop(ctx))
			}
		}
		if err != nil {
			t.Error("can't delete the databases:", err)
		}
	})
	return prefix
}

func connect(t *testing.T, prefix string) store.Backend {
	t.Helper()
	backend, stop, err := dial(t.Context(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return backend
}

func dial(ctx context.Context, prefix string) (store.Backend, func(), error) {
	databaseURI, bucketName, endpoint := servers()
	bucket, err := s3.Open(ctx, bucketName, endpoint)
	if err != nil {
		return store.Backend{}, nil, err
	}
	db, err := mongodb.Connect(ctx, databaseURI, prefix)
	if err != nil {
		return store.Backend{}, nil, err
	}
	backend := store.Backend{Directory: db.Directory(), Meta: db.Meta(), Blobs: bucket}
	return backend, func() { db.Close(context.Background()) }, nil
}

// clock is a clock that runs only when told to.
type clock struct{ time time.Time }

func newClock() *clock { return &clock{time.Now().UTC().Truncate(time.Millisecond)} }

func (c *clock) now() time.Time          { return c.time }
func (c *clock) advance(d time.Duration) { c.time = c.time.Add(d) }

func TestBlobs(t *testing.T) { eachBackend(t, testBlobs) }

func testBlobs(t *testing.T, backend store.Backend) {
	ctx, blobs := t.Context(), backend.Blobs
	prefix := fmt.Sprintf("test%d/", time.Now().UnixNano())
	for _, key := range []string{"a", "b", "empty"} {
		text := "0123456789"
		if key == "empty" {
			text = ""
		}
		if err := blobs.Put(ctx, prefix+key, strings.NewReader(text), int64(len(text))); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { blobs.Delete(context.Background(), prefix+key) })
	}
	if err := blobs.Put(ctx, prefix+"short", strings.NewReader("123"), 4); err == nil {
		t.Error("saved a blob with a wrong size")
	}

	for _, tt := range []struct {
		key            string
		offset, length int64
		want           string
	}{
		{"a", 0, -1, "0123456789"}, {"a", 3, -1, "3456789"}, {"a", 3, 2, "34"}, {"a", 0, 1, "0"}, {"a", 3, 0, ""}, {"empty", 0, -1, ""},
	} {
		r, err := blobs.Get(ctx, prefix+tt.key, tt.offset, tt.length)
		if err != nil {
			t.Errorf("%+v: %v", tt, err)
			continue
		}
		got, err := io.ReadAll(r)
		r.Close()
		if string(got) != tt.want || err != nil {
			t.Errorf("%+v: got %q, %v", tt, got, err)
		}
	}

	list := func() (keys []string) {
		for info, err := range blobs.List(ctx, prefix) {
			if err != nil {
				t.Fatal(err)
			}
			if age := time.Since(info.ModifiedAt); age.Abs() > time.Minute {
				t.Errorf("%s is %v old", info.Key, age)
			}
			keys = append(keys, strings.TrimPrefix(info.Key, prefix))
		}
		slices.Sort(keys)
		return keys
	}
	if got := list(); !slices.Equal(got, []string{"a", "b", "empty"}) {
		t.Errorf("listed %v", got)
	}
	for range 2 { // the second time, it is gone already
		if err := blobs.Delete(ctx, prefix+"a"); err != nil {
			t.Error(err)
		}
	}
	if _, err := blobs.Get(ctx, prefix+"a", 0, -1); err == nil {
		t.Error("read a deleted blob")
	}
	if got := list(); !slices.Equal(got, []string{"b", "empty"}) {
		t.Errorf("listed %v", got)
	}
}

// TestRecords checks that nothing about an email gets lost on the way to the
// backend and back.
func TestRecords(t *testing.T) { eachBackend(t, testRecords) }

func testRecords(t *testing.T, backend store.Backend) {
	_, a := open(t, backend, 100<<20)
	check := func(headers ...string) store.Email {
		t.Helper()
		sent := deliver(t, a, headers...)
		stored, _, err := a.Emails(t.Context(), []store.EmailID{sent.ID})
		if err != nil || len(stored) != 1 {
			t.Fatal(stored, err)
		}
		if !stored[0].Envelope.SentAt.Equal(sent.Envelope.SentAt) ||
			stored[0].Envelope.SentAt.Format(time.RFC3339) != sent.Envelope.SentAt.Format(time.RFC3339) {
			t.Errorf("sent at %v, stored %v", sent.Envelope.SentAt, stored[0].Envelope.SentAt)
		}
		got := stored[0]
		got.Envelope.SentAt = sent.Envelope.SentAt // has another *time.Location
		if !reflect.DeepEqual(got, sent) {
			t.Errorf("stored %+v, want %+v", got, sent)
		}
		return sent
	}
	full := check("From: Bob <bob@example.org>", "Sender: s@x", "Reply-To: r@x", "To: a@x, =?utf-8?q?Zo=C3=AB?= <z@x>", "Cc: c@x", "Bcc: d@x",
		"Date: Thu, 31 Dec 2026 23:30:00 +0530", "Subject: Hello", "Message-ID: <1@x>", "In-Reply-To: <0@x>", "References: <0@x> <00@x>")
	if len(full.Envelope.To) != 2 || len(full.Envelope.References) != 2 || full.Envelope.SentAt.Day() != 31 {
		t.Errorf("envelope = %+v", full.Envelope)
	}
	check()
	check("Subject: not \xff UTF-8 and \x00 zero", "From: \"\xfe\" <b\xfd@x>", "Message-ID: <\xfc@x>")
	check("Subject: $set.a", "Date: Mon, 1 Jan 0001 00:00:00 +0000")

	// A huge header must not make a message impossible to deliver.
	huge := check("Subject: "+strings.Repeat("long ", 100_000), "To: "+strings.Repeat("a@x, ", 100_000)+"b@x")
	if !huge.Envelope.TooLarge {
		t.Error("a huge envelope was stored")
	}
	if _, err := update(t, a, store.EmailUpdate{ID: full.ID, AddKeywords: []store.Keyword{"$seen", "a.b", "$x"}}); err != nil {
		t.Error(err)
	}
	if got, _, _ := a.Emails(t.Context(), []store.EmailID{full.ID}); !slices.Equal(got[0].Keywords, []store.Keyword{"$seen", "$x", "a.b"}) {
		t.Errorf("keywords = %v", got[0].Keywords)
	}
}

func TestSetUsers(t *testing.T) { eachBackend(t, testSetUsers) }

func testSetUsers(t *testing.T, backend store.Backend) {
	ctx := t.Context()
	st := store.New(backend, 1<<20)
	login := func(sub string) store.Login { return store.Login{Issuer: "https://id", Subject: sub} }
	set := func(users ...store.User) {
		t.Helper()
		if err := st.SetUsers(ctx, users); err != nil {
			t.Fatal(err)
		}
	}
	find := func(address string, want error) store.AccountID {
		t.Helper()
		id, err := st.ByAddress(ctx, address)
		wantErr(t, err, want)
		return id
	}

	set(store.User{Address: "a@x"}, store.User{Address: "b@x"})
	a := find("a@x", nil)
	must[store.AccountID](t)(st.SignIn(ctx, "a@x", login("a"), "a@x"))

	// Removing a user keeps the account, but nobody can use it.
	set(store.User{Address: "b@x"})
	find("a@x", store.ErrDisabled)
	_, err := st.SignIn(ctx, "a@x", login("a"), "a@x")
	wantErr(t, err, store.ErrDisabled)
	set(store.User{Address: "a@x"}, store.User{Address: "b@x"})
	if find("a@x", nil) != a {
		t.Error("a user who came back has another account")
	}

	// A known login keeps its account when the address changes, and somebody else can
	// get the old address, whatever the order.
	set(store.User{Address: "a@x"}, store.User{Address: "new@x", Login: login("a")})
	if find("new@x", nil) != a {
		t.Error("a user with a new address has another account")
	}
	if other := find("a@x", nil); other == a {
		t.Error("the old address still leads to the same account")
	}
	find("b@x", store.ErrDisabled)

	// Someone else's address can't be taken.
	wantErr(t, st.SetUsers(ctx, []store.User{{Address: "a@x", Login: login("a")}}), store.ErrConflict)
	if find("new@x", nil) != a {
		t.Error("a refused change had an effect")
	}
}

func TestUnusedBlobs(t *testing.T) { eachBackend(t, testUnusedBlobs) }

func testUnusedBlobs(t *testing.T, backend store.Backend) {
	ctx := t.Context()
	clock := newClock()
	meta := &failingMeta{MetaStore: backend.Meta}
	backend.Meta = meta
	st, a := openAt(t, backend, 1<<20, clock)
	kept := deliver(t, a, "Subject: 1")
	gone := deliver(t, a, "Subject: 2")
	must[store.Email](t)(update(t, a, store.EmailUpdate{ID: gone.ID, RemoveFrom: []store.MailboxID{gone.Placements[0].Mailbox}}))
	meta.fail = true
	_, err := a.Deliver(ctx, delivery("Subject: 3"))
	wantErr(t, err, errBroken)
	meta.fail = false

	count := func() (n int) {
		id := must[store.AccountID](t)(st.ByAddress(ctx, alice))
		for _, err := range backend.Blobs.List(ctx, string(id)+"/") {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		return n
	}
	clock.advance(23 * time.Hour)
	if err := st.DeleteUnusedBlobs(ctx); err != nil || count() != 3 {
		t.Errorf("%d blobs, %v, want all 3, because the delivery may still be going on", count(), err)
	}
	clock.advance(2 * time.Hour)
	if err := st.DeleteUnusedBlobs(ctx); err != nil || count() != 2 {
		t.Errorf("%d blobs, %v, want 2", count(), err)
	}
	for _, email := range []store.Email{kept, gone} {
		must[string](t)(readRaw(t, a, email.ID))
	}
	if err := cmp.Or(st.CleanUp(ctx), st.CleanUp(ctx)); err != nil || count() != 1 {
		t.Errorf("%d blobs, %v, want 1", count(), err)
	}
}

// Processes that share a backend can start at the same moment.
func TestStartTogether(t *testing.T) { eachBackend(t, testStartTogether) }

func testStartTogether(t *testing.T, backend store.Backend) {
	users := []store.User{{Address: "a@x"}, {Address: "b@x", Login: store.Login{Issuer: "https://id", Subject: "b"}}}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := store.New(backend, 1<<20).SetUsers(t.Context(), users); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	entries, err := backend.Directory.List(t.Context())
	if err != nil || len(entries) != 2 {
		t.Errorf("accounts = %+v, %v", entries, err)
	}
	st := store.New(backend, 1<<20)
	for _, u := range users {
		id := must[store.AccountID](t)(st.ByAddress(t.Context(), u.Address))
		if list := mailboxes(t, must[*store.Account](t)(st.Open(t.Context(), id))); len(list) != 1 {
			t.Errorf("%s has mailboxes %+v", u.Address, list)
		}
	}
}
