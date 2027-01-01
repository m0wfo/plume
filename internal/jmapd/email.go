package jmapd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

var (
	metadataProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt"}
	// envelopeProperties are the header fields that the store keeps.
	envelopeProperties = []string{"messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt"}
	// contentProperties need the raw message, apart from the first two.
	contentProperties = []string{"hasAttachment", "preview", "bodyValues", "textBody", "htmlBody", "attachments"}

	defaultProperties      = slices.Concat(metadataProperties, envelopeProperties, contentProperties)
	defaultParseProperties = slices.Concat(envelopeProperties, contentProperties)
	defaultBodyProperties  = []string{"partId", "blobId", "size", "name", "type", "charset", "disposition", "cid", "language", "location"}
)

// bodyArgs say what to return of an email's content.
type bodyArgs struct {
	BodyProperties *[]string `json:"bodyProperties"`
	FetchText      bool      `json:"fetchTextBodyValues"`
	FetchHTML      bool      `json:"fetchHTMLBodyValues"`
	FetchAll       bool      `json:"fetchAllBodyValues"`
	MaxBytes       int       `json:"maxBodyValueBytes"`
}

func (a bodyArgs) check() error {
	if a.MaxBytes < 0 {
		return invalidArguments("maxBodyValueBytes can't be negative")
	}
	if a.BodyProperties != nil {
		for _, name := range *a.BodyProperties {
			if strings.HasPrefix(name, "header:") {
				if _, err := parseHeaderProperty(name); err != nil {
					return err
				}
			} else if name != "headers" && name != "subParts" && !slices.Contains(defaultBodyProperties, name) {
				return invalidArguments("there is no body property %s", name)
			}
		}
	}
	return nil
}

func (a bodyArgs) properties() []string {
	if a.BodyProperties != nil {
		return *a.BodyProperties
	}
	return defaultBodyProperties
}

// checkProperties returns an error if an email has no such property.
func checkProperties(properties []string) error {
	for _, name := range properties {
		if strings.HasPrefix(name, "header:") {
			if _, err := parseHeaderProperty(name); err != nil {
				return err
			}
		} else if name != "headers" && name != "bodyStructure" && !slices.Contains(defaultProperties, name) {
			return invalidArguments("there is no property %s", name)
		}
	}
	return nil
}

// shown leaves out what JMAP clients must not see: emails that are marked \Deleted
// in each of their mailboxes, and for others, the mailboxes where they are.
func shown(emails []store.Email) []store.Email {
	var list []store.Email
	for _, email := range emails {
		if email.Placements = email.Shown(); len(email.Placements) > 0 {
			list = append(list, email)
		}
	}
	return list
}

// emails returns the emails that exist for the client.
func (c *call) emails(ids []store.EmailID) ([]store.Email, store.State, error) {
	emails, state, err := c.account.Emails(c.ctx, ids)
	return shown(emails), state, err
}

func (c *call) emailGet(args struct {
	getArgs
	bodyArgs
}) (any, error) {
	if args.IDs == nil {
		return nil, &methodError{Type: "requestTooLarge", Description: "ids is required"}
	}
	ids, err := uniqueIDs(*args.IDs)
	if err != nil {
		return nil, err
	}
	properties := defaultProperties
	if args.Properties != nil {
		properties = append([]string{"id"}, *args.Properties...)
	}
	if err := errors.Join(checkProperties(properties), args.check()); err != nil {
		return nil, err
	}
	wanted := make([]store.EmailID, len(ids))
	for i, id := range ids {
		wanted[i] = store.EmailID(c.realID(id))
	}
	emails, state, err := c.emails(wanted)
	if err != nil {
		return nil, err
	}
	r := getResponse{AccountID: c.id, State: stateString(state)}
	found := make(map[store.EmailID]bool)
	for _, email := range emails {
		o, err := c.emailObject(email, properties, args.bodyArgs)
		if err != nil {
			return nil, err
		}
		found[email.ID] = true
		r.List = append(r.List, o)
	}
	for _, id := range wanted {
		if !found[id] {
			r.NotFound = append(r.NotFound, string(id))
		}
	}
	return r, nil
}

// parsed is a raw message that was taken apart.
type parsed struct {
	blobID string
	root   *message.Part
}

