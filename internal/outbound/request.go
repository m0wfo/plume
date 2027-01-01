package outbound

import (
	"fmt"
	"html"
	"mime"
	"net/mail"
	"net/url"
	"slices"
	"strings"

	"github.com/resend/resend-go/v4"

	"github.com/m0wfo/plume/internal/message"
)

// newRequest takes a message apart, because Resend puts it together by itself and
// doesn't take a finished one. Whatever can't get through unharmed is refused. The
// result depends only on the arguments, so that Resend can recognise a repeat.
func newRequest(m *message.Part, address string, recipients []string) (*resend.SendEmailRequest, error) {
	from := addresses(m, "From")
	if len(m.Header.All("From")) != 1 || len(from) != 1 || !same(from[0].Email, address) {
		return nil, refuse(ForbiddenFrom, "The message has to be from %s", address)
	}
	req := &resend.SendEmailRequest{From: format(from[0])}
	if err := addRecipients(req, m, address, recipients); err != nil {
		return nil, err
	}
	switch replyTo := addresses(m, "Reply-To"); len(replyTo) {
	case 0:
	case 1:
		req.ReplyTo = format(replyTo[0])
	default:
		return nil, refuse(Unsendable, "Reply-To can have only one address")
	}
	subject, _ := m.Header.Last("Subject")
	req.Subject = message.Text(subject)
	req.Headers = otherHeaders(m.Header)
	if err := addContent(req, m); err != nil {
		return nil, err
	}
	return req, nil
}

func same(a, b string) bool { return strings.EqualFold(a, b) }

func addresses(m *message.Part, name string) []message.Address {
	var all []message.Address
	for _, value := range m.Header.All(name) {
		for _, a := range message.Addresses(value) {
			if a.Email != "" {
				all = append(all, a)
			}
		}
	}
	return all
}

// format writes an address with its name, which doesn't have to be ASCII.
func format(a message.Address) string {
	if a.Name == "" {
		return a.Email
	}
	name := a.Name
	if strings.ContainsAny(name, `()<>[]:;@\,."`) {
		name = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
	}
	return name + " <" + a.Email + ">"
}

// ValidAddress reports whether mail can be sent to an address.
func ValidAddress(address string) bool {
	parsed, err := mail.ParseAddress(address)
	return err == nil && parsed.Name == "" && parsed.Address == address
}

// addRecipients sorts the recipients into those that everyone sees and those that
// nobody does. Resend has no other way to say who gets a message.
func addRecipients(req *resend.SendEmailRequest, m *message.Part, self string, recipients []string) error {
	var left, invalid []string
	for _, r := range recipients {
		if !ValidAddress(r) {
			invalid = append(invalid, r)
		} else if !slices.ContainsFunc(left, func(other string) bool { return same(r, other) }) {
			left = append(left, r)
		}
	}
	switch {
	case len(invalid) > 0:
		refusal := refuse(InvalidRecipients, "These are not email addresses: %s", strings.Join(invalid, ", "))
		refusal.Addresses = invalid
		return refusal
	case len(left) == 0:
		return refuse(NoRecipients, "The message has no recipients")
	}

	var named []string
	for _, field := range []struct {
		name string
		to   *[]string
	}{{"To", &req.To}, {"Cc", &req.Cc}} {
		for _, a := range addresses(m, field.name) {
			isA := func(other string) bool { return same(a.Email, other) }
			if slices.ContainsFunc(named, isA) {
				continue
			}
			i := slices.IndexFunc(left, isA)
			if i < 0 {
				return refuse(HiddenRecipients, "%s is in To or Cc, but would not get the message", a.Email)
			}
			left = slices.Delete(left, i, i+1)
			named = append(named, a.Email)
			*field.to = append(*field.to, format(a))
		}
	}
	req.Bcc = left
	if len(req.To) == 0 {
		// Resend requires someone here, and must not reveal the others.
		req.To = []string{self}
		req.Bcc = slices.DeleteFunc(left, func(other string) bool { return same(other, self) })
	}
	if len(req.To)+len(req.Cc)+len(req.Bcc) > MaxRecipients {
		return refuse(TooManyRecipients, "A message can have at most %d recipients", MaxRecipients)
	}
	return nil
}

// droppedHeaders are the header fields that Resend writes, that other parts of the
// request stand for, or that were never meant for the recipients. A name that ends
// with - stands for all that begin with it.
var droppedHeaders = []string{
	"from", "sender", "to", "cc", "bcc", "reply-to", "subject", "date", "message-id", "mime-version", "content-",
	"return-path", "received", "delivered-to", "authentication-results", "dkim-signature", "arc-", "resent-", "x-ses-",
	"fcc", "x-identity-key", "x-account-key", "x-mozilla-",
}

