package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decodes headers that aren't UTF-8
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

// maxThreadKeys limits how many message IDs of one email are used to find its
// thread.
const maxThreadKeys = 100

// maxEnvelope limits the text in an envelope, in bytes. Real ones have a few
// hundred, but one message could have millions of recipients.
const maxEnvelope = 128 << 10

// maxThreadSubject limits how much of a subject is compared.
const maxThreadSubject = 1 << 10

// messageID is more tolerant than RFC 5322, because real message IDs are often
// not quite valid.
var messageID = regexp.MustCompile(`<([^<>\s]+)>`)

// parseEnvelope reads what it can from a message's header. Mail can be malformed
// in any way, so a field that makes no sense is left empty.
func parseEnvelope(raw []byte) Envelope {
	fields, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	header := mail.Header{Header: message.Header{Header: fields}}

	var e Envelope
	subject, _ := header.Subject()
	e.Subject = validText(subject)
	e.SentAt, _ = header.Date()
	for key, list := range map[string]*[]Address{
		"From": &e.From, "Sender": &e.Sender, "Reply-To": &e.ReplyTo, "To": &e.To, "Cc": &e.CC, "Bcc": &e.BCC,
	} {
		addresses, _ := header.AddressList(key)
		for _, address := range addresses {
			*list = append(*list, Address{Name: validText(address.Name), Email: validText(address.Address)})
		}
	}
	for key, list := range map[string]*[]string{
		"Message-Id": &e.MessageID, "In-Reply-To": &e.InReplyTo, "References": &e.References,
	} {
		for _, match := range messageID.FindAllStringSubmatch(header.Get(key), -1) {
			*list = append(*list, validText(match[1]))
		}
	}
	return e
}

// validText replaces bytes that aren't UTF-8, which databases refuse.
func validText(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// limit returns an envelope that is small enough to store.
func (e Envelope) limit() Envelope {
	const perItem = 32 // roughly what a database needs around a value
	size := len(e.Subject)
	for _, list := range [][]Address{e.From, e.Sender, e.ReplyTo, e.To, e.CC, e.BCC} {
		for _, address := range list {
			size += len(address.Name) + len(address.Email) + perItem
		}
	}
	for _, list := range [][]string{e.MessageID, e.InReplyTo, e.References} {
		for _, id := range list {
			size += len(id) + perItem
		}
	}
	if size > maxEnvelope {
		return Envelope{TooLarge: true}
	}
	return e
}

// threadKeys returns hashes of the message IDs that connect an email to others.
// If there are too many, it leaves out the oldest references.
func threadKeys(e Envelope) []string {
	references := slices.Clone(e.References)
	slices.Reverse(references)
	var keys []string
	for _, id := range slices.Concat(e.MessageID, e.InReplyTo, references) {
		if key := hash(id); len(keys) < maxThreadKeys && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

var replyPrefix = regexp.MustCompile(`^(?:re|fwd?)(?:\[\d+\])?:\s*`)

// threadSubject returns the subject in the form in which emails of one thread
// share it.
func threadSubject(subject string) string {
	subject = strings.Join(strings.Fields(strings.ToLower(subject)), " ")
	for {
		prefix := replyPrefix.FindString(subject)
		if prefix == "" {
			return strings.ToValidUTF8(subject[:min(len(subject), maxThreadSubject)], "")
		}
		subject = subject[len(prefix):]
	}
}

// hash identifies a list of strings.
func hash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		sum := sha256.Sum256([]byte(part))
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
