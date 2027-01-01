package jmapd_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/jmapd"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

const (
	alice      = "alice@example.com"
	bob        = "bob@example.com"
	maxMessage = 20000
)

type object = map[string]any

// authenticator knows the password "secret" and the token "alice-token".
type authenticator struct {
	*store.Store
	mu   sync.Mutex
	from netip.Addr // of the last sign-in
	err  error
	ttl  time.Duration
}

func (a *authenticator) begin(from netip.Addr) (time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.from = from
	return time.Now().Add(a.ttl), a.err
}

func (a *authenticator) Check(ctx context.Context, address, password string, from netip.Addr) (store.AccountID, time.Time, error) {
	again, err := a.begin(from)
	if err == nil && password != "secret" {
		err = auth.ErrRefused
	}
	if err != nil {
		return "", again, err
	}
	id, err := a.ByAddress(ctx, address)
	return id, again, err
}

func (a *authenticator) CheckToken(ctx context.Context, token string, from netip.Addr) (store.AccountID, string, time.Time, error) {
	id, again, err := a.Check(ctx, alice, strings.Replace(token, "alice-token", "secret", 1), from)
	return id, alice, again, err
}

type server struct {
	t    *testing.T
	url  string
	auth *authenticator
	// Alice's account.
	id      string
	account *store.Account
	folders map[string]string // IDs by role
}

