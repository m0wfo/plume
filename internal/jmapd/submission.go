package jmapd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/store"
)

// This file is about sending, as in RFC 8621 sections 6 and 7. A message is sent
// during the call that submits it, and the client hears at once if that fails. So
// there is nothing to remember, and submissions are gone as soon as they have been
// made, which section 7 allows.

// submitTimeout limits how long a call may take to send messages. Clients and
// proxies don't wait much longer.
const submitTimeout = 55 * time.Second

// Sender sends messages, as outbound.Sender does.
type Sender interface {
	Send(ctx context.Context, account *store.Account, address string, raw []byte, recipients []string) error
}

// submitPending marks an email while it is being sent, as RFC 5550 section 5.10
// describes. If plume stops in the middle, it is still there, and says that the
// email may have been sent.
const submitPending store.Keyword = "$submitpending"

// noState is the state of submissions.
const noState = "0"

// identity returns the address of the account, and the ID of the identity that
// stands for it. The ID is also the state, because an identity never changes.
func (c *call) identity() (id, address string, err error) {
	address, err = c.store.Address(c.ctx, c.id)
	sum := sha256.Sum256([]byte(address))
	return "i" + hex.EncodeToString(sum[:13]), address, err
}

func (c *call) identityGet(args getArgs) (any, error) {
	id, address, err := c.identity()
	if err != nil {
		return nil, err
	}
	r := getResponse{AccountID: c.id, State: id}
	wanted := []string{id}
	if args.IDs != nil {
		if wanted, err = uniqueIDs(*args.IDs); err != nil {
			return nil, err
		}
	}
	for _, want := range wanted {
		if want != id {
			r.NotFound = append(r.NotFound, want)
			continue
		}
		o, err := pick(object{
			"id": id, "name": "", "email": address, "replyTo": nil, "bcc": nil, "textSignature": "", "htmlSignature": "", "mayDelete": false,
		}, args.Properties)
		if err != nil {
			return nil, err
		}
		r.List = append(r.List, o)
	}
	return r, nil
}

// unchanged answers a /changes method for something that never changes.
func (c *call) unchanged(args changesArgs, state string) (any, error) {
	if args.Max != nil && *args.Max <= 0 {
		return nil, invalidArguments("maxChanges has to be positive")
	}
	if args.Since != state {
		return nil, errCannotCalculate
	}
	return changesResponse[string]{AccountID: c.id, Old: state, New: state}, nil
}

func (c *call) identityChanges(args changesArgs) (any, error) {
	id, _, err := c.identity()
	if err != nil {
		return nil, err
	}
	return c.unchanged(args, id)
}

// newSetResponse begins the answer to a /set method for something that doesn't
// have the state of the account.
func (c *call) newSetResponse(args setArgs, state string) (setResponse, error) {
	if len(args.Create)+len(args.Update)+len(args.Destroy) > maxObjects {
		return setResponse{}, &methodError{Type: "requestTooLarge"}
	}
	if args.IfInState != nil && *args.IfInState != state {
		return setResponse{}, &methodError{Type: "stateMismatch"}
	}
	return setResponse{
		AccountID:    c.id,
		Old:          state,
		New:          state,
		Created:      make(map[string]object),
		Updated:      make(map[string]any),
		NotCreated:   make(map[string]*setError),
		NotUpdated:   make(map[string]*setError),
		NotDestroyed: make(map[string]*setError),
	}, nil
}

// identitySet refuses all changes, because everyone has one address.
func (c *call) identitySet(args setArgs) (any, error) {
	id, _, err := c.identity()
	if err != nil {
		return nil, err
	}
	r, err := c.newSetResponse(args, id)
	if err != nil {
		return nil, err
	}
	refusal := func(key string) *setError {
		if key != id {
			return &setError{Type: "notFound"}
		}
		return &setError{Type: "forbidden", Description: "Identities can't be changed here"}
	}
	for key := range args.Create {
		r.NotCreated[key] = refusal(id)
	}
	for key := range args.Update {
		r.NotUpdated[key] = refusal(key)
	}
	for _, key := range args.Destroy {
		r.NotDestroyed[key] = refusal(key)
	}
	return r, nil
}

func (c *call) submissionGet(args getArgs) (any, error) {
	r := getResponse{AccountID: c.id, State: noState}
	if args.IDs != nil {
		ids, err := uniqueIDs(*args.IDs)
		if err != nil {
			return nil, err
		}
		r.NotFound = ids
	}
	return r, nil
}