// readEmail reads the raw message of an email.
func readEmail(c *call, email store.Email) (parsed, error) {
	r, err := c.account.Raw(c.ctx, email.ID)
	if err != nil {
		return parsed{}, err
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil {
		return parsed{}, err
	}
	return parsed{string(email.Blob), message.Parse(raw)}, nil
}

// emailObject returns some properties of an email. It reads the raw message only
// if the store doesn't have all of them.
func (c *call) emailObject(email store.Email, properties []string, body bodyArgs) (object, error) {
	needsRaw := slices.ContainsFunc(properties, func(name string) bool {
		switch {
		case slices.Contains(metadataProperties, name):
			return false
		case slices.Contains(envelopeProperties, name):
			return email.Envelope.TooLarge
		case name == "hasAttachment" || name == "preview":
			return email.Content.Parser == 0
		case name == "bodyValues":
			return body.FetchText || body.FetchHTML || body.FetchAll
		}
		return true
	})
	envelope, content := email.Envelope, email.Content
	var m parsed
	if needsRaw {
		var err error
		if m, err = readEmail(c, email); err != nil {
			return nil, err
		}
		if envelope.TooLarge {
			envelope = store.ParseEnvelope(m.root)
		}
		if content.Parser == 0 {
			content = store.Content{Preview: m.root.Preview(), HasAttachment: m.root.HasAttachment()}
		}
	}
	o := make(object)
	for _, name := range properties {
		switch name {
		case "id":
			o[name] = email.ID
		case "blobId":
			o[name] = email.Blob
		case "threadId":
			o[name] = email.Thread
		case "mailboxIds":
			ids := make(map[store.MailboxID]bool)
			for _, p := range email.Placements {
				ids[p.Mailbox] = true
			}
			o[name] = ids
		case "keywords":
			keywords := make(map[store.Keyword]bool)
			for _, k := range email.Keywords {
				keywords[k] = true
			}
			o[name] = keywords
		case "size":
			o[name] = email.Size
		case "receivedAt":
			o[name] = email.ReceivedAt.UTC().Format(time.RFC3339)
		default:
			o[name] = messageProperty(m, envelope, content, name, body)
		}
	}
	return o, nil
}

// messageProperty returns a property that comes from the message itself.
func messageProperty(m parsed, e store.Envelope, content store.Content, name string, body bodyArgs) any {
	switch name {
	case "messageId":
		return listOrNull(e.MessageID)
	case "inReplyTo":
		return listOrNull(e.InReplyTo)
	case "references":
		return listOrNull(e.References)
	case "sender":
		return addressObjects(e.Sender)
	case "from":
		return addressObjects(e.From)
	case "to":
		return addressObjects(e.To)
	case "cc":
		return addressObjects(e.CC)
	case "bcc":
		return addressObjects(e.BCC)
	case "replyTo":
		return addressObjects(e.ReplyTo)
	case "subject":
		return orNull(e.Subject)
	case "sentAt":
		return dateOrNull(e.SentAt)
	case "hasAttachment":
		return content.HasAttachment
	case "preview":
		return content.Preview
	case "headers":
		return headerObjects(m.root.Header)
	case "bodyStructure":
		return m.partObject(m.root, body.properties(), true)
	case "bodyValues":
		return m.bodyValues(body)
	case "textBody", "htmlBody", "attachments":
		text, html, attachments := m.root.Bodies()
		parts := map[string][]*message.Part{"textBody": text, "htmlBody": html, "attachments": attachments}[name]
		list := []object{}
		for _, part := range parts {
			list = append(list, m.partObject(part, body.properties(), false))
		}
		return list
	}
	p, _ := parseHeaderProperty(name) // it was checked before
	return p.value(m.root.Header)
}

func listOrNull(list []string) any {
	if list == nil {
		return nil
	}
	return list
}

func dateOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Format(time.RFC3339)
}

func addressObjects(addresses []store.Address) any {
	if addresses == nil {
		return nil
	}
	list := make([]object, len(addresses))
	for i, a := range addresses {
		list[i] = object{"name": orNull(a.Name), "email": a.Email}
	}
	return list
}

func headerObjects(h message.Header) []object {
	list := make([]object, len(h))
	for i, field := range h {
		list[i] = object{"name": field.Name, "value": message.Raw(field.Value)}
	}
	return list
}

