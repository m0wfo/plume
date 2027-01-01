package store

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	"github.com/m0wfo/plume/internal/message"
)

// maxThreadKeys limits how many message IDs of one email are used to find its
// thread.
const maxThreadKeys = 100

// maxEnvelope limits the text in an envelope, in bytes. Real ones have a few
// hundred, but one message could have millions of recipients.
const maxEnvelope = 128 << 10

// maxThreadSubject limits how much of a subject is compared.
const maxThreadSubject = 1 << 10

// parserVersion is the version of what parse finds. Raise it when that changes.
const parserVersion = 1

// parse reads what is kept in the database from a raw message.
func parse(raw []byte) (Envelope, Content) {
	m := message.Parse(raw)
	return ParseEnvelope(m), Content{Preview: m.Preview(), HasAttachment: m.HasAttachment(), Parser: parserVersion}
}

// ParseEnvelope reads the envelope of a message. A field that makes no sense is
// left empty.
func ParseEnvelope(m *message.Part) Envelope {
	last := func(name string) string {
		value, _ := m.Header.Last(name)
		return value
	}
	return Envelope{
		Subject:    message.Text(last("Subject")),
		SentAt:     message.Date(last("Date")),
		From:       message.Addresses(last("From")),
		Sender:     message.Addresses(last("Sender")),
		ReplyTo:    message.Addresses(last("Reply-To")),
		To:         message.Addresses(last("To")),
		CC:         message.Addresses(last("Cc")),
		BCC:        message.Addresses(last("Bcc")),
		MessageID:  message.MessageIDs(last("Message-Id")),
		InReplyTo:  message.MessageIDs(last("In-Reply-To")),
		References: message.MessageIDs(last("References")),
	}
}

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

// BaseSubject returns the subject in the form in which emails of one thread share
// it.
func BaseSubject(subject string) string {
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