func (c *call) submissionChanges(args changesArgs) (any, error) { return c.unchanged(args, noState) }

func (c *call) submissionQuery(args queryArgs) (any, error) {
	r, err := page([]string{}, args)
	r.AccountID, r.QueryState = c.id, noState
	return r, err
}

func (c *call) submissionQueryChanges(args queryChangesArgs) (any, error) {
	if args.Since != noState {
		return nil, errCannotCalculate
	}
	r := queryChangesResponse{AccountID: c.id, Old: noState, New: noState}
	if args.CalculateTotal {
		r.Total = new(0)
	}
	return r, nil
}

type submissionSetArgs struct {
	setArgs
	OnSuccessUpdate  map[string]map[string]jsontext.Value `json:"onSuccessUpdateEmail"`
	OnSuccessDestroy []string                             `json:"onSuccessDestroyEmail"`
}

// newSubmission asks to send an email.
type newSubmission struct {
	IdentityID string    `json:"identityId"`
	EmailID    string    `json:"emailId"`
	Envelope   *envelope `json:"envelope"`
}

type envelope struct {
	MailFrom envelopeAddress   `json:"mailFrom"`
	RcptTo   []envelopeAddress `json:"rcptTo"`
}

type envelopeAddress struct {
	Email      string              `json:"email"`
	Parameters *map[string]*string `json:"parameters"`
}

func (c *call) submissionSet(args submissionSetArgs) (any, error) {
	r, err := c.newSetResponse(args.setArgs, noState)
	if err != nil {
		return nil, err
	}
	// If the client goes away, the draft still has to be moved once it is sent.
	detached, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), submitTimeout)
	defer cancel()
	sending := *c
	sending.ctx = detached

	sent := make(map[string]string) // the email of each submission, by what the client calls it
	for _, key := range sortedKeys(args.Create) {
		created, emailID, err := sending.submit(args.Create[key])
		if err != nil {
			r.NotCreated[key] = c.setFailure(err)
			continue
		}
		id := created["id"].(string)
		c.created[key] = id
		r.Created[key] = created
		sent["#"+key] = emailID
	}
	for key := range args.Update {
		r.NotUpdated[key] = &setError{Type: "notFound"}
	}
	for _, key := range args.Destroy {
		r.NotDestroyed[key] = &setError{Type: "notFound"}
	}

	after := setArgs{accountArg: args.accountArg, Update: make(map[string]map[string]jsontext.Value)}
	for _, key := range sortedKeys(args.OnSuccessUpdate) {
		if email, ok := sent[key]; ok {
			if after.Update[email] == nil {
				after.Update[email] = make(map[string]jsontext.Value)
			}
			maps.Copy(after.Update[email], args.OnSuccessUpdate[key])
		}
	}
	for _, key := range args.OnSuccessDestroy {
		if email, ok := sent[key]; ok && !slices.Contains(after.Destroy, email) {
			after.Destroy = append(after.Destroy, email)
		}
	}
	if len(after.Update)+len(after.Destroy) > 0 {
		// Sending may have used up the time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), time.Minute)
		defer cancel()
		changing := *c
		changing.ctx = ctx
		c.implicit = &implicitCall{name: "Email/set"}
		c.implicit.result, c.implicit.err = changing.emailSet(after)
	}
	return r, nil
}

