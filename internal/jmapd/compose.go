package jmapd

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"mime"
	"mime/quotedprintable"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

// newEmail is an email to create. Header fields are separate.
type newEmail struct {
	MailboxIDs    map[string]bool     `json:"mailboxIds"`
	Keywords      map[string]bool     `json:"keywords"`
	ReceivedAt    time.Time           `json:"receivedAt"`
	BodyStructure *newPart            `json:"bodyStructure"`
	BodyValues    map[string]newValue `json:"bodyValues"`
	TextBody      []*newPart          `json:"textBody"`
	HTMLBody      []*newPart          `json:"htmlBody"`
	Attachments   []*newPart          `json:"attachments"`

	Other map[string]jsontext.Value `json:",embed"`
}

type newValue struct {
	Value     string `json:"value"`
	Problem   bool   `json:"isEncodingProblem"`
	Truncated bool   `json:"isTruncated"`
}

// newPart is a part of an email to create.
type newPart struct {
	PartID      *string    `json:"partId"`
	BlobID      *string    `json:"blobId"`
	Size        int64      `json:"size"` // ignored
	Name        string     `json:"name"`
	Type        string     `json:"type"`
	Charset     *string    `json:"charset"`
	Disposition string     `json:"disposition"`
	CID         string     `json:"cid"`
	Language    []string   `json:"language"`
	Location    string     `json:"location"`
	SubParts    []*newPart `json:"subParts"`

	Other map[string]jsontext.Value `json:",embed"`
}

// headerNames are the properties that stand for a header field.
var headerNames = map[string]string{
	"messageId":  "header:Message-ID:asMessageIds",
	"inReplyTo":  "header:In-Reply-To:asMessageIds",
	"references": "header:References:asMessageIds",
	"sender":     "header:Sender:asAddresses",
	"from":       "header:From:asAddresses",
	"to":         "header:To:asAddresses",
	"cc":         "header:Cc:asAddresses",
	"bcc":        "header:Bcc:asAddresses",
	"replyTo":    "header:Reply-To:asAddresses",
	"subject":    "header:Subject:asText",
	"sentAt":     "header:Date:asDate",
}

// createEmail writes a message and stores it.
func (c *call) createEmail(raw jsontext.Value) (store.Email, error) {
	var e newEmail
	if err := json.Unmarshal(raw, &e); err != nil {
		return store.Email{}, &setError{Type: "invalidProperties", Description: err.Error()}
	}
	n := store.NewEmail{ReceivedAt: e.ReceivedAt}
	var err error
	if n.Mailboxes, err = c.mailboxIDs(e.MailboxIDs); err != nil {
		return store.Email{}, err
	}
	if n.Keywords, err = keywordList(e.Keywords); err != nil {
		return store.Email{}, err
	}
	if n.Message, err = c.compose(e); err != nil {
		return store.Email{}, err
	}
	return c.addEmail(n)
}

func (c *call) compose(e newEmail) ([]byte, error) {
	root, err := e.structure()
	if err != nil {
		return nil, err
	}
	w := &composer{call: c, values: e.BodyValues}
	fields, err := headerFields(e.Other, false)
	if err != nil {
		return nil, err
	}
	rootFields, err := headerFields(root.Other, true)
	if err != nil {
		return nil, err
	}
	has := func(name string) bool {
		return slices.ContainsFunc(fields, func(f message.Field) bool { return strings.EqualFold(f.Name, name) })
	}
	for _, f := range rootFields {
		if has(f.Name) {
			return nil, invalidProperty("bodyStructure", "%s is there twice", f.Name)
		}
	}
	if !has("Date") {
		fields = append(fields, message.Field{Name: "Date", Value: " " + time.Now().UTC().Format(time.RFC1123Z)})
	}
	if !has("Message-ID") {
		fields = append(fields, message.Field{Name: "Message-ID", Value: " <" + rand.Text() + "@" + c.domain() + ">"})
	}
	fields = append(fields, message.Field{Name: "MIME-Version", Value: " 1.0"})
	w.fields(fields)
	if err := w.part(root, 0); err != nil {
		return nil, err
	}
	if len(w.missing) > 0 {
		return nil, &setError{Type: "blobNotFound", NotFound: w.missing}
	}
	return w.out.Bytes(), nil
}

