package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/testservers"
)

// The tests in this file run plume as a process of its own, as in production, and
// use it only over SMTP and IMAP.

const (
	runVariable = "PLUME_TEST_RUN"
	testUser    = "alice@example.com"
	appPassword = "app-password"
)

// TestMain makes the test binary act as plume if a test started it for that.
func TestMain(m *testing.M) {
	if os.Getenv(runVariable) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// plume is a running plume process.
type plume struct {
	cmd                *exec.Cmd
	smtpAddr, imapAddr string
}

var startedLine = regexp.MustCompile(`msg="plume started" smtp=(\S+) imap=(\S+)`)

// provider returns the URL of an identity provider that knows one app password.
// All tests share it, because an account belongs to a user of one provider.
var provider = sync.OnceValue(func() string {
	var url string
	url = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{"issuer": url, "introspection_endpoint": url + "/introspect"}
		if r.URL.Path == "/introspect" {
			answer = map[string]any{
				"active": r.FormValue("token") == appPassword, "iss": url, "aud": "plume", "sub": "alice",
				"scope": "urn:ietf:params:oauth:scope:mail", "email": testUser, "email_verified": true,
			}
		}
		json.NewEncoder(w).Encode(answer)
	})).URL
	return url
})

// startPlume starts plume with one user. Without storage, it keeps mail in memory.
func startPlume(t *testing.T, storage ...string) *plume {
	t.Helper()
	config := filepath.Join(t.TempDir(), "plume.yaml")
	text := fmt.Sprintf("oidc: {issuer: %q, client_id: plume}\nusers: [{email: %s}]\n", provider(), testUser)
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "--config="+config, "--smtp-addr=127.0.0.1:0", "--imap-addr=127.0.0.1:0")
	cmd.Env = append(os.Environ(), runVariable+"=1", clientSecretVariable+"=secret")
	cmd.Env = append(cmd.Env, storage...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	started, ended := make(chan []string, 1), make(chan struct{})
	go func() {
		defer close(ended)
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			fmt.Fprintln(&log, lines.Text())
			if match := startedLine.FindStringSubmatch(lines.Text()); match != nil {
				started <- match
			}
		}
	}()
	p := &plume{cmd: cmd}
	t.Cleanup(func() {
		p.kill()
		<-ended
		if t.Failed() {
			t.Logf("plume's log:\n%s", log.String())
		}
	})
	select {
	case match := <-started:
		p.smtpAddr, p.imapAddr = match[1], match[2]
	case <-ended:
		t.Fatal("plume stopped")
	case <-time.After(time.Minute):
		t.Fatal("plume did not start")
	}
	return p
}

// kill gives plume no chance to do anything.
func (p *plume) kill() {
	p.cmd.Process.Kill()
	p.cmd.Wait()
}

// send delivers a message, whose Message-ID is made from its subject.
func (p *plume) send(subject string) error {
	c, err := smtp.Dial(p.smtpAddr)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SendMail("bob@example.org", []string{testUser}, strings.NewReader(
		"From: bob@example.org\r\nMessage-ID: <"+subject+"@example.org>\r\nSubject: "+subject+"\r\n\r\nHi\r\n"))
}