func start(t *testing.T, backend store.Backend, options jmapd.Options) *server {
	t.Helper()
	st := store.New(backend, 1<<20)
	for _, address := range []string{alice, bob} {
		if _, err := st.AddAccount(t.Context(), address, store.Login{}); err != nil {
			t.Fatal(err)
		}
	}
	options.MaxMessageBytes = maxMessage
	a := &authenticator{Store: st, ttl: time.Hour}
	srv := jmapd.New(st, a, options, slog.New(slog.DiscardHandler))
	web := httptest.NewServer(srv.Handler)
	t.Cleanup(web.Close)
	s := &server{t: t, url: web.URL, auth: a, folders: make(map[string]string)}
	id, err := st.ByAddress(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	s.id = string(id)
	if s.account, err = st.Open(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	mailboxes, _, err := s.account.Mailboxes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mailboxes {
		s.folders[string(m.Role)] = string(m.ID)
	}
	return s
}

func (s *server) do(method, path string, body io.Reader, header ...string) *http.Response {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, s.url+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	req.SetBasicAuth(alice, "secret")
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (s *server) json(resp *http.Response, status int) object {
	s.t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	var v object
	if resp.StatusCode != status {
		s.t.Errorf("status = %s, want %d: %s", resp.Status, status, data)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		s.t.Errorf("%v in %s", err, data)
	}
	return v
}

// send makes several method calls, each a name and its arguments, and returns the
// answers. Alice's account is added to the arguments.
func (s *server) send(calls ...any) []object {
	s.t.Helper()
	var list []any
	for i := 0; i < len(calls); i += 2 {
		args := object{"accountId": s.id}
		maps.Copy(args, calls[i+1].(object))
		list = append(list, []any{calls[i], args, strconv.Itoa(i / 2)})
	}
	body, err := json.Marshal(object{"using": []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"}, "methodCalls": list})
	if err != nil {
		s.t.Fatal(err)
	}
	resp := s.json(s.do("POST", "/jmap/api", bytes.NewReader(body), "Content-Type", "application/json"), 200)
	var answers []object
	for i, r := range resp["methodResponses"].([]any) {
		r := r.([]any)
		answer := r[1].(object)
		if r[0] == "error" {
			answer = object{"error": answer["type"], "description": answer["description"]}
		} else if r[0] != list[i].([]any)[0] || r[2] != strconv.Itoa(i) {
			s.t.Errorf("answer %d is %v", i, r)
		}
		answers = append(answers, answer)
	}
	return answers
}

func (s *server) call(method string, args object) object {
	s.t.Helper()
	return s.send(method, args)[0]
}

func (s *server) deliver(headers ...string) string {
	s.t.Helper()
	message := strings.Join(headers, "\r\n")
	if !strings.Contains(message, "\r\n\r\n") {
		message += "\r\n\r\nHi\r\n"
	}
	email, err := s.account.Deliver(s.t.Context(), store.Delivery{Sender: "carol@example.org", Message: []byte(message)})
	if err != nil {
		s.t.Fatal(err)
	}
	return string(email.ID)
}

func (s *server) upload(data string) string {
	s.t.Helper()
	resp := s.do("POST", "/jmap/upload/"+s.id, strings.NewReader(data), "Content-Type", "text/plain")
	return s.json(resp, resp.StatusCode)["blobId"].(string)
}

// get returns one email.
func (s *server) get(id string, args object) object {
	s.t.Helper()
	all := object{"ids": []string{id}}
	maps.Copy(all, args)
	list, _ := s.call("Email/get", all)["list"].([]any)
	if len(list) != 1 {
		s.t.Fatalf("there is no email %s", id)
	}
	return list[0].(object)
}

// at returns a value inside others, or nil.
func at(v any, path ...any) any {
	for _, key := range path {
		switch x := v.(type) {
		case object:
			v = x[fmt.Sprint(key)]
		case []any:
			i, ok := key.(int)
			if !ok || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

// want compares a value with what it should be, as JSON.
func want(t *testing.T, what string, got, want any) {
	t.Helper()
	normal := func(v any) (out any) {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := normal(got), normal(want); !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestSession(t *testing.T) { testservers.Each(t, testSession) }

func testSession(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{HTTPS: true, ForwardedFor: true})
	session := s.json(s.do("GET", "/.well-known/jmap", nil, "X-Forwarded-For", "10.0.0.1, 203.0.113.7"), 200)
	want(t, "username", session["username"], alice)
	want(t, "account", at(session, "primaryAccounts", "urn:ietf:params:jmap:mail"), s.id)
	want(t, "API URL", session["apiUrl"], strings.Replace(s.url, "http:", "https:", 1)+"/jmap/api")
	if s.auth.from != netip.MustParseAddr("203.0.113.7") {
		t.Errorf("the client's address is %v", s.auth.from)
	}

	want(t, "account with a token", s.json(s.do("GET", "/.well-known/jmap", nil, "Authorization", "bearer alice-token"), 200)["username"], alice)
	for _, header := range []string{"", "Bearer wrong", "Bearer", "Basic !", "Digest x"} {
		resp := s.do("GET", "/.well-known/jmap", nil, "Authorization", header)
		s.json(resp, 401)
		if len(resp.Header.Values("WWW-Authenticate")) != 2 {
			t.Errorf("headers = %v", resp.Header)
		}
	}
	s.auth.err = auth.ErrUnavailable
	s.json(s.do("GET", "/.well-known/jmap", nil), 503)
	s.auth.err = nil

	// Web apps on other sites ask first.
	resp := s.do("OPTIONS", "/jmap/api", nil, "Authorization", "", "Origin", "https://mail.example.com")
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("OPTIONS = %s %v", resp.Status, resp.Header)
	}
}

func TestRequests(t *testing.T) { testservers.Each(t, testRequests) }

func testRequests(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	const using = `"using":["urn:ietf:params:jmap:core"]`
	for body, want := range map[string]string{
		`{`:                                "notJSON",
		`{"a":1,"a":2}`:                    "notJSON",
		`[]`:                               "notRequest",
		`{` + using + `}`:                  "notRequest",
		`{"using":["x"],"methodCalls":[]}`: "unknownCapability",
		`{` + using + `,"methodCalls":[["Core/echo",{}]]}`:                                        "notRequest",
		`{` + using + `,"methodCalls":[` + strings.Repeat(`["a",{},"b"],`, 32) + `["a",{},"b"]]}`: "limit",
	} {
		resp := s.json(s.do("POST", "/jmap/api", strings.NewReader(body), "Content-Type", "application/json"), 400)
		if resp["type"] != "urn:ietf:params:jmap:error:"+want {
			t.Errorf("%.80s: %v, want %s", body, resp, want)
		}
	}
	s.json(s.do("POST", "/jmap/api", strings.NewReader("{}"), "Content-Type", "text/plain"), 400)

	// Without the mail capability, there are no mail methods.
	resp := s.json(s.do("POST", "/jmap/api", strings.NewReader(`{`+using+`,"createdIds":{"a":"b"},"methodCalls":[
		["Core/echo",{"b":{"c":[1]}},"0"],["Mailbox/get",{"accountId":"x"},"1"]]}`), "Content-Type", "application/json; charset=utf-8"), 200)
	want(t, "answers", resp["methodResponses"], []any{[]any{"Core/echo", object{"b": object{"c": []int{1}}}, "0"}, []any{"error", object{"type": "unknownMethod"}, "1"}})
	want(t, "created IDs", resp["createdIds"], object{"a": "b"})

	answers := s.send(
		"Core/echo", object{"list": []any{object{"id": "a", "x/y": []string{"1", "2"}}, object{"id": "b", "x/y": []string{"3"}}}},
		"Core/echo", object{"#ids": object{"resultOf": "0", "name": "Core/echo", "path": "/list/*/x~1y"}, "#one": object{"resultOf": "0", "name": "Core/echo", "path": "/list/1/id"}},
		"Core/echo", object{"#ids": object{"resultOf": "0", "name": "Core/echo", "path": "/nothing"}},
		"Core/echo", object{"#ids": object{"resultOf": "0", "name": "Email/get", "path": "/list"}},
		"Core/echo", object{"ids": 1, "#ids": object{"resultOf": "0", "name": "Core/echo", "path": "/list"}},
		"Nothing/get", object{},
		"Mailbox/get", object{"accountId": "a0"},
		"Mailbox/get", object{"accountId": nil},
		"Mailbox/get", object{"what": 1},
		"Mailbox/get", object{"properties": []string{"what"}},
		"Email/copy", object{"fromAccountId": "a0"},
		"Email/get", object{"ids": slices.Repeat([]string{"x"}, 501)},
	)
	want(t, "references", answers[1], object{"accountId": s.id, "ids": []string{"1", "2", "3"}, "one": "b"})
	for i, kind := range []string{
		"invalidResultReference", "invalidResultReference", "invalidArguments", "unknownMethod", "accountNotFound", "invalidArguments",
		"invalidArguments", "invalidArguments", "fromAccountNotFound", "requestTooLarge",
	} {
		want(t, fmt.Sprintf("error %d", i+2), answers[i+2]["error"], kind)
	}
}

func TestBlobs(t *testing.T) { testservers.Each(t, testBlobs) }

func testBlobs(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	blob := s.upload("<script>")
	resp := s.do("GET", "/jmap/download/"+s.id+"/"+blob+"/a%20%22b%22.html?type=text/html", nil)
	data, _ := io.ReadAll(resp.Body)
	if string(data) != "<script>" || resp.Header.Get("Content-Type") != "text/html" {
		t.Errorf("download = %q %v", data, resp.Header)
	}
	if got := resp.Header.Get("Content-Disposition"); got != "attachment; filename*=UTF-8''a%20%22b%22.html" {
		t.Errorf("disposition = %s", got)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("a browser would run the file: %v", resp.Header)
	}
	// Bob can't read it, even if he knows the ID.
	other, err := s.auth.ByAddress(t.Context(), bob)
	if err != nil {
		t.Fatal(err)
	}
	asBob := []string{"Authorization", "Basic Ym9iQGV4YW1wbGUuY29tOnNlY3JldA=="}
	s.json(s.do("GET", "/jmap/download/"+string(other)+"/"+blob+"/x", nil, asBob...), 404)
	s.json(s.do("GET", "/jmap/download/"+s.id+"/"+blob+"/x", nil, asBob...), 404)
	s.json(s.do("GET", "/jmap/download/"+s.id+"/"+blob+"-7/x", nil), 404)
	s.json(s.do("POST", "/jmap/upload/"+string(other), strings.NewReader("x")), 404)
	s.json(s.do("POST", "/jmap/upload/"+s.id, strings.NewReader(strings.Repeat("x", maxMessage+1))), 413)
}

func TestMailboxes(t *testing.T) { testservers.Each(t, testMailboxes) }

func testMailboxes(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	all := s.call("Mailbox/get", object{"ids": nil})
	if n := len(all["list"].([]any)); n != 6 {
		t.Errorf("%d mailboxes", n)
	}
	inbox := at(all, "list", 0).(object)
	want(t, "INBOX", []any{inbox["name"], inbox["role"], inbox["parentId"], inbox["totalEmails"], at(inbox, "myRights", "mayDelete")}, []any{"INBOX", "inbox", nil, 0, false})

	// A new mailbox can be in another new one, whatever their order is.
	set := s.call("Mailbox/set", object{"create": object{
		"a":   object{"name": "2026", "parentId": "#z", "sortOrder": 3},
		"z":   object{"name": "Work"},
		"bad": object{"name": "a/b"}, "twice": object{"name": "Sent"}, "lost": object{"name": "x", "parentId": "#nobody"},
		"loop": object{"name": "x", "parentId": "#loop"}, "role": object{"name": "x", "role": "king"}, "what": object{"name": "x", "what": 1},
	}})
	work, year := at(set, "created", "z", "id"), at(set, "created", "a", "id")
	want(t, "parent", at(set, "created", "a", "parentId"), work)
	for key, property := range map[string]string{"bad": "name", "twice": "name", "lost": "parentId", "loop": "parentId", "role": "role"} {
		want(t, key, at(set, "notCreated", key, "properties", 0), property)
	}
	want(t, "unknown property", at(set, "notCreated", "what", "type"), "invalidProperties")

	query := func(args object) any { return s.call("Mailbox/query", args)["ids"] }
	want(t, "children", query(object{"filter": object{"parentId": work}}), []any{year})
	want(t, "roles", query(object{"filter": object{"role": "sent"}}), []any{s.folders["sent"]})
	want(t, "no role", query(object{"filter": object{"operator": "NOT", "conditions": []any{object{"hasAnyRole": true}}}, "sort": []any{object{"property": "name"}}}), []any{year, work})
	want(t, "tree", query(object{"filter": object{"hasAnyRole": false}, "sort": []any{object{"property": "name"}}, "sortAsTree": true}), []any{work, year})
	want(t, "filtered tree", query(object{"filter": object{"name": "2026"}, "filterAsTree": true}), []any{})

	state := set["newState"]
	set = s.call("Mailbox/set", object{"ifInState": state, "update": object{
		fmt.Sprint(year):   object{"name": "2027", "parentId": nil, "totalEmails": 0, "role": "archive"}, // there is one
		fmt.Sprint(work):   object{"name": "Job", "totalEmails": 0, "id": work},
		s.folders["inbox"]: object{"name": "x"}, s.folders["sent"]: object{"totalEmails": 5}, "f0": object{"name": "x"},
	}})
	want(t, "updated", set["updated"], object{fmt.Sprint(work): nil})
	want(t, "same role", at(set, "notUpdated", year, "type"), "invalidProperties")
	want(t, "INBOX", at(set, "notUpdated", s.folders["inbox"], "type"), "forbidden")
	want(t, "count", at(set, "notUpdated", s.folders["sent"], "properties"), []string{"totalEmails"})
	want(t, "nothing", at(set, "notUpdated", "f0", "type"), "notFound")
	want(t, "old state", s.call("Mailbox/set", object{"ifInState": state})["error"], "stateMismatch")

	changes := s.call("Mailbox/changes", object{"sinceState": state})
	want(t, "changes", []any{changes["created"], changes["updated"], changes["updatedProperties"]}, []any{[]any{}, []any{work}, nil})
	email := s.deliver("Subject: x")
	changes = s.call("Mailbox/changes", object{"sinceState": changes["newState"]})
	want(t, "counts", []any{changes["updated"], changes["updatedProperties"]}, []any{[]any{s.folders["inbox"]}, []string{"totalEmails", "unreadEmails", "totalThreads", "unreadThreads"}})
	for _, bad := range []string{"", "x", "h0-1", "h0--1", fmt.Sprint(state) + "0000"} {
		want(t, "changes since "+bad, s.call("Mailbox/changes", object{"sinceState": bad})["error"], "cannotCalculateChanges")
	}

	s.call("Email/set", object{"update": object{email: object{"mailboxIds": object{fmt.Sprint(year): true}}}})
	want(t, "with emails", at(s.call("Mailbox/set", object{"destroy": []any{work, year}}), "notDestroyed"), object{
		fmt.Sprint(year): object{"type": "mailboxHasEmail"}, fmt.Sprint(work): object{"type": "mailboxHasChild"},
	})
	set = s.call("Mailbox/set", object{"destroy": []any{work, year}, "onDestroyRemoveEmails": true})
	want(t, "destroyed", []any{set["destroyed"], set["notDestroyed"]}, []any{[]any{year, work}, object{}})
	want(t, "its email", s.call("Email/get", object{"ids": []string{email}})["notFound"], []string{email})
}

func TestReadEmail(t *testing.T) { testservers.Each(t, testReadEmail) }

func testReadEmail(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	inner := "Subject: Inner\r\n\r\nInside\r\n"
	id := s.deliver("From: Carol <carol@example.org>", "To: alice@example.com, Team: bob@example.com;", "Subject: =?utf-8?Q?Caf=C3=A9?=",
		"Date: Tue, 29 Dec 2026 10:00:00 +0100", "Message-ID: <1@x>", "X-Two: a", "X-Two: b",
		"Content-Type: multipart/mixed; boundary=b", "", "--b",
		"Content-Type: multipart/alternative; boundary=c", "", "--c",
		"Content-Type: text/plain; charset=utf-8", "", "Héllo there", "--c",
		"Content-Type: text/html; charset=utf-8", "", "<p>Héllo <b>there</b></p>", "--c--", "--b",
		"Content-Type: application/pdf; name=a.pdf", "Content-Transfer-Encoding: base64", "", "JVBERg==", "--b",
		"Content-Type: message/rfc822", "", inner+"--b--")

	e := s.get(id, nil)
	want(t, "mailboxes", e["mailboxIds"], object{s.folders["inbox"]: true})
	want(t, "keywords", e["keywords"], object{})
	want(t, "from", e["from"], []any{object{"name": "Carol", "email": "carol@example.org"}})
	want(t, "to", at(e, "to", 1), object{"name": nil, "email": "bob@example.com"})
	want(t, "rest", []any{e["cc"], e["subject"], e["sentAt"], e["messageId"], e["references"], e["preview"], e["hasAttachment"], e["bodyValues"]},
		[]any{nil, "Café", "2026-12-29T10:00:00+01:00", []string{"1@x"}, nil, "Héllo there", true, object{}})
	want(t, "text", []any{len(e["textBody"].([]any)), at(e, "textBody", 0, "partId"), at(e, "textBody", 0, "size")}, []any{1, "1", 12})
	want(t, "attachment", at(e, "attachments", 0), object{
		"partId": "3", "blobId": fmt.Sprint(e["blobId"]) + "-3", "size": 4, "name": "a.pdf", "type": "application/pdf", "charset": nil,
		"disposition": nil, "cid": nil, "language": nil, "location": nil,
	})

	e = s.get(id, object{
		"properties":          []string{"bodyValues", "bodyStructure", "header:x-two", "header:X-Two:asText:all", "header:To:asGroupedAddresses", "header:No"},
		"fetchHTMLBodyValues": true, "maxBodyValueBytes": 12, "bodyProperties": []string{"partId", "type", "header:Content-Type"},
	})
	want(t, "values", e["bodyValues"], object{"2": object{"value": "<p>Héllo ", "isEncodingProblem": false, "isTruncated": true}})
	want(t, "headers", []any{e["header:x-two"], e["header:X-Two:asText:all"], e["header:No"]}, []any{" b", []string{"a", "b"}, nil})
	want(t, "group", at(e, "header:To:asGroupedAddresses", 1, "name"), "Team")
	want(t, "structure", at(e, "bodyStructure", "subParts", 0, "subParts", 1), object{"partId": "2", "type": "text/html", "header:Content-Type": " text/html; charset=utf-8"})

	for _, bad := range []object{
		{"properties": []string{"header:Subject:asDate"}}, {"properties": []string{"header:"}}, {"properties": []string{"header:X:all:asText"}},
		{"properties": []string{"what"}}, {"bodyProperties": []string{"what"}}, {"maxBodyValueBytes": -1},
	} {
		bad["ids"] = []string{id}
		want(t, fmt.Sprint(bad), s.call("Email/get", bad)["error"], "invalidArguments")
	}

	// The message inside can be downloaded, read and filed.
	blob := fmt.Sprint(s.get(id, nil)["blobId"]) + "-4"
	resp := s.do("GET", "/jmap/download/"+s.id+"/"+blob+"/x?type=message/rfc822", nil)
	if data, _ := io.ReadAll(resp.Body); string(data)+"\r\n" != inner {
		t.Errorf("the message inside is %q", data)
	}
	parsed := s.call("Email/parse", object{"blobIds": []string{blob, "b0", s.upload("no email")}, "fetchTextBodyValues": true})
	want(t, "parsed", []any{at(parsed, "parsed", blob, "subject"), at(parsed, "parsed", blob, "bodyValues", "1", "value")}, []any{"Inner", "Inside"})
	want(t, "not parsed", []any{len(parsed["notParsable"].([]any)), parsed["notFound"]}, []any{1, []string{"b0"}})
	imported := s.call("Email/import", object{"emails": object{
		"a": object{"blobId": blob, "mailboxIds": object{s.folders["archive"]: true, s.folders["sent"]: true}, "keywords": object{"$Seen": true}, "receivedAt": "2020-01-02T03:04:05Z"},
		"b": object{"blobId": "b0", "mailboxIds": object{s.folders["archive"]: true}},
		"c": object{"blobId": blob, "mailboxIds": object{}}, "d": object{"blobId": blob, "mailboxIds": object{"f0": true}},
		"e": object{"blobId": blob, "mailboxIds": object{s.folders["archive"]: true}, "keywords": object{"a b": true}},
	}})
	for key, property := range map[string]string{"b": "blobId", "c": "mailboxIds", "d": "mailboxIds", "e": "keywords"} {
		want(t, "import "+key, at(imported, "notCreated", key, "properties"), []string{property})
	}
	e = s.get(at(imported, "created", "a", "id").(string), nil)
	want(t, "imported", []any{e["receivedAt"], e["keywords"], e["mailboxIds"], e["subject"]},
		[]any{"2020-01-02T03:04:05Z", object{"$seen": true}, object{s.folders["archive"]: true, s.folders["sent"]: true}, "Inner"})
	blob = s.upload("Received: from a by b; Thu, 2 Jan 2020\r\n 04:04:05 +0100\r\nReceived: by a; Wed, 1 Jan 2020 00:00:00 +0000\r\n\r\n")
	imported = s.call("Email/import", object{"emails": object{"a": object{"blobId": blob, "mailboxIds": object{s.folders["archive"]: true}}}})
	want(t, "time of the newest Received field", s.get(at(imported, "created", "a", "id").(string), nil)["receivedAt"], "2020-01-02T03:04:05Z")
}

// TestHugeEnvelope checks that header fields that don't fit in the database are
// read from the message.
func TestHugeEnvelope(t *testing.T) { testservers.Each(t, testHugeEnvelope) }

func testHugeEnvelope(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	id := s.deliver("Subject: big", "To: "+strings.Repeat("a@x,\r\n ", 5000)+"b@x")
	e := s.get(id, object{"properties": []string{"subject", "to"}})
	want(t, "email", []any{e["subject"], len(e["to"].([]any))}, []any{"big", 5001})
	want(t, "search", s.call("Email/query", object{"filter": object{"to": "b@x"}, "sort": []any{object{"property": "subject"}}})["ids"], []string{id})
}

func TestQuery(t *testing.T) { testservers.Each(t, testQuery) }

func testQuery(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	ids := map[string]string{
		"lunch":  s.deliver("Subject: Lunch", "From: Zoe <z@example.org>", "Message-ID: <1@x>", "Date: Tue, 29 Dec 2026 10:00:00 +0000", "", "Pizza or pasta & wine?"),
		"reply":  s.deliver("Subject: Re: Lunch", "From: bob@example.com", "Message-ID: <2@x>", "In-Reply-To: <1@x>", "X-Kind: good", "", "Pasta"),
		"report": s.deliver("Subject: Report", "From: Adam <adam@example.org>", "Cc: zoe@example.org", "Content-Type: multipart/mixed; boundary=b", "", "--b", "Content-Type: text/html", "", "<p>The re<b>sult</b>s</p>", "--b", "Content-Disposition: attachment; filename=x", "", strings.Repeat("x", 2000), "--b--"),
	}
	names := make(map[string]string)
	for name, id := range ids {
		names[id] = name
	}
	s.call("Email/set", object{"update": object{
		ids["reply"]:  object{"keywords/$seen": true},
		ids["report"]: object{"mailboxIds/" + s.folders["archive"]: true, "mailboxIds/" + s.folders["inbox"]: nil},
	}})
	query := func(filter any, args object) string {
		t.Helper()
		all := object{"filter": filter, "sort": []any{object{"property": "receivedAt"}}}
		maps.Copy(all, args)
		r := s.call("Email/query", all)
		if r["error"] != nil {
			return fmt.Sprint(r["error"])
		}
		var found []string
		for _, id := range r["ids"].([]any) {
			found = append(found, names[id.(string)])
		}
		return strings.Join(found, " ")
	}
	and := func(operator string, conditions ...any) object {
		return object{"operator": operator, "conditions": conditions}
	}
	for _, tt := range []struct {
		filter any
		want   string
	}{
		{nil, "lunch reply report"},
		{object{}, "lunch reply report"},
		{object{"inMailbox": s.folders["inbox"]}, "lunch reply"},
		{and("AND", object{"inMailbox": s.folders["inbox"]}, object{"hasKeyword": "$seen"}), "reply"},
		{object{"inMailboxOtherThan": []string{s.folders["inbox"]}}, "report"},
		{object{"notKeyword": "$SEEN"}, "lunch report"},
		{object{"someInThreadHaveKeyword": "$seen"}, "lunch reply"},
		{object{"allInThreadHaveKeyword": "$seen"}, ""},
		{object{"inMailbox": s.folders["archive"], "noneInThreadHaveKeyword": "$seen"}, "report"},
		{object{"hasAttachment": true}, "report"},
		{object{"minSize": 1000}, "report"},
		{object{"maxSize": 1000}, "lunch reply"},
		{object{"before": "2020-01-01T00:00:00Z"}, ""},
		{object{"after": "2020-01-01T00:00:00Z"}, "lunch reply report"},
		{object{"from": "ZOE"}, "lunch"},
		{object{"cc": "zoe@example"}, "report"},
		{object{"text": "zoe"}, "lunch report"},
		{object{"text": "lunch pasta"}, "lunch reply"},
		{object{"text": `"or pasta"`}, "lunch"},
		{object{"text": `'or  pasta' pizza`}, "lunch"},
		{object{"text": `"pasta pizza"`}, ""},
		{object{"text": `"past`}, ""},
		{object{"body": "results"}, "report"},
		{object{"body": "lunch"}, ""},
		{object{"subject": "lunch"}, "lunch reply"},
		{object{"header": []string{"x-kind"}}, "reply"},
		{object{"header": []string{"X-Kind", "bad"}}, ""},
		{and("NOT", object{"body": "pizza"}, object{"from": "adam"}), "reply"},
		{and("OR", object{"body": "pizza"}, object{"from": "adam"}), "lunch report"},
		{object{"what": 1}, "unsupportedFilter"},
		{and("XOR"), "invalidArguments"},
		{object{"header": []string{}}, "invalidArguments"},
	} {
		if got := query(tt.filter, nil); got != tt.want {
			t.Errorf("%v finds %q, want %q", tt.filter, got, tt.want)
		}
	}
	by := func(property string, args ...any) []any {
		c := object{"property": property}
		for i := 0; i < len(args); i += 2 {
			c[args[i].(string)] = args[i+1]
		}
		return []any{c, object{"property": "receivedAt"}}
	}
	for _, tt := range []struct {
		args object
		want string
	}{
		{object{"sort": nil}, "report reply lunch"},
		{object{"sort": by("from")}, "report reply lunch"},
		{object{"sort": by("subject", "isAscending", false)}, "report lunch reply"},
		{object{"sort": by("size", "isAscending", false)}, "report lunch reply"},
		{object{"sort": by("sentAt")}, "lunch reply report"},
		{object{"sort": by("hasKeyword", "keyword", "$seen", "isAscending", false)}, "reply lunch report"},
		{object{"sort": by("someInThreadHaveKeyword", "keyword", "$seen")}, "report lunch reply"},
		{object{"sort": by("hasKeyword")}, "invalidArguments"},
		{object{"sort": by("colour")}, "unsupportedSort"},
		{object{"collapseThreads": true}, "lunch report"},
		{object{"position": 1, "limit": 1}, "reply"},
		{object{"position": -1}, "report"},
		{object{"position": 9}, ""},
		{object{"limit": 0}, ""},
		{object{"limit": -1}, "invalidArguments"},
		{object{"anchor": ids["reply"], "anchorOffset": -1, "limit": 2}, "lunch reply"},
		{object{"anchor": ids["reply"], "anchorOffset": 1}, "report"},
		{object{"anchor": "m0"}, "anchorNotFound"},
	} {
		if got := query(nil, tt.args); got != tt.want {
			t.Errorf("%v finds %q, want %q", tt.args, got, tt.want)
		}
	}
	want(t, "total", s.call("Email/query", object{"calculateTotal": true, "limit": 1})["total"], 3)

	// The usual way to show a folder takes one request.
	answers := s.send(
		"Email/query", object{"filter": object{"inMailbox": s.folders["inbox"]}, "collapseThreads": true},
		"Email/get", object{"#ids": object{"resultOf": "0", "name": "Email/query", "path": "/ids"}, "properties": []string{"threadId"}},
		"Thread/get", object{"#ids": object{"resultOf": "1", "name": "Email/get", "path": "/list/*/threadId"}},
	)
	want(t, "thread", at(answers[2], "list", 0, "emailIds"), []string{ids["lunch"], ids["reply"]})

	snippets := s.call("SearchSnippet/get", object{"filter": object{"text": "pasta lunch"}, "emailIds": []string{ids["lunch"], ids["report"], "m0"}})
	want(t, "snippets", []any{snippets["list"], snippets["notFound"]}, []any{[]any{
		object{"emailId": ids["lunch"], "subject": "<mark>Lunch</mark>", "preview": "Pizza or <mark>pasta</mark> &amp; wine?"},
		object{"emailId": ids["report"], "subject": nil, "preview": nil},
	}, []string{"m0"}})
}

func TestChangeEmail(t *testing.T) { testservers.Each(t, testChangeEmail) }

func testChangeEmail(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	id, inbox, archive := s.deliver("Subject: x"), s.folders["inbox"], s.folders["archive"]
	before := s.get(id, nil)
	for _, bad := range []struct {
		patch object
		want  string
	}{
		{object{"keywords": object{"a": false}}, "invalidProperties"},
		{object{"keywords/a": false}, "invalidProperties"},
		{object{"keywords/a*": true}, "invalidProperties"},
		{object{"keywords": object{}, "keywords/a": true}, "invalidPatch"},
		{object{"mailboxIds": object{}}, "invalidProperties"},
		{object{"mailboxIds/" + inbox: nil}, "invalidProperties"}, // the last one
		{object{"mailboxIds/f0": true}, "invalidProperties"},
		{object{"subject": "y"}, "invalidProperties"},
		{object{"subject/0": "y"}, "invalidProperties"},
	} {
		want(t, fmt.Sprint(bad.patch), at(s.call("Email/set", object{"update": object{id: bad.patch}}), "notUpdated", id, "type"), bad.want)
	}
	want(t, "the email", s.get(id, nil), before)

	set := s.send("Mailbox/set", object{"create": object{"new": object{"name": "New"}}},
		"Email/set", object{"update": object{id: object{"keywords/$Seen": true, "keywords/a~1b": true, "mailboxIds/#new": true, "subject": "x"}, "m0": object{}}})
	want(t, "nothing", at(set[1], "notUpdated", "m0", "type"), "notFound")
	created := at(set[0], "created", "new", "id").(string)
	e := s.get(id, nil)
	want(t, "changed", []any{e["keywords"], e["mailboxIds"]}, []any{object{"$seen": true, "a/b": true}, object{inbox: true, created: true}})
	s.call("Email/set", object{"update": object{id: object{"keywords": object{"b": true}, "mailboxIds": object{archive: true}}}})
	e = s.get(id, nil)
	want(t, "replaced", []any{e["keywords"], e["mailboxIds"]}, []any{object{"b": true}, object{archive: true}})

	since := s.call("Email/get", object{"ids": []string{}})["state"]
	second := s.deliver("Subject: y")
	set[0] = s.call("Email/set", object{"update": object{id: object{"keywords": object{}}}, "destroy": []string{id, "m0"}})
	want(t, "destroyed", set[0]["destroyed"], []string{id})
	want(t, "update of a destroyed one", at(set[0], "notUpdated", id, "type"), "willDestroy")
	want(t, "nothing to destroy", at(set[0], "notDestroyed", "m0", "type"), "notFound")
	changes := s.call("Email/changes", object{"sinceState": since, "maxChanges": 1})
	want(t, "first change", []any{changes["created"], changes["hasMoreChanges"]}, []any{[]string{second}, true})
	changes = s.call("Email/changes", object{"sinceState": changes["newState"]})
	want(t, "second change", []any{changes["destroyed"], changes["hasMoreChanges"], changes["newState"]}, []any{[]string{id}, false, set[0]["newState"]})
	threads := s.call("Thread/changes", object{"sinceState": since})
	want(t, "threads", []any{threads["created"], threads["destroyed"]}, []any{[]any{s.get(second, nil)["threadId"]}, []any{before["threadId"]}})
	want(t, "no limit", s.call("Email/changes", object{"sinceState": since, "maxChanges": 0})["error"], "invalidArguments")
}

// TestHidden checks that no method shows an email that an IMAP client has marked
// \Deleted, which RFC 8621 section 4.1.1 forbids.
func TestHidden(t *testing.T) { testservers.Each(t, testHidden) }

func testHidden(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	id, inbox, archive := s.deliver("Subject: x"), s.folders["inbox"], s.folders["archive"]
	s.call("Email/set", object{"update": object{id: object{"mailboxIds/" + archive: true}}})
	mark := func(folder string) {
		t.Helper()
		results, err := s.account.Update(t.Context(), []store.EmailUpdate{
			{ID: store.EmailID(id), SetDeleted: map[store.MailboxID]bool{store.MailboxID(folder): true}},
		})
		if err != nil || results[0].Err != nil {
			t.Fatal(results, err)
		}
	}
	total := func(folder string) any {
		t.Helper()
		return at(s.call("Mailbox/get", object{"ids": []string{folder}}), "list", 0, "totalEmails")
	}
	find := func(filter any) any {
		t.Helper()
		return s.call("Email/query", object{"filter": filter})["ids"]
	}

	mark(inbox)
	want(t, "mailboxes", s.get(id, nil)["mailboxIds"], object{archive: true})
	want(t, "totals", []any{total(inbox), total(archive)}, []any{0, 1})
	want(t, "query", []any{find(object{"inMailbox": inbox}), find(nil)}, []any{[]any{}, []string{id}})

	before := s.call("Email/query", object{})
	thread := s.get(id, nil)["threadId"]
	mark(archive)
	want(t, "total", total(archive), 0)
	want(t, "query", find(nil), []any{})
	want(t, "query changes", s.call("Email/queryChanges", object{"sinceQueryState": before["queryState"]})["removed"], []string{id})
	want(t, "changes", s.call("Email/changes", object{"sinceState": before["queryState"]})["destroyed"], []string{id})
	for method, args := range map[string]object{
		"Email/get": {"ids": []string{id}}, "Thread/get": {"ids": []any{thread}},
		"SearchSnippet/get": {"emailIds": []string{id}, "filter": object{"text": "x"}},
	} {
		r := s.call(method, args)
		want(t, method, []any{r["list"], len(r["notFound"].([]any))}, []any{[]any{}, 1})
	}
	set := s.call("Email/set", object{"update": object{id: object{"keywords/$seen": true}}})
	want(t, "update", at(set, "notUpdated", id, "type"), "notFound")
	set = s.call("Email/set", object{"destroy": []string{id}})
	want(t, "destroy", at(set, "notDestroyed", id, "type"), "notFound")
}

func TestDraft(t *testing.T) { testservers.Each(t, testDraft) }

func testDraft(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	drafts := object{s.folders["drafts"]: true}
	image, mail := s.upload("\x89PNG\x00"), s.upload("Subject: fwd\r\n\r\nx")
	long := "“" + strings.Repeat("Ünï ", 60) + "”"
	set := s.call("Email/set", object{"create": object{"d": object{
		"mailboxIds": drafts, "keywords": object{"$draft": true, "$seen": true},
		"from": []any{object{"name": `Alice "A" Ü`, "email": alice}}, "to": []any{object{"email": "bob@example.com"}, object{"name": `Doe, "J"`, "email": "j@x"}},
		"subject": long, "inReplyTo": []string{"1@x"}, "sentAt": "2026-12-31T23:00:00+01:00", "header:X-Mine": " raw\r\n value",
		"header:List-Post:asURLs": []string{"https://x"},
		"textBody":                []any{object{"partId": "t", "type": "text/plain"}},
		"htmlBody":                []any{object{"partId": "h", "type": "text/html"}},
		"attachments": []any{
			object{"blobId": image, "type": "image/png", "cid": "pic", "disposition": "inline"},
			object{"blobId": image, "type": "image/png", "name": "é; \"b\".png"}, object{"blobId": mail, "type": "message/rfc822"},
		},
		"bodyValues": object{"t": object{"value": "Dear Bob,\n.\n" + long}, "h": object{"value": "<img src=cid:pic>"}},
	}}})
	created := at(set, "created", "d")
	if created == nil {
		t.Fatal(set)
	}
	id := at(created, "id").(string)
	e := s.get(id, object{"fetchAllBodyValues": true, "properties": []string{"from", "to", "subject", "inReplyTo", "sentAt", "messageId", "keywords", "size", "bodyValues",
		"textBody", "htmlBody", "attachments", "header:X-Mine:asText", "header:List-Post:asURLs", "bodyStructure"}, "bodyProperties": []string{"type", "name", "cid", "disposition", "size"}})
	want(t, "from", e["from"], []any{object{"name": `Alice "A" Ü`, "email": alice}})
	want(t, "to", e["to"], []any{object{"name": nil, "email": "bob@example.com"}, object{"name": `Doe, "J"`, "email": "j@x"}})
	want(t, "header", []any{e["subject"], e["inReplyTo"], e["sentAt"], e["header:X-Mine:asText"], e["header:List-Post:asURLs"], e["size"]},
		[]any{long, []string{"1@x"}, "2026-12-31T23:00:00+01:00", "raw value", []string{"https://x"}, at(created, "size")})
	want(t, "text", at(e, "bodyValues", "1", "value"), "Dear Bob,\n.\n"+long)
	want(t, "html", at(e, "bodyValues", "2", "value"), "<img src=cid:pic>")
	want(t, "attachments", e["attachments"], []any{
		object{"type": "image/png", "name": nil, "cid": "pic", "disposition": "inline", "size": 5},
		object{"type": "image/png", "name": "é; \"b\".png", "cid": nil, "disposition": "attachment", "size": 5},
		object{"type": "message/rfc822", "name": nil, "cid": nil, "disposition": "attachment", "size": 17},
	})
	want(t, "structure", at(e, "bodyStructure", "subParts", 0, "subParts", 1, "type"), "multipart/related")
	if !strings.HasSuffix(at(e, "messageId", 0).(string), "@example.com") {
		t.Errorf("message ID = %v", e["messageId"])
	}
	r, err := s.account.Raw(t.Context(), store.EmailID(id))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for lines := bufio.NewScanner(r); lines.Scan(); {
		if len(lines.Text()) > 90 {
			t.Errorf("a line is too long: %q", lines.Text())
		}
	}

	part := func(p object) object { return object{"bodyStructure": p} }
	value := object{"a": object{"value": "x"}}
	for name, tt := range map[string]struct {
		email object
		want  string
	}{
		"no mailbox":       {object{"mailboxIds": object{}}, "mailboxIds"},
		"line break":       {object{"subject": "a\nBcc: x"}, "subject"},
		"raw line break":   {object{"header:X": "a\r\nBcc: x"}, "header:X"},
		"raw empty line":   {object{"header:X": "a\r\n \r\nx"}, "header:X"},
		"bad address":      {object{"to": []any{object{"email": "a>\r\nX: y"}}}, "to"},
		"bad name":         {object{"to": []any{object{"name": "a\r\nX: y", "email": "a@x"}}}, "to"},
		"bad ID":           {object{"messageId": []string{"a> <b"}}, "messageId"},
		"twice":            {object{"subject": "a", "header:subject": "b"}, "subject"},
		"type":             {object{"header:Content-Type": "a/b"}, "header:Content-Type"},
		"headers":          {object{"headers": []any{}}, "headers"},
		"what":             {object{"what": 1}, "what"},
		"two texts":        {object{"textBody": []any{object{"partId": "a"}, object{"partId": "a"}}, "bodyValues": value}, "textBody"},
		"both ways":        {object{"textBody": []any{object{"partId": "a"}}, "bodyStructure": object{"partId": "a"}, "bodyValues": value}, "bodyStructure"},
		"no value":         {part(object{"partId": "b"}), "bodyValues"},
		"truncated":        {object{"bodyStructure": object{"partId": "a"}, "bodyValues": object{"a": object{"value": "x", "isTruncated": true}}}, "bodyValues"},
		"bad type":         {part(object{"type": "a/b; c\r\nX: y"}), "bodyStructure"},
		"bad disposition":  {part(object{"disposition": "a\r\nX: y"}), "bodyStructure"},
		"bad file name":    {part(object{"name": "a\r\nX: y"}), "bodyStructure"},
		"bad content ID":   {part(object{"cid": "a\r\nX: y"}), "bodyStructure"},
		"content and more": {part(object{"type": "multipart/mixed", "blobId": image}), "bodyStructure"},
	} {
		email := object{"mailboxIds": drafts}
		maps.Copy(email, tt.email)
		got := at(s.call("Email/set", object{"create": object{"d": email}}), "notCreated", "d")
		want(t, name, []any{at(got, "type"), at(got, "properties", 0)}, []any{"invalidProperties", tt.want})
	}
	for name, tt := range map[string]struct {
		email object
		want  string
	}{
		"blobNotFound": {part(object{"blobId": "b0"}), "notFound"},
		"tooLarge":     {object{"attachments": []any{object{"blobId": s.upload(strings.Repeat("x", maxMessage)), "type": "a/b"}}}, ""},
	} {
		tt.email["mailboxIds"] = drafts
		got := at(s.call("Email/set", object{"create": object{"d": tt.email}}), "notCreated", "d")
		want(t, "error", at(got, "type"), name)
		if tt.want != "" {
			want(t, name, at(got, tt.want), []string{"b0"})
		}
	}
	// A draft can be empty.
	set = s.call("Email/set", object{"create": object{"d": object{"mailboxIds": drafts}}, "destroy": []string{id}})
	want(t, "replaced", []any{set["destroyed"], s.get(at(set, "created", "d", "id").(string), nil)["preview"]}, []any{[]string{id}, ""})
}

func TestEvents(t *testing.T) { testservers.Each(t, testEvents) }

func testEvents(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	// next returns the data of the next event.
	next := func(lines *bufio.Scanner, event string) object {
		t.Helper()
		for lines.Scan() {
			if name, ok := strings.CutPrefix(lines.Text(), "event: "); ok && name != event {
				t.Errorf("event %s, want %s", name, event)
			}
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var v object
				if err := json.Unmarshal([]byte(data), &v); err != nil {
					t.Fatal(err)
				}
				return v
			}
		}
		t.Fatal("the stream ended")
		return nil
	}
	state := s.call("Email/get", object{"ids": []string{}})["state"].(string)
	resp := s.do("GET", "/jmap/events?types=Email,Other&closeafter=no&ping=0", nil)
	lines := bufio.NewScanner(resp.Body)
	lines.Scan() // it is listening now
	s.deliver("Subject: x")
	now := s.call("Email/get", object{"ids": []string{}})["state"]
	want(t, "event", next(lines, "state"), object{"@type": "StateChange", "changed": object{s.id: object{"Email": now}}})

	// Another process sends nothing to this one.
	other := store.New(backend, 1<<20)
	account, err := other.Open(t.Context(), store.AccountID(s.id))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := account.Deliver(t.Context(), store.Delivery{Message: []byte("Subject: y\r\n\r\n")}); err != nil {
		t.Fatal(err)
	}
	now = s.call("Email/get", object{"ids": []string{}})["state"]
	want(t, "event from elsewhere", at(next(lines, "state"), "changed", s.id, "Email"), now)

	// A client that comes back learns what it missed, and the stream can end there.
	resp = s.do("GET", "/jmap/events?types=*&closeafter=state&ping=300", nil, "Last-Event-ID", state)
	lines = bufio.NewScanner(resp.Body)
	want(t, "missed event", at(next(lines, "state"), "changed", s.id), object{"Email": now, "Mailbox": now, "Thread": now})
	for lines.Scan() {
		if lines.Text() != "" {
			t.Errorf("the stream goes on with %q", lines.Text())
		}
	}

	// It also ends once the password stops working.
	s.auth.mu.Lock()
	s.auth.ttl = 100 * time.Millisecond
	s.auth.mu.Unlock()
	resp = s.do("GET", "/jmap/events?types=*&closeafter=no&ping=0", nil)
	s.auth.mu.Lock()
	s.auth.err = auth.ErrRefused
	s.auth.mu.Unlock()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Error(err)
	}
}

// TestRandomQueryChanges checks that a client that keeps the results of queries
// up to date with Email/queryChanges has the same as one that asks again.
func TestRandomQueryChanges(t *testing.T) { testservers.Each(t, testRandomQueryChanges) }

func testRandomQueryChanges(t *testing.T, backend store.Backend) {
	s := start(t, backend, jmapd.Options{})
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))
	queries := []object{
		{},
		{"filter": object{"inMailbox": s.folders["inbox"]}, "collapseThreads": true},
		{"filter": object{"inMailbox": s.folders["inbox"], "someInThreadHaveKeyword": "$seen"}},
		{"filter": object{"notKeyword": "$seen"}, "sort": []any{object{"property": "allInThreadHaveKeyword", "keyword": "x"}, object{"property": "subject"}}, "collapseThreads": true},
		{"filter": object{"body": "1"}, "sort": []any{object{"property": "hasKeyword", "keyword": "x"}}},
	}
	known, states := make([][]any, len(queries)), make([]any, len(queries))
	for i, q := range queries {
		r := s.call("Email/query", q)
		known[i], states[i] = r["ids"].([]any), r["queryState"]
	}
	var ids []string
	for step := range 40 {
		for range 1 + rng.IntN(3) {
			if len(ids) < 5 || rng.IntN(4) == 0 {
				ids = append(ids, s.deliver(fmt.Sprintf("Subject: %d", step%3), fmt.Sprintf("Message-ID: <%d.%d@x>", step, len(ids)),
					fmt.Sprintf("References: <%d@x>", step%3), "", fmt.Sprint(step)))
				continue
			}
			i := rng.IntN(len(ids))
			folder := "mailboxIds/" + s.folders[[]string{"inbox", "archive"}[rng.IntN(2)]]
			switch rng.IntN(5) {
			case 0:
				s.call("Email/set", object{"destroy": []string{ids[i]}})
				ids = slices.Delete(ids, i, i+1)
			case 1:
				s.call("Email/set", object{"update": object{ids[i]: object{folder: true}}})
			case 2:
				s.call("Email/set", object{"update": object{ids[i]: object{folder: nil}}})
			default:
				s.call("Email/set", object{"update": object{ids[i]: object{"keywords/" + []string{"$seen", "x"}[rng.IntN(2)]: []any{true, nil}[rng.IntN(2)]}}})
			}
		}
		for i, q := range queries {
			args := object{"sinceQueryState": states[i], "calculateTotal": true}
			maps.Copy(args, q)
			r := s.call("Email/queryChanges", args)
			if r["error"] != nil {
				t.Fatal(r)
			}
			removed := r["removed"].([]any)
			known[i] = slices.DeleteFunc(known[i], func(id any) bool { return slices.Contains(removed, id) })
			for _, a := range r["added"].([]any) {
				known[i] = slices.Insert(known[i], int(at(a, "index").(float64)), at(a, "id"))
			}
			states[i] = r["newQueryState"]
			fresh := s.call("Email/query", q)
			if !slices.Equal(known[i], fresh["ids"].([]any)) || states[i] != fresh["queryState"] || r["total"] != float64(len(known[i])) {
				t.Fatalf("step %d, query %v: the client has %v, want %v", step, q, known[i], fresh["ids"])
			}
		}
	}
	args := object{"sinceQueryState": s.call("Email/query", object{})["queryState"], "maxChanges": 1}
	s.deliver("Subject: a")
	s.deliver("Subject: b")
	want(t, "too many", s.call("Email/queryChanges", args)["error"], "tooManyChanges")
}