// domain returns what comes after the @ in message IDs.
func (c *call) domain() string {
	if _, domain, ok := strings.Cut(c.name, "@"); ok && domain != "" && !strings.ContainsAny(domain, "<>@ \t\r\n") {
		return domain
	}
	return "localhost"
}

// structure returns the parts of the email, which the client can give as a tree or
// as lists.
func (e newEmail) structure() (*newPart, error) {
	if e.BodyStructure != nil {
		if e.TextBody != nil || e.HTMLBody != nil || e.Attachments != nil {
			return nil, invalidProperty("bodyStructure", "it can't be there together with textBody, htmlBody or attachments")
		}
		return e.BodyStructure, nil
	}
	var text, html *newPart
	for _, list := range []struct {
		name, mediaType string
		parts           []*newPart
		to              **newPart
	}{{"textBody", "text/plain", e.TextBody, &text}, {"htmlBody", "text/html", e.HTMLBody, &html}} {
		if list.parts == nil {
			continue
		}
		if len(list.parts) != 1 || list.parts[0] == nil {
			return nil, invalidProperty(list.name, "it has to have one part")
		}
		part := list.parts[0]
		if part.Type == "" {
			part.Type = list.mediaType
		}
		if !strings.EqualFold(part.Type, list.mediaType) {
			return nil, invalidProperty(list.name, "it has to be %s", list.mediaType)
		}
		*list.to = part
	}
	var related, attached []*newPart
	for _, part := range e.Attachments {
		if part == nil {
			return nil, invalidProperty("attachments", "a part is null")
		}
		if html != nil && part.CID != "" && strings.EqualFold(part.Disposition, "inline") {
			related = append(related, part) // the HTML shows it
			continue
		}
		part.Disposition = cmp.Or(part.Disposition, "attachment")
		attached = append(attached, part)
	}

	group := func(kind string, parts ...*newPart) *newPart {
		parts = slices.DeleteFunc(parts, func(p *newPart) bool { return p == nil })
		if len(parts) == 1 {
			return parts[0]
		}
		return &newPart{Type: "multipart/" + kind, SubParts: parts}
	}
	if len(related) > 0 {
		html = group("related", append([]*newPart{html}, related...)...)
	}
	var body *newPart
	if text != nil || html != nil {
		body = group("alternative", text, html)
	}
	if body == nil && len(attached) == 0 {
		return &newPart{Type: "text/plain"}, nil
	}
	return group("mixed", append([]*newPart{body}, attached...)...), nil
}

// ownFields are the header fields that come from other properties.
var ownFields = []string{
	"mime-version", "content-type", "content-transfer-encoding", "content-disposition", "content-id", "content-language", "content-location",
}

// headerFields turns properties into header fields. Only those of a part can begin
// with Content-.
func headerFields(properties map[string]jsontext.Value, ofPart bool) ([]message.Field, error) {
	var fields []message.Field
	for _, property := range sortedKeys(properties) {
		name := property
		if !ofPart {
			name = cmp.Or(headerNames[property], property)
		}
		if !strings.HasPrefix(name, "header:") {
			return nil, invalidProperty(property, "it can't be set")
		}
		p, err := parseHeaderProperty(name)
		if err != nil {
			return nil, invalidProperty(property, "%v", err)
		}
		lower := strings.ToLower(p.name)
		if slices.Contains(ownFields, lower) || !ofPart && strings.HasPrefix(lower, "content-") {
			return nil, invalidProperty(property, "it can't be set")
		}
		if slices.ContainsFunc(fields, func(f message.Field) bool { return strings.EqualFold(f.Name, p.name) }) {
			return nil, invalidProperty(property, "%s is there twice", p.name)
		}
		values := []jsontext.Value{properties[property]}
		if p.all {
			if err := json.Unmarshal(properties[property], &values); err != nil {
				return nil, invalidProperty(property, "%v", err)
			}
		}
		for _, v := range values {
			if v.Kind() == 'n' {
				continue
			}
			value, err := p.write(v)
			if err != nil {
				return nil, invalidProperty(property, "%v", err)
			}
			fields = append(fields, message.Field{Name: p.name, Value: value})
		}
	}
	return fields, nil
}