// partObject returns some properties of a part. With inside, it also has the parts
// in it.
func (m parsed) partObject(p *message.Part, properties []string, inside bool) object {
	o := make(object)
	multipart := p.IsMultipart()
	for _, name := range properties {
		switch name {
		case "partId":
			o[name] = orNull(p.ID)
		case "blobId":
			o[name] = nil
			if !multipart {
				o[name] = m.blobID + "-" + p.ID
			}
		case "size":
			content, _ := p.Content()
			o[name] = len(content)
		case "name":
			o[name] = orNull(p.Name)
		case "type":
			o[name] = p.Type
		case "charset":
			o[name] = orNull(p.Charset)
		case "disposition":
			o[name] = orNull(p.Disposition)
		case "cid":
			o[name] = orNull(p.CID)
		case "language":
			o[name] = listOrNull(p.Language)
		case "location":
			o[name] = orNull(p.Location)
		case "headers":
			o[name] = headerObjects(p.Header)
		case "subParts":
			o[name] = nil
		default:
			h, _ := parseHeaderProperty(name) // it was checked before
			o[name] = h.value(p.Header)
		}
	}
	if multipart && (inside || slices.Contains(properties, "subParts")) {
		parts := []object{}
		for _, child := range p.Parts {
			parts = append(parts, m.partObject(child, properties, inside))
		}
		o["subParts"] = parts
	}
	return o
}

func (m parsed) bodyValues(args bodyArgs) object {
	values := make(object)
	if m.root == nil {
		return values
	}
	var parts []*message.Part
	text, html, _ := m.root.Bodies()
	if args.FetchText || args.FetchAll {
		parts = append(parts, text...)
	}
	if args.FetchHTML || args.FetchAll {
		parts = append(parts, html...)
	}
	if args.FetchAll {
		m.root.Walk(func(p *message.Part) { parts = append(parts, p) })
	}
	for _, p := range parts {
		if _, ok := values[p.ID]; ok || !strings.HasPrefix(p.Type, "text/") {
			continue
		}
		value, ok := p.Text()
		short := truncate(value, args.MaxBytes, p.Type == "text/html")
		values[p.ID] = object{"value": short, "isEncodingProblem": !ok, "isTruncated": len(short) < len(value)}
	}
	return values
}

// truncate shortens text to at most limit bytes, if there is a limit, without
// cutting through a character or an HTML tag.
func truncate(text string, limit int, html bool) string {
	if limit == 0 || len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	text = text[:limit]
	if open := strings.LastIndexByte(text, '<'); html && open > strings.LastIndexByte(text, '>') {
		text = text[:open]
	}
	return text
}

func (c *call) emailChanges(args changesArgs) (any, error) {
	_, r, err := listChanges(c, args, c.account.EmailChanges)
	return r, err
}

func (c *call) emailParse(args struct {
	accountArg
	bodyArgs
	BlobIDs    []string  `json:"blobIds"`
	Properties *[]string `json:"properties"`
}) (any, error) {
	ids, err := uniqueIDs(args.BlobIDs)
	if err != nil {
		return nil, err
	}
	properties := defaultParseProperties
	if args.Properties != nil {
		properties = *args.Properties
	}
	if err := errors.Join(checkProperties(properties), args.check()); err != nil {
		return nil, err
	}
	r := struct {
		AccountID   store.AccountID   `json:"accountId"`
		Parsed      map[string]object `json:"parsed"`
		NotParsable []string          `json:"notParsable"`
		NotFound    []string          `json:"notFound"`
	}{AccountID: c.id, Parsed: make(map[string]object)}
	for _, id := range ids {
		raw, err := readBlob(c.ctx, c.account, id)
		if errors.Is(err, store.ErrNoBlob) {
			r.NotFound = append(r.NotFound, id)
			continue
		} else if err != nil {
			return nil, err
		}
		m := parsed{id, message.Parse(raw)}
		if len(m.root.Header) == 0 {
			r.NotParsable = append(r.NotParsable, id)
			continue
		}
		envelope := store.ParseEnvelope(m.root)
		content := store.Content{Preview: m.root.Preview(), HasAttachment: m.root.HasAttachment()}
		o := make(object)
		for _, name := range properties {
			switch {
			case name == "blobId":
				o[name] = id
			case name == "size":
				o[name] = len(raw)
			case slices.Contains(metadataProperties, name):
				o[name] = nil // it isn't a stored email
			default:
				o[name] = messageProperty(m, envelope, content, name, args.bodyArgs)
			}
		}
		r.Parsed[id] = o
	}
	return r, nil
}

