package imapd

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decodes text that isn't UTF-8
	"github.com/emersion/go-message/mail"

	"github.com/m0wfo/plume/internal/store"
)

func (s *session) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, _ *imap.SearchOptions) (*imap.SearchData, error) {
	var (
		data imap.SearchData
		seqs imap.SeqSet
		uids imap.UIDSet
	)
	for i, msg := range s.view {
		if ok, err := s.matches(i, criteria); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		num := uint32(i + 1)
		if kind == imapserver.NumKindUID {
			num = uint32(msg.UID)
			uids.AddNum(imap.UID(num))
		} else {
			seqs.AddNum(num)
		}
		if data.Count == 0 {
			data.Min = num
		}
		data.Max = num
		data.Count++
	}
	if kind == imapserver.NumKindUID {
		data.All = uids
	} else {
		data.All = seqs
	}
	return &data, nil
}

// matches reports whether the message at an index in the view meets all of the
// criteria. The checks that parse the message come last.
func (s *session) matches(i int, c *imap.SearchCriteria) (bool, error) {
	msg := s.view[i]
	for _, set := range c.SeqNum {
		if !s.matcher(set)(i) {
			return false, nil
		}
	}
	for _, set := range c.UID {
		if !s.matcher(set)(i) {
			return false, nil
		}
	}
	for _, flag := range c.Flag {
		if !hasFlag(msg, flag) {
			return false, nil
		}
	}
	for _, flag := range c.NotFlag {
		if hasFlag(msg, flag) {
			return false, nil
		}
	}
	if c.Larger != 0 && msg.Size <= c.Larger || c.Smaller != 0 && msg.Size >= c.Smaller {
		return false, nil
	}
	if !dateInRange(msg.ReceivedAt, c.Since, c.Before) {
		return false, nil
	}

	for j := range c.Not {
		if ok, err := s.matches(i, &c.Not[j]); ok || err != nil {
			return false, err
		}
	}
	for j := range c.Or {
		ok, err := s.matches(i, &c.Or[j][0])
		if !ok && err == nil {
			ok, err = s.matches(i, &c.Or[j][1])
		}
		if !ok || err != nil {
			return false, err
		}
	}

	if len(c.Header) == 0 && len(c.Body) == 0 && len(c.Text) == 0 && c.SentSince.IsZero() && c.SentBefore.IsZero() {
		return true, nil
	}
	raw, err := s.raw(msg.ID)
	if errors.Is(err, store.ErrNoEmail) {
		return false, nil // destroyed long ago
	} else if err != nil {
		return false, err
	}
	return matchesContent(raw, c), nil
}

func matchesContent(raw []byte, c *imap.SearchCriteria) bool {
	// An unknown charset or encoding is an error too, but the entity is usable.
	entity, _ := message.Read(bytes.NewReader(raw))
	if entity == nil {
		return false
	}

	for _, field := range c.Header {
		if !headerContains(entity.Header.FieldsByKey(field.Key), field.Value) {
			return false
		}
	}
	if !c.SentSince.IsZero() || !c.SentBefore.IsZero() {
		header := mail.Header{Header: entity.Header}
		sent, err := header.Date()
		if err != nil || !dateInRange(sent, c.SentSince, c.SentBefore) {
			return false
		}
	}
	if len(c.Body) == 0 && len(c.Text) == 0 {
		return true
	}

	body := strings.ToLower(textOf(entity))
	for _, want := range c.Body {
		if !strings.Contains(body, strings.ToLower(want)) {
			return false
		}
	}
	for _, want := range c.Text {
		if !strings.Contains(body, strings.ToLower(want)) && !headerContains(entity.Header.Fields(), want) {
			return false
		}
	}
	return true
}

// headerContains reports whether any of the fields contains want, ignoring
// case. An empty want matches any field.
func headerContains(fields message.HeaderFields, want string) bool {
	want = strings.ToLower(want)
	for fields.Next() {
		value, _ := fields.Text() // on error, this is the undecoded value
		if strings.Contains(strings.ToLower(value), want) {
			return true
		}
	}
	return false
}

// textOf returns the decoded text parts of a message.
func textOf(entity *message.Entity) string {
	var text strings.Builder
	// Stop at the first broken part and search what came before it.
	_ = entity.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) {
			return err
		}
		if mediaType, _, _ := part.Header.ContentType(); strings.HasPrefix(mediaType, "text/") {
			_, err := io.Copy(&text, part.Body)
			return err
		}
		return nil
	})
	return text.String()
}

// dateInRange compares only the dates, each in its own time zone, as RFC 3501
// requires. A zero since or before is no limit.
func dateInRange(t, since, before time.Time) bool {
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return (since.IsZero() || !day.Before(since)) && (before.IsZero() || day.Before(before))
}