// submit sends one email. It returns the submission, and the ID of the email.
func (c *call) submit(raw jsontext.Value) (created object, emailID string, err error) {
	var n newSubmission
	if err := json.Unmarshal(raw, &n, json.RejectUnknownMembers(true)); err != nil {
		return nil, "", &setError{Type: "invalidProperties", Description: err.Error()}
	}
	identity, address, err := c.identity()
	if err != nil {
		return nil, "", err
	}
	if n.IdentityID != identity {
		return nil, "", invalidProperty("identityId", "there is no such identity")
	}
	emails, _, err := c.emails([]store.EmailID{store.EmailID(c.realID(n.EmailID))})
	if err != nil {
		return nil, "", err
	} else if len(emails) == 0 {
		return nil, "", invalidProperty("emailId", "there is no such email")
	}
	email := emails[0]
	data, err := readBlob(c.ctx, c.account, string(email.Blob))
	if err != nil {
		return nil, "", err
	}

	created = object{
		"id": "s" + strings.ToLower(rand.Text()), "threadId": email.Thread, "sendAt": time.Now().UTC().Format(time.RFC3339),
		"undoStatus": "final", "deliveryStatus": nil, "dsnBlobIds": []string{}, "mdnBlobIds": []string{},
	}
	if n.Envelope == nil {
		n.Envelope = defaultEnvelope(data, address)
		created["envelope"] = n.Envelope
	}
	if !strings.EqualFold(n.Envelope.MailFrom.Email, address) {
		return nil, "", &setError{Type: "forbiddenMailFrom", Description: "The sender has to be " + address}
	}
	recipients := make([]string, len(n.Envelope.RcptTo))
	for i, to := range n.Envelope.RcptTo {
		recipients[i] = to.Email
	}
	for _, a := range append(n.Envelope.RcptTo, n.Envelope.MailFrom) {
		if a.Parameters != nil && len(*a.Parameters) > 0 {
			return nil, "", invalidProperty("envelope", "parameters are not supported")
		}
	}
	if err := c.sendMarked(email, address, data, recipients); err != nil {
		return nil, "", err
	}
	return created, string(email.ID), nil
}

// sendMarked sends an email that is marked with submitPending in the meantime.
func (c *call) sendMarked(email store.Email, address string, data []byte, recipients []string) error {
	// The time to send may be over when the mark has to go.
	unmark := func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), time.Minute)
		defer cancel()
		results, err := c.account.Update(ctx, []store.EmailUpdate{{ID: email.ID, RemoveKeywords: []store.Keyword{submitPending}}})
		if err == nil {
			err = results[0].Err
		}
		if err != nil && !errors.Is(err, store.ErrNoEmail) {
			c.log.Error("can't unmark an email that was being sent", "account", c.id, "email", email.ID, "err", err)
		}
	}
	if slices.Contains(email.Keywords, submitPending) {
		// Only the user can decide whether once too often is better than never.
		unmark()
		return &setError{Type: "forbiddenToSend", Description: "This message may have been sent already, because sending it was interrupted. To send it anyway, try again"}
	}
	// If someone else is sending it at the same time, only one of them gets through.
	results, err := c.account.Update(c.ctx, []store.EmailUpdate{{
		ID: email.ID, IfUnchangedSince: email.Changed, HideDeleted: true, AddKeywords: []store.Keyword{submitPending},
	}})
	if err == nil {
		err = results[0].Err
	}
	if errors.Is(err, store.ErrChanged) {
		return &setError{Type: "serverFail", Description: "The message has just been changed. Try again"}
	} else if err != nil {
		return err
	}
	defer unmark()
	return submitError(c.options.Sender.Send(c.ctx, c.account, address, data, recipients))
}

// defaultEnvelope sends a message to everyone that its header names.
func defaultEnvelope(data []byte, address string) *envelope {
	header := message.Parse(data).Header
	e := &envelope{MailFrom: envelopeAddress{Email: address}, RcptTo: []envelopeAddress{}}
	for _, name := range []string{"To", "Cc", "Bcc"} {
		for _, value := range header.All(name) {
			for _, a := range message.Addresses(value) {
				if a.Email != "" && !slices.ContainsFunc(e.RcptTo, func(to envelopeAddress) bool { return strings.EqualFold(to.Email, a.Email) }) {
					e.RcptTo = append(e.RcptTo, envelopeAddress{Email: a.Email})
				}
			}
		}
	}
	return e
}

// submitError turns an error of a Sender into one about a submission.
func submitError(err error) error {
	var failure *outbound.Error
	if !errors.As(err, &failure) {
		return err
	}
	e := &setError{Description: failure.Detail}
	switch failure.Reason {
	case outbound.ForbiddenFrom:
		e.Type = "forbiddenFrom"
	case outbound.NoRecipients:
		e.Type = "noRecipients"
	case outbound.TooManyRecipients:
		e.Type, e.MaxRecipients = "tooManyRecipients", outbound.MaxRecipients
	case outbound.InvalidRecipients:
		e.Type, e.InvalidRecipients = "invalidRecipients", failure.Addresses
	case outbound.TooLarge:
		e.Type, e.MaxSize = "tooLarge", outbound.MaxMessageBytes
	case outbound.Rejected:
		e.Type = "forbiddenToSend"
	default:
		e.Type = "serverFail"
	}
	return e
}
