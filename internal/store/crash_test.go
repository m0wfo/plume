package store_test

import (
	"bufio"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

const workerVariable = "PLUME_TEST_WORKER"

func TestMain(m *testing.M) {
	if worker := os.Getenv(workerVariable); worker != "" {
		fmt.Fprintln(os.Stderr, runWorker(worker))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// killDatabaseVariable says where a database is that no other test uses. A killed
// process leaves its transaction open for 30 seconds, and until then DocumentDB
// finishes no new index, which every other test needs to start.
const killDatabaseVariable = "PLUME_TEST_KILL_DATABASE_URI"

// runWorker delivers and changes mail until something fails or it is killed. It
// prints the name and ID of each email once the store says that it is saved.
func runWorker(worker string) error {
	ctx := context.Background()
	prefix, name, _ := strings.Cut(worker, "/")
	backend, _, err := testservers.Dial(ctx, os.Getenv(killDatabaseVariable), prefix)
	if err != nil {
		return err
	}
	st := store.New(backend, 1<<30)
	id, err := st.ByAddress(ctx, alice)
	if err != nil {
		return err
	}
	a, err := st.Open(ctx, id)
	if err != nil {
		return err
	}
	folders, _, err := a.Mailboxes(ctx)
	if err != nil {
		return err
	}
	for i := 0; ; i++ {
		message := fmt.Sprintf("%s.%d", name, i)
		email, err := a.Deliver(ctx, workerDelivery(message))
		if err != nil {
			return err
		}
		fmt.Println(message, email.ID)
		// Save and replace a draft, as a JMAP client does.
		draft, err := a.Add(ctx, store.NewEmail{
			Mailboxes: []store.MailboxID{folders[1].ID, folders[2].ID}, Message: []byte("Subject: draft\r\n\r\n"), Keywords: []store.Keyword{store.Draft},
		})
		if err != nil {
			return err
		}
		if _, err := a.Destroy(ctx, []store.EmailID{draft.ID}); err != nil {
			return err
		}
		// Change it in a way that also changes the counts.
		_, err = a.Update(ctx, []store.EmailUpdate{{ID: email.ID, AddKeywords: []store.Keyword{store.Seen}}})
		if err != nil {
			return err
		}
	}
}

func workerDelivery(message string) store.Delivery {
	return delivery("Message-ID: <"+message+"@x>", "Subject: "+message)
}

// TestKilledProcesses kills processes that write to the same account, wherever
// they happen to be, and checks that the account is still right.
func TestKilledProcesses(t *testing.T) {
	t.Parallel()
	databaseURI := testservers.Variable(t, killDatabaseVariable)
	prefix := testservers.Prefix(t, databaseURI)
	backend := testservers.Connect(t, databaseURI, prefix)
	clock := newClock()
	st, a := openAt(t, backend, 1<<30, clock)
	inbox := mailboxes(t, a)[0].ID
	start := must[store.State](t)(a.State(t.Context()))

	var mu sync.Mutex
	saved := make(map[string]store.EmailID)
	// A process that dies in the middle of a transaction can keep the others waiting
	// for 30 seconds, so there are only a few rounds.
	const rounds, perRound = 2, 3
	run := func(name string, started *sync.WaitGroup, kill <-chan struct{}) error {
		began := sync.OnceFunc(started.Done)
		defer began()
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s/%s", workerVariable, prefix, name))
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() {
			<-kill
			cmd.Process.Kill() // SIGKILL, which gives it no chance to do anything
		}()
		for lines := bufio.NewScanner(out); lines.Scan(); began() {
			message, id, _ := strings.Cut(lines.Text(), " ")
			mu.Lock()
			saved[message] = store.EmailID(id)
			mu.Unlock()
		}
		if err := cmd.Wait(); cmd.ProcessState.Exited() {
			return fmt.Errorf("worker %s stopped by itself: %w", name, err)
		}
		return nil
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		for round := range rounds {
			var started, ended sync.WaitGroup
			kill := make(chan struct{})
			started.Add(perRound)
			for w := range perRound {
				ended.Go(func() {
					if err := run(fmt.Sprintf("%d-%d", round, w), &started, kill); err != nil {
						t.Error(err)
					}
				})
			}
			started.Wait()
			time.Sleep(time.Second + rand.N(100*time.Millisecond))
			close(kill)
			ended.Wait()
		}
	})

	// Follow the changes in the meantime, as a JMAP client would.
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	seen := make(map[store.EmailID]bool)
	follow := func(from store.State) store.State {
		for {
			c := must[store.Changes[store.EmailID]](t)(a.EmailChanges(t.Context(), from, 50))
			for _, id := range slices.Concat(c.Created, c.Updated) {
				seen[id] = true
			}
			if from = c.New; !c.More {
				return from
			}
		}
	}
	state := start
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		state = follow(state)
		time.Sleep(10 * time.Millisecond)
	}

	if len(saved) < rounds*perRound {
		t.Fatalf("only %d emails were saved", len(saved))
	}
	entries := index(t, a, inbox)
	t.Logf("%d emails are confirmed, %d are there", len(saved), len(entries))
	there := make(map[store.EmailID]bool)
	var unread int64
	for i, entry := range entries {
		there[entry.ID] = true
		if entry.UID != store.UID(i+1) {
			t.Fatalf("email %d has UID %d", i, entry.UID)
		}
		if !slices.Contains(entry.Keywords, store.Seen) {
			unread++
		}
		must[string](t)(readRaw(t, a, entry.ID))
		if !seen[entry.ID] {
			t.Errorf("the changes left out %s", entry.ID)
		}
	}
	n := int64(len(entries))
	if c, want := mailboxes(t, a)[0].Counts, (store.MailboxCounts{Emails: n, UnreadEmails: unread, Threads: n, UnreadThreads: unread}); c != want {
		t.Errorf("counts = %+v, want %+v", c, want)
	}

	// Each killed process can leave one draft, which is in both of its folders.
	left, right := index(t, a, mailboxes(t, a)[1].ID), index(t, a, mailboxes(t, a)[2].ID)
	sameEmail := func(a, b store.IndexEntry) bool { return a.ID == b.ID }
	if !slices.EqualFunc(left, right, sameEmail) || len(left) > rounds*perRound {
		t.Errorf("drafts are in one folder: %v\nand in the other: %v", left, right)
	}
	for _, m := range mailboxes(t, a)[1:3] {
		if m.Counts.Emails != int64(len(left)) {
			t.Errorf("counts of %s = %+v, want %d emails", m.Name, m.Counts, len(left))
		}
	}

	// Senders that got no answer send the message again.
	repeats := 0
	for message, id := range saved {
		if !there[id] {
			t.Errorf("%s is lost, although it was confirmed", message)
		}
		if repeats++; repeats <= 10 {
			if again := must[store.Email](t)(a.Deliver(t.Context(), workerDelivery(message))); again.ID != id {
				t.Errorf("%s was stored twice", message)
			}
		}
	}

	// A crash can leave a raw message behind, until the clean-up.
	id := must[store.AccountID](t)(st.ByAddress(t.Context(), alice))
	count := func() (n int) {
		for _, err := range backend.Blobs.List(t.Context(), string(id)+"/") {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		return n
	}
	before := count()
	clock.advance(25 * time.Hour)
	if err := st.CleanUp(t.Context()); err != nil { // the destroyed drafts
		t.Fatal(err)
	}
	before = min(before, count())
	if err := st.DeleteUnusedBlobs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after, want := count(), len(entries)+len(left); after != want {
		t.Errorf("%d raw messages for %d emails", after, want)
	} else {
		t.Logf("the crashes left %d raw messages behind", before-after)
	}
}