// otherHeaders returns the other header fields, such as In-Reply-To.
func otherHeaders(header message.Header) map[string]string {
	headers := make(map[string]string)
	names := make(map[string]string) // by lower-case name
	for _, field := range header {
		lower := strings.ToLower(field.Name)
		if slices.ContainsFunc(droppedHeaders, func(name string) bool {
			return lower == name || strings.HasSuffix(name, "-") && strings.HasPrefix(lower, name)
		}) {
			continue
		}
		value := strings.Join(strings.Fields(message.Raw(field.Value)), " ") // on one line
		if value == "" {
			continue
		}
		delete(headers, names[lower]) // there is room for only one
		names[lower] = field.Name
		headers[field.Name] = value
	}
	return headers
}

// maxParts is less than what the message package reads, so that nothing is left
// out silently.
const maxParts = 500

// addContent sorts the parts into text, HTML and attachments.
func addContent(req *resend.SendEmailRequest, m *message.Part) error {
	var leaves []*message.Part
	sealed := false
	m.Walk(func(p *message.Part) {
		switch p.Type {
		case "multipart/signed", "multipart/encrypted", "multipart/report", "application/pkcs7-mime", "application/x-pkcs7-mime":
			sealed = true
		}
		if !p.IsMultipart() {
			leaves = append(leaves, p)
		}
	})
	if sealed {
		return refuse(Unsendable, "Signed or encrypted messages and automatic reports can't be sent, because the sending service would change them")
	}
	if len(leaves) > maxParts {
		return refuse(Unsendable, "The message has too many parts")
	}

	isText := func(p *message.Part) bool { return p.Type == "text/plain" || p.Type == "text/html" }
	isHTML := func(p *message.Part) bool { return p.Type == "text/html" }
	forText, forHTML, _ := m.Bodies()
	shown := make(map[*message.Part]bool) // in one form or the other
	for _, p := range slices.Concat(forText, forHTML) {
		shown[p] = isText(p)
	}
	// If some of the text is only in HTML, Resend makes a plain version of it all.
	if !slices.ContainsFunc(forText, isHTML) {
		var texts []string
		for _, p := range slices.DeleteFunc(forText, func(p *message.Part) bool { return !isText(p) }) {
			text, ok := p.Text()
			if !ok {
				return unreadable(p)
			}
			texts = append(texts, text)
		}
		req.Text = strings.Join(texts, "\n")
	}
	if slices.ContainsFunc(forHTML, isHTML) {
		var out strings.Builder
		for _, p := range slices.DeleteFunc(forHTML, func(p *message.Part) bool { return !isText(p) }) {
			text, ok := p.Text()
			if !ok {
				return unreadable(p)
			}
			if !isHTML(p) {
				text = `<div style="white-space: pre-wrap">` + html.EscapeString(text) + "</div>"
			}
			out.WriteString(text)
		}
		req.Html = out.String()
	}
	if req.Text == "" && req.Html == "" {
		req.Text = "\n" // Resend requires one of them
	}

	for _, p := range leaves {
		if shown[p] {
			continue
		}
		content, ok := p.Content()
		if !ok {
			return unreadable(p)
		}
		a := &resend.Attachment{Content: content, Filename: p.Name, ContentType: contentType(p)}
		if a.Filename == "" {
			a.Filename = fmt.Sprintf("attachment-%d%s", len(req.Attachments)+1, extension(p.Type))
		}
		if p.CID != "" && (p.Disposition == "inline" ||
			strings.Contains(req.Html, "cid:"+p.CID) || strings.Contains(req.Html, "cid:"+url.PathEscape(p.CID))) {
			a.ContentId = p.CID
		}
		req.Attachments = append(req.Attachments, a)
	}
	return nil
}

func unreadable(p *message.Part) error {
	name := p.Name
	if name == "" {
		name = "the text"
	}
	return refuse(Unsendable, "The message is damaged: %s can't be decoded", name)
}

// contentType keeps parameters such as the charset, and the method of an
// invitation.
func contentType(p *message.Part) string {
	value, _ := p.Header.Last("Content-Type")
	mediaType, params, err := mime.ParseMediaType(strings.NewReplacer("\r", "", "\n", "").Replace(value))
	if err != nil || mediaType != p.Type {
		return p.Type
	}
	delete(params, "name")
	delete(params, "boundary")
	if formatted := mime.FormatMediaType(mediaType, params); formatted != "" {
		return formatted
	}
	return p.Type
}

// extension makes a file without a name open in the right program.
func extension(mediaType string) string {
	switch mediaType {
	case "message/rfc822":
		return ".eml"
	case "text/plain":
		return ".txt"
	case "text/calendar":
		return ".ics"
	case "image/png", "image/jpeg", "image/gif", "image/webp", "text/html", "application/pdf":
		return "." + mediaType[strings.Index(mediaType, "/")+1:]
	}
	return ""
}