func (p *plume) login(t *testing.T) *imapclient.Client {
	t.Helper()
	c, err := imapclient.DialInsecure(p.imapAddr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Login(testUser, appPassword).Wait(); err != nil {
		t.Fatal(err)
	}
	return c
}

// read returns the UIDVALIDITY of a folder and everything in it.
func (p *plume) read(t *testing.T, folder string) (uint32, []*imapclient.FetchMessageBuffer) {
	t.Helper()
	c := p.login(t)
	data, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if data.NumMessages == 0 {
		return data.UIDValidity, nil
	}
	msgs, err := c.Fetch(imap.SeqSet{{Start: 1}}, &imap.FetchOptions{
		UID: true, Flags: true, Envelope: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	return data.UIDValidity, msgs
}

// onServers returns the settings to keep mail in a database and the bucket.
func onServers(t *testing.T, databaseURI string) []string {
	t.Helper()
	bucket, endpoint := testservers.Bucket(t)
	return []string{
		databaseURIVariable + "=" + databaseURI, "PLUME_DATABASE_PREFIX=" + testservers.Prefix(t, databaseURI),
		"PLUME_S3_BUCKET=" + bucket, "PLUME_S3_ENDPOINT=" + endpoint,
	}
}

// TestKilledPlume checks that clients find everything as it was when plume starts
// again after a crash.
func TestKilledPlume(t *testing.T) {
	t.Parallel()
	storage := onServers(t, testservers.DatabaseURI(t))
	p := startPlume(t, storage...)
	for _, subject := range []string{"one", "two", "three"} {
		if err := p.send(subject); err != nil {
			t.Fatal(err)
		}
	}
	c := p.login(t)
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := c.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen, "$work"}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Create("Work", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Move(imap.UIDSetNum(3), "Work").Wait(); err != nil {
		t.Fatal(err)
	}
	describe := func(folder string) string {
		validity, msgs := p.read(t, folder)
		lines := []string{fmt.Sprint(folder, " ", validity)}
		for _, msg := range msgs {
			slices.Sort(msg.Flags)
			lines = append(lines, fmt.Sprintf("%d %v %v %q", msg.UID, msg.Flags, msg.InternalDate.UTC(), msg.BodySection[0].Bytes))
		}
		return strings.Join(lines, "\n")
	}
	before := []string{describe("INBOX"), describe("Work")}
	if n := strings.Count(strings.Join(before, "\n"), "\n"); n != 4 {
		t.Fatalf("there are not 3 messages: %s", before)
	}

	p.kill()
	p = startPlume(t, storage...)
	if after := []string{describe("INBOX"), describe("Work")}; !slices.Equal(after, before) {
		t.Errorf("after the crash: %s\nwant: %s", after, before)
	}
	if err := p.send("four"); err != nil {
		t.Fatal(err)
	}
	if _, msgs := p.read(t, "INBOX"); len(msgs) != 3 || msgs[2].UID != 4 {
		t.Errorf("a new message did not get UID 4: %v", msgs)
	}
}

// TestKilledDatabase kills the database while mail arrives. Senders try again when
// plume tells them to, and must end up with every message there once.
func TestKilledDatabase(t *testing.T) {
	t.Parallel()
	databaseURI := testservers.Variable(t, "PLUME_TEST_CRASH_DATABASE_URI")
	command := testservers.Variable(t, "PLUME_TEST_CRASH_COMMAND")
	p := startPlume(t, onServers(t, databaseURI)...)

	const senders, kills, perKill = 4, 2, 40
	var mu sync.Mutex
	confirmed, failures := make(map[string]bool), 0
	count := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return len(confirmed), failures
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for s := range senders {
		wg.Go(func() {
			for i := 0; ; i++ {
				subject := fmt.Sprintf("%d.%d", s, i)
				for {
					select {
					case <-stop:
						return
					default:
					}
					err := p.send(subject)
					mu.Lock()
					if err == nil {
						confirmed[subject] = true
					} else {
						failures++
					}
					mu.Unlock()
					if err == nil {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
		})
	}
	stopSending := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer stopSending()
	waitForMore := func() {
		t.Helper()
		before, _ := count()
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(10 * time.Millisecond) {
			if n, failed := count(); n >= before+perKill {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("only %d messages were confirmed in 2 minutes, and %d attempts failed", n-before, failed)
			}
		}
	}
	waitForMore()
	for range kills {
		out, err := exec.Command("sh", "-c", command).CombinedOutput()
		if err != nil {
			t.Fatalf("can't kill the database: %v\n%s", err, out)
		}
		t.Logf("%s", bytes.TrimSpace(out))
		waitForMore()
	}
	stopSending()

	n, failed := count()
	_, msgs := p.read(t, "INBOX")
	t.Logf("%d messages are confirmed, %d are there, and %d attempts failed", n, len(msgs), failed)
	there := make(map[string]int)
	for i, msg := range msgs {
		there[msg.Envelope.Subject]++
		if msg.UID != imap.UID(i+1) {
			t.Fatalf("message %d has UID %d", i+1, msg.UID)
		}
		if !bytes.HasSuffix(msg.BodySection[0].Bytes, []byte("\r\n\r\nHi\r\n")) {
			t.Errorf("message %s has the wrong text", msg.Envelope.Subject)
		}
	}
	for subject := range confirmed {
		if there[subject] == 0 {
			t.Errorf("%s is lost, although it was confirmed", subject)
		}
	}
	for subject, n := range there {
		if n > 1 {
			t.Errorf("%s is there %d times", subject, n)
		}
	}
}

// TestSyncWithMbsync keeps two copies of a mailbox with a real mail client, and
// changes both.
func TestSyncWithMbsync(t *testing.T) {
	t.Parallel()
	t.Run("memory", func(t *testing.T) { testSyncWithMbsync(t) })
	t.Run("servers", func(t *testing.T) { testSyncWithMbsync(t, onServers(t, testservers.DatabaseURI(t))...) })
}

func testSyncWithMbsync(t *testing.T, storage ...string) {
	if _, err := exec.LookPath("mbsync"); err != nil {
		testservers.Missing(t, "mbsync, from the package isync,")
	}
	p := startPlume(t, storage...)
	const arrived = 120 // more than plume changes in one transaction
	want := make(map[string]string)
	for i := range arrived {
		subject := fmt.Sprintf("mail%d", i)
		if err := p.send(subject); err != nil {
			t.Fatal(err)
		}
		want[subject] = "INBOX "
	}
	a, b := newMaildir(t, p), newMaildir(t, p)
	a.sync(t)
	b.sync(t)
	a.check(t, want)
	b.check(t, want)

	// Each copy changes other messages, so that nothing conflicts.
	a.write(t, "Work", "written in A", "S")
	want["written in A"] = "Work S"
	b.write(t, "Sent", "written in B", "S")
	want["written in B"] = "Sent S"
	for i := range arrived {
		subject := fmt.Sprintf("mail%d", i)
		switch {
		case i < 105:
			a.move(t, subject, "Work", "S")
			want[subject] = "Work S"
		case i < 110:
			b.move(t, subject, "INBOX", "FS")
			want[subject] = "INBOX FS"
		case i < 115:
			b.move(t, subject, "INBOX", "T") // deletes it
			delete(want, subject)
		}
	}
	if err := p.send("late"); err != nil {
		t.Fatal(err)
	}
	want["late"] = "INBOX "
	for _, m := range []maildir{a, b, a} {
		m.sync(t)
	}
	a.check(t, want)
	b.check(t, want)

	server := make(map[string]string)
	for _, folder := range []string{"INBOX", "Work", "Sent", "Trash"} {
		_, msgs := p.read(t, folder)
		for _, msg := range msgs {
			flags := ""
			for _, f := range []imap.Flag{imap.FlagFlagged, imap.FlagSeen} {
				if slices.Contains(msg.Flags, f) {
					flags += string(f[1])
				}
			}
			server[msg.Envelope.Subject] += folder + " " + flags
		}
	}
	if !maps.Equal(server, want) {
		t.Errorf("the server has %v\nwant %v", server, want)
	}
}

// maildir is a copy of a mailbox that mbsync keeps.
type maildir struct{ path, config string }

func newMaildir(t *testing.T, p *plume) maildir {
	t.Helper()
	dir := t.TempDir()
	m := maildir{filepath.Join(dir, "mail"), filepath.Join(dir, "mbsyncrc")}
	if err := os.Mkdir(m.path, 0o700); err != nil {
		t.Fatal(err)
	}
	host, port, _ := strings.Cut(p.imapAddr, ":")
	config := fmt.Sprintf(`FSync no

IMAPAccount plume
Host %s
Port %s
User %s
Pass %s
SSLType None
AuthMechs LOGIN

IMAPStore far
Account plume

MaildirStore near
Path %[5]s/
Inbox %[5]s/INBOX
SubFolders Verbatim

Channel mail
Far :far:
Near :near:
Patterns *
Create Both
Expunge Both
SyncState *
`, host, port, testUser, appPassword, m.path)
	if err := os.WriteFile(m.config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m maildir) sync(t *testing.T) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "mbsync", "--config", m.config, "--all").CombinedOutput(); err != nil {
		t.Fatalf("mbsync: %v\n%s", err, out)
	}
}

// read calls fn with the path, folder, subject and flags of every message.
func (m maildir) read(t *testing.T, fn func(path, folder, subject, flags string)) {
	t.Helper()
	err := filepath.WalkDir(m.path, func(path string, d fs.DirEntry, err error) error {
		dir := filepath.Dir(path)
		if err != nil || d.IsDir() || (filepath.Base(dir) != "cur" && filepath.Base(dir) != "new") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, rest, _ := strings.Cut(string(data), "Subject: ")
		subject, _, _ := strings.Cut(rest, "\n")
		_, flags, _ := strings.Cut(filepath.Base(path), ":2,")
		fn(path, filepath.Base(filepath.Dir(dir)), strings.TrimSpace(subject), flags)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// check compares the folder and flags of each message.
func (m maildir) check(t *testing.T, want map[string]string) {
	t.Helper()
	got := make(map[string]string)
	m.read(t, func(_, folder, subject, flags string) { got[subject] += folder + " " + flags })
	if !maps.Equal(got, want) {
		t.Errorf("the copy has %v\nwant %v", got, want)
	}
}

func (m maildir) write(t *testing.T, folder, subject, flags string) {
	t.Helper()
	for _, dir := range []string{"cur", "new", "tmp"} {
		if err := os.MkdirAll(filepath.Join(m.path, folder, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	name := strings.ReplaceAll(subject, " ", "-") + ":2," + flags
	if err := os.WriteFile(filepath.Join(m.path, folder, "cur", name), []byte("Subject: "+subject+"\n\nHi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// move moves a message to a folder, which may be the same, and sets its flags.
func (m maildir) move(t *testing.T, subject, folder, flags string) {
	t.Helper()
	var from, in string
	m.read(t, func(path, folder, s, _ string) {
		if s == subject {
			from, in = path, folder
		}
	})
	name, _, _ := strings.Cut(filepath.Base(from), ":2,")
	if in != folder {
		name, _, _ = strings.Cut(name, ",U=") // mbsync's note of the UID in the old folder
	}
	if err := os.Rename(from, filepath.Join(m.path, folder, "cur", name+":2,"+flags)); err != nil {
		t.Fatal(err)
	}
}
