package jmapd_test

import (
	"bytes"
	"encoding/json/v2"
	"log/slog"
	"strings"
	"testing"

	"github.com/m0wfo/plume/internal/jmapd"
	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/testservers"
)

const submissionCapability = "urn:ietf:params:jmap:submission"

// submit makes one method call, and returns all answers as names and arguments.
func (s *server) submit(method string, args object) []any {
	s.t.Helper()
	args["accountId"] = s.id
	body, err := json.Marshal(object{
		"using":       []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", submissionCapability},
		"methodCalls": []any{[]any{method, args, "0"}},
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return s.json(s.do("POST", "/jmap/api", bytes.NewReader(body), "Content-Type", "application/json"), 200)["methodResponses"].([]any)
}

func TestSubmission(t *testing.T) { testservers.Each(t, testSubmission) }

func testSubmission(t *testing.T, backend store.Backend) {
	service := testservers.NewResend(t)
	sender := outbound.New(service.Client(), slog.New(slog.DiscardHandler))
	t.Cleanup(sender.Close)
	s := start(t, backend, jmapd.Options{Sender: sender})
	session := s.json(s.do("GET", "/.well-known/jmap", nil), 200)
	want(t, "capability", at(session, "accounts", s.id, "accountCapabilities", submissionCapability), object{"maxDelayedSend": 0, "submissionExtensions": object{}})
	want(t, "account", at(session, "primaryAccounts", submissionCapability), s.id)

	identities := at(s.submit("Identity/get", object{"ids": nil}), 0, 1)
	want(t, "address", at(identities, "list", 0, "email"), alice)
	identity := at(identities, "list", 0, "id").(string)
	want(t, "identity changes", at(s.submit("Identity/changes", object{"sinceState": at(identities, "state")}), 0, 1, "updated"), []any{})
	refused := at(s.submit("Identity/set", object{"create": object{"a": object{}}, "update": object{identity: object{}}, "destroy": []string{"x"}}), 0, 1)
	want(t, "refused", []any{at(refused, "notCreated", "a", "type"), at(refused, "notUpdated", identity, "type"), at(refused, "notDestroyed", "x", "type")},
		[]any{"forbidden", "forbidden", "notFound"})

	draft := func(from, to string) string {
		t.Helper()
		set := s.call("Email/set", object{"create": object{"d": object{
			"mailboxIds": object{s.folders["drafts"]: true}, "keywords": object{"$draft": true},
			"from": []object{{"name": "Alice", "email": from}}, "to": []object{{"email": to}}, "bcc": []object{{"email": "hidden@example.org"}},
			"subject": "Lunch", "bodyValues": object{"1": object{"value": "Hi"}}, "textBody": []object{{"partId": "1"}},
		}}})
		return at(set, "created", "d", "id").(string)
	}
	toSent := object{"mailboxIds/" + s.folders["drafts"]: nil, "mailboxIds/" + s.folders["sent"]: true, "keywords/$draft": nil}
	send := func(submission object) []any {
		t.Helper()
		return s.submit("EmailSubmission/set", object{"create": object{"s": submission}, "onSuccessUpdateEmail": object{"#s": toSent}})
	}

	// The draft is sent, and moves to another folder.
	id := draft(alice, "carol@example.org")
	answers := send(object{"identityId": identity, "emailId": id})
	if len(answers) != 2 {
		t.Fatalf("answers = %v", answers)
	}
	want(t, "recipients", at(answers, 0, 1, "created", "s", "envelope", "rcptTo"),
		[]any{object{"email": "carol@example.org", "parameters": nil}, object{"email": "hidden@example.org", "parameters": nil}})
	want(t, "status", at(answers, 0, 1, "created", "s", "undoStatus"), "final")
	want(t, "implicit call", []any{at(answers, 1, 0), at(answers, 1, 1, "updated"), at(answers, 1, 2)}, []any{"Email/set", object{id: nil}, "0"})
	email := s.get(id, object{"properties": []string{"mailboxIds", "keywords"}})
	want(t, "email", email, object{"id": id, "mailboxIds": object{s.folders["sent"]: true}, "keywords": object{}})
	sent, _ := service.Sent()
	if len(sent) != 1 || sent[0].From != "Alice <"+alice+">" || sent[0].BCC[0] != "hidden@example.org" || sent[0].Text != "Hi" {
		t.Errorf("sent %+v", sent)
	}
	// Submissions are not kept.
	want(t, "submissions", at(s.submit("EmailSubmission/get", object{"ids": nil}), 0, 1, "list"), []any{})
	want(t, "query", at(s.submit("EmailSubmission/query", object{}), 0, 1, "ids"), []any{})
	want(t, "changes", at(s.submit("EmailSubmission/changes", object{"sinceState": "0"}), 0, 1, "created"), []any{})
	want(t, "query changes", at(s.submit("EmailSubmission/queryChanges", object{"sinceQueryState": "0"}), 0, 1, "added"), []any{})

	// If it can't be sent, the draft stays.
	id = draft(alice, "carol@example.org")
	other := draft("bob@example.com", "carol@example.org")
	to := func(addresses ...string) []object {
		list := make([]object, len(addresses))
		for i, a := range addresses {
			list[i] = object{"email": a}
		}
		return list
	}
	for kind, submissions := range map[string][]object{
		"invalidProperties": {
			{"identityId": "x", "emailId": id},
			{"identityId": identity, "emailId": "x"},
			{"identityId": identity, "emailId": id, "sendAt": "2030-01-01T00:00:00Z"},
			{"identityId": identity, "emailId": id, "envelope": object{"mailFrom": object{"email": alice}, "rcptTo": to("dave@example.org")}},
			{"identityId": identity, "emailId": id, "envelope": object{"mailFrom": object{"email": alice, "parameters": object{"HOLDFOR": "60"}}, "rcptTo": to("carol@example.org")}},
		},
		"forbiddenFrom":     {{"identityId": identity, "emailId": other}},
		"forbiddenMailFrom": {{"identityId": identity, "emailId": id, "envelope": object{"mailFrom": object{"email": "bob@example.com"}, "rcptTo": to("carol@example.org")}}},
		"noRecipients":      {{"identityId": identity, "emailId": id, "envelope": object{"mailFrom": object{"email": alice}, "rcptTo": to()}}},
		"invalidRecipients": {{"identityId": identity, "emailId": id, "envelope": object{"mailFrom": object{"email": alice}, "rcptTo": to("carol")}}},
	} {
		for _, submission := range submissions {
			answers := send(submission)
			if len(answers) != 1 || at(answers, 0, 1, "notCreated", "s", "type") != kind {
				t.Errorf("%v: %v, want %s", submission, answers, kind)
			}
		}
	}
	service.Refuse(403, "validation_error", "The example.com domain is not verified")
	answers = send(object{"identityId": identity, "emailId": id})
	if at(answers, 0, 1, "notCreated", "s", "type") != "forbiddenToSend" ||
		!strings.Contains(at(answers, 0, 1, "notCreated", "s", "description").(string), "not verified") {
		t.Errorf("answers = %v", answers)
	}
	want(t, "draft", at(s.get(id, nil), "mailboxIds"), object{s.folders["drafts"]: true})
	service.Fail(nil)

	// It can also be destroyed once it is sent.
	answers = s.submit("EmailSubmission/set", object{"create": object{"s": object{"identityId": identity, "emailId": id}}, "onSuccessDestroyEmail": []string{"#s", "#x"}})
	want(t, "destroyed", at(answers, 1, 1, "destroyed"), []string{id})
	if sent, _ := service.Sent(); len(sent) != 2 {
		t.Errorf("sent %d messages", len(sent))
	}
}

// Without a way to send, clients can tell.
func TestNoSubmission(t *testing.T) {
	t.Parallel()
	s := start(t, memory.New(), jmapd.Options{})
	if got := at(s.json(s.do("GET", "/.well-known/jmap", nil), 200), "capabilities", submissionCapability); got != nil {
		t.Errorf("capability = %v", got)
	}
	resp := s.json(s.do("POST", "/jmap/api", strings.NewReader(`{"using":["`+submissionCapability+`"],"methodCalls":[]}`), "Content-Type", "application/json"), 400)
	want(t, "problem", resp["type"], "urn:ietf:params:jmap:error:unknownCapability")
}