type addressValue struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// write returns what follows the colon.
func (p headerProperty) write(v jsontext.Value) (string, error) {
	switch p.form {
	case "asText":
		var text string
		if err := json.Unmarshal(v, &text); err != nil {
			return "", err
		}
		return writeText(text)
	case "asAddresses":
		var addresses []addressValue
		if err := json.Unmarshal(v, &addresses); err != nil {
			return "", err
		}
		return writeAddresses(addresses)
	case "asGroupedAddresses":
		var groups []struct {
			Name      *string        `json:"name"`
			Addresses []addressValue `json:"addresses"`
		}
		if err := json.Unmarshal(v, &groups); err != nil {
			return "", err
		}
		var out strings.Builder
		for i, g := range groups {
			addresses, err := writeAddresses(g.Addresses)
			if err != nil {
				return "", err
			}
			if g.Name != nil {
				name, err := writePhrase(*g.Name)
				if err != nil {
					return "", err
				}
				addresses = " " + name + ":" + addresses + ";"
			}
			if i > 0 {
				out.WriteString(",\r\n")
			}
			out.WriteString(addresses)
		}
		return out.String(), nil
	case "asMessageIds", "asURLs":
		var items []string
		if err := json.Unmarshal(v, &items); err != nil {
			return "", err
		}
		for i, item := range items {
			if item == "" || strings.ContainsAny(item, "<> \t") || hasControl(item) {
				return "", fmt.Errorf("%q can't be there", item)
			}
			items[i] = " <" + item + ">"
		}
		if p.form == "asURLs" {
			return strings.Join(items, ",\r\n"), nil
		}
		return strings.Join(items, "\r\n"), nil
	case "asDate":
		var t time.Time
		if err := json.Unmarshal(v, &t); err != nil {
			return "", err
		}
		return " " + t.Format(time.RFC1123Z), nil
	}
	var raw string
	if err := json.Unmarshal(v, &raw); err != nil {
		return "", err
	}
	// A line break must not begin another field, or the body.
	lines := strings.Split(raw, "\r\n")
	for i, line := range lines {
		if hasControl(line) || i > 0 && (strings.TrimSpace(line) == "" || line[0] != ' ' && line[0] != '\t') {
			return "", errors.New("it isn't a valid field value")
		}
	}
	return raw, nil
}

// hasControl reports whether text has control characters other than tabs.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f })
}

// maxLine is how long a header line should be at most.
const maxLine = 76

// writeText writes text, with encoded words if it needs them.
func writeText(text string) (string, error) {
	if hasControl(text) {
		return "", errors.New("it can't have line breaks or control characters")
	}
	// Encoded words also keep spaces that would get lost, and text that only looks
	// like an encoded word.
	plain := !strings.Contains(text, "=?") && strings.Join(strings.Fields(text), " ") == text &&
		!strings.ContainsFunc(text, func(r rune) bool { return r > '~' }) &&
		!slices.ContainsFunc(strings.Fields(text), func(word string) bool { return len(word) > maxLine })
	if plain {
		return foldWords(strings.Fields(text)), nil
	}
	return foldWords(encodeWords(text)), nil
}