func (c *call) emailImport(args struct {
	accountArg
	IfInState *string                   `json:"ifInState"`
	Emails    map[string]jsontext.Value `json:"emails"`
}) (any, error) {
	set, err := c.beginSet(args.IfInState, len(args.Emails))
	if err != nil {
		return nil, err
	}
	for _, key := range sortedKeys(args.Emails) {
		email, err := c.importEmail(args.Emails[key])
		if err != nil {
			set.NotCreated[key] = c.setFailure(err)
			continue
		}
		c.created[key] = string(email.ID)
		set.Created[key] = createdEmail(email)
	}
	err = c.endSet(&set)
	return object{
		"accountId": c.id, "oldState": set.Old, "newState": set.New, "created": set.Created, "notCreated": set.NotCreated,
	}, err
}

func (c *call) importEmail(raw jsontext.Value) (store.Email, error) {
	var args struct {
		BlobID     string          `json:"blobId"`
		MailboxIDs map[string]bool `json:"mailboxIds"`
		Keywords   map[string]bool `json:"keywords"`
		ReceivedAt time.Time       `json:"receivedAt"`
	}
	if err := json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)); err != nil {
		return store.Email{}, &setError{Type: "invalidProperties", Description: err.Error()}
	}
	n := store.NewEmail{ReceivedAt: args.ReceivedAt}
	var err error
	if n.Mailboxes, err = c.mailboxIDs(args.MailboxIDs); err != nil {
		return store.Email{}, err
	}
	if n.Keywords, err = keywordList(args.Keywords); err != nil {
		return store.Email{}, err
	}
	n.Message, err = readBlob(c.ctx, c.account, args.BlobID)
	if errors.Is(err, store.ErrNoBlob) {
		return store.Email{}, invalidProperty("blobId", "there is no such blob")
	} else if err != nil {
		return store.Email{}, err
	}
	header := message.Parse(n.Message).Header
	if len(header) == 0 {
		return store.Email{}, &setError{Type: "invalidEmail", Description: "This is not an email"}
	}
	// The newest Received field is on top, and ends with the time.
	if received := header.All("Received"); n.ReceivedAt.IsZero() && len(received) > 0 {
		n.ReceivedAt = message.Date(received[0][strings.LastIndexByte(received[0], ';')+1:])
	}
	return c.addEmail(n)
}

// addEmail stores an email.
func (c *call) addEmail(n store.NewEmail) (store.Email, error) {
	if int64(len(n.Message)) > c.options.MaxMessageBytes {
		return store.Email{}, &setError{Type: "tooLarge"}
	}
	email, err := c.account.Add(c.ctx, n)
	if errors.Is(err, store.ErrNoMailbox) {
		err = invalidProperty("mailboxIds", "there is no such mailbox")
	}
	return email, err
}

func createdEmail(e store.Email) object {
	return object{"id": e.ID, "blobId": e.Blob, "threadId": e.Thread, "size": e.Size}
}

// mailboxIDs checks the mailboxes that an email is to be in.
func (c *call) mailboxIDs(set map[string]bool) ([]store.MailboxID, error) {
	var ids []store.MailboxID
	for _, key := range sortedKeys(set) {
		if !set[key] {
			return nil, invalidProperty("mailboxIds", "all values have to be true")
		}
		if id := store.MailboxID(c.realID(key)); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, invalidProperty("mailboxIds", "an email has to be in a mailbox")
	}
	return ids, nil
}

func keywordList(set map[string]bool) ([]store.Keyword, error) {
	var keywords []store.Keyword
	for _, key := range sortedKeys(set) {
		if !set[key] {
			return nil, invalidProperty("keywords", "all values have to be true")
		}
		if !validKeyword(key) {
			return nil, invalidProperty("keywords", "%q can't be a keyword", key)
		}
		keywords = append(keywords, store.Keyword(key))
	}
	return keywords, nil
}

// validKeyword allows what RFC 8621 does, which IMAP can use as a flag too.
func validKeyword(k string) bool {
	return k != "" && len(k) <= 255 && !strings.ContainsFunc(k, func(r rune) bool {
		return r <= ' ' || r > '~' || strings.ContainsRune(`(){]%*"\`, r)
	})
}