// encodeWords writes all of the text as encoded words (RFC 2047). Spaces between
// those don't count, so each has to have its own.
func encodeWords(text string) []string {
	const size = 45 // bytes that fit in one word
	var words []string
	for text != "" {
		n := min(size, len(text))
		for n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		words = append(words, "=?utf-8?B?"+base64.StdEncoding.EncodeToString([]byte(text[:n]))+"?=")
		text = text[n:]
	}
	return words
}

// foldWords puts words on lines that aren't too long, each after a space.
func foldWords(words []string) string {
	var out strings.Builder
	line := 20 // at least as long as most names
	for _, word := range words {
		if line+1+len(word) > maxLine && out.Len() > 0 {
			out.WriteString("\r\n")
			line = 0
		}
		out.WriteString(" " + word)
		line += 1 + len(word)
	}
	return out.String()
}

// writePhrase writes the name of a person or a group.
func writePhrase(name string) (string, error) {
	if hasControl(name) {
		return "", errors.New("a name can't have line breaks or control characters")
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r > '~' }) || strings.Contains(name, "=?") || len(name) > maxLine {
		return strings.Join(encodeWords(name), "\r\n "), nil
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`, nil
}

func writeAddresses(addresses []addressValue) (string, error) {
	lines := make([]string, len(addresses))
	for i, a := range addresses {
		if strings.ContainsAny(a.Email, "<>, \t") || hasControl(a.Email) {
			return "", fmt.Errorf("%q isn't an address", a.Email)
		}
		lines[i] = " <" + a.Email + ">"
		if a.Name != "" {
			name, err := writePhrase(a.Name)
			if err != nil {
				return "", err
			}
			lines[i] = " " + name + lines[i]
		}
	}
	return strings.Join(lines, ",\r\n"), nil
}

// composer writes a message.
type composer struct {
	*call
	out     bytes.Buffer
	values  map[string]newValue
	missing []string // blobs
}

func (w *composer) fields(fields []message.Field) {
	for _, f := range fields {
		w.out.WriteString(f.Name + ":" + f.Value + "\r\n")
	}
}

const maxPartDepth = 20

// part writes a part: its header, an empty line and its content.
func (w *composer) part(p *newPart, depth int) error {
	invalid := func(format string, args ...any) error { return invalidProperty("bodyStructure", format, args...) }
	if p == nil || depth > maxPartDepth {
		return invalid("the parts are null or nested too deep")
	}
	if int64(w.out.Len()) > w.options.MaxMessageBytes {
		return &setError{Type: "tooLarge"}
	}
	mediaType := strings.ToLower(cmp.Or(p.Type, "text/plain"))
	if _, _, err := mime.ParseMediaType(mediaType); err != nil || strings.Count(mediaType, "/") != 1 || strings.Contains(mediaType, ";") {
		return invalid("%q isn't a type", p.Type)
	}

	// Find out what the content is.
	params := make(map[string]string)
	var content []byte
	encoding := ""
	multipart := strings.HasPrefix(mediaType, "multipart/")
	switch {
	case multipart:
		if p.PartID != nil || p.BlobID != nil {
			return invalid("a multipart can't have content")
		}
		params["boundary"] = rand.Text()
	case p.SubParts != nil:
		return invalid("only a multipart can have parts")
	case p.PartID != nil && p.BlobID != nil:
		return invalid("a part can't have a partId and a blobId")
	case p.BlobID != nil:
		data, err := readBlob(w.ctx, w.account, *p.BlobID)
		if errors.Is(err, store.ErrNoBlob) {
			if !slices.Contains(w.missing, *p.BlobID) {
				w.missing = append(w.missing, *p.BlobID)
			}
			return nil
		} else if err != nil {
			return err
		}
		if p.Charset != nil {
			params["charset"] = *p.Charset
		}
		content, encoding = encodeBase64(data), "base64"
		if strings.HasPrefix(mediaType, "message/") && isLines(data) {
			content, encoding = data, "8bit" // base64 isn't allowed here
		}
	default:
		var value newValue
		if p.PartID != nil {
			var ok bool
			if value, ok = w.values[*p.PartID]; !ok {
				return invalidProperty("bodyValues", "there is no part %s", *p.PartID)
			}
		}
		if value.Problem || value.Truncated {
			return invalidProperty("bodyValues", "isEncodingProblem and isTruncated have to be false")
		}
		if p.Charset != nil {
			return invalid("the charset of a bodyValue can't be chosen")
		}
		if !strings.HasPrefix(mediaType, "text/") {
			return invalid("only text can be in bodyValues")
		}
		text := strings.ReplaceAll(strings.ReplaceAll(value.Value, "\r\n", "\n"), "\n", "\r\n")
		params["charset"] = "utf-8"
		content, encoding = []byte(text), "7bit"
		if !isLines(content) || slices.ContainsFunc(content, func(b byte) bool { return b > '~' }) {
			content, encoding = encodeQuotedPrintable(content), "quoted-printable"
		}
	}

	// Write it.
	fields, err := headerFields(p.Other, true)
	if err != nil {
		return err
	}
	add := func(name, value string) {
		fields = append(fields, message.Field{Name: name, Value: " " + value})
	}
	add("Content-Type", formatParams(mediaType, params))
	if encoding != "" {
		add("Content-Transfer-Encoding", encoding)
	}
	if p.Disposition != "" || p.Name != "" {
		disposition := strings.ToLower(cmp.Or(p.Disposition, "attachment"))
		params := make(map[string]string)
		if p.Name != "" {
			params["filename"] = p.Name
		}
		value := formatParams(disposition, params)
		if value == "" || strings.Contains(disposition, "/") || hasControl(p.Name) {
			return invalid("the disposition or name isn't valid")
		}
		add("Content-Disposition", value)
	}
	for _, f := range []struct{ name, value, before, after string }{
		{"Content-ID", p.CID, "<", ">"},
		{"Content-Language", strings.Join(p.Language, ", "), "", ""},
		{"Content-Location", p.Location, "", ""},
	} {
		if f.value == "" {
			continue
		}
		if hasControl(f.value) || strings.ContainsAny(f.value, "<>") || strings.ContainsFunc(f.value, func(r rune) bool { return r > '~' }) {
			return invalid("%s isn't valid", f.name)
		}
		add(f.name, f.before+f.value+f.after)
	}
	w.fields(fields)
	w.out.WriteString("\r\n")
	w.out.Write(content)
	for _, child := range p.SubParts {
		w.out.WriteString("\r\n--" + params["boundary"] + "\r\n")
		if err := w.part(child, depth+1); err != nil {
			return err
		}
	}
	if multipart {
		w.out.WriteString("\r\n--" + params["boundary"] + "--\r\n")
	}
	return nil
}

// formatParams writes each parameter on a line of its own. It returns "" if the
// value isn't valid.
func formatParams(value string, params map[string]string) string {
	out := mime.FormatMediaType(value, nil)
	for _, name := range slices.Sorted(maps.Keys(params)) {
		param := mime.FormatMediaType("x", map[string]string{name: params[name]})
		if param == "" {
			return ""
		}
		out += ";\r\n " + strings.TrimPrefix(param, "x; ")
	}
	return out
}

// isLines reports whether content can be sent as it is, apart from characters that
// aren't ASCII.
func isLines(content []byte) bool {
	const maxLength = 998
	for line := range bytes.SplitSeq(content, []byte("\r\n")) {
		if len(line) > maxLength || bytes.ContainsAny(line, "\r\n\x00") {
			return false
		}
	}
	return true
}

func encodeBase64(data []byte) []byte {
	encoded := base64.StdEncoding.AppendEncode(nil, data)
	return bytes.Join(slices.Collect(slices.Chunk(encoded, maxLine)), []byte("\r\n"))
}

func encodeQuotedPrintable(data []byte) []byte {
	var out bytes.Buffer
	w := quotedprintable.NewWriter(&out)
	_, _ = w.Write(data) // a buffer never fails
	_ = w.Close()
	return out.Bytes()
}
