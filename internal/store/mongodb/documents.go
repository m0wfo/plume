package mongodb

import (
	"fmt"
	"time"

	"github.com/m0wfo/plume/internal/store"
)

// The documents in an account's database. Lists that are empty are left out.

// countersID is the ID of the only document in the account collection.
const countersID = "account"

type countersDoc struct {
	ID              string       `bson:"_id"`
	Version         int          `bson:"v"`
	Transactions    int64        `bson:"transactions"` // every transaction starts by raising it
	History         string       `bson:"historyId"`
	ModSeq          store.ModSeq `bson:"modSeq"`
	ChangesFloor    store.ModSeq `bson:"changesFloor"`
	LastUIDValidity int64        `bson:"lastUidValidity"`
	UsedBytes       int64        `bson:"usedBytes"`
}

func (doc countersDoc) record() store.AccountRecord {
	return store.AccountRecord{
		History:         doc.History,
		ModSeq:          doc.ModSeq,
		ChangesFloor:    doc.ChangesFloor,
		LastUIDValidity: uint32(doc.LastUIDValidity),
		UsedBytes:       doc.UsedBytes,
	}
}

type mailboxDoc struct {
	ID           store.MailboxID `bson:"_id"`
	Version      int             `bson:"v"`
	Name         string          `bson:"name,omitempty"`
	ParentID     store.MailboxID `bson:"parentId,omitempty"`
	NameKey      string          `bson:"nameKey"` // unique
	Role         store.Role      `bson:"role,omitempty"`
	SortOrder    int64           `bson:"sortOrder"`
	IsSubscribed bool            `bson:"isSubscribed"`
	UIDValidity  int64           `bson:"uidValidity"`
	UIDNext      int64           `bson:"uidNext"`
	Counts       countsDoc       `bson:"counts"`
	Created      store.ModSeq    `bson:"createdModSeq"`
	PropsChanged store.ModSeq    `bson:"propsModSeq"`
	Changed      store.ModSeq    `bson:"modSeq"` // unique
	DestroyedAt  time.Time       `bson:"destroyedAt,omitempty"`
}

type countsDoc struct {
	Emails        int64 `bson:"emails"`
	UnreadEmails  int64 `bson:"unreadEmails"`
	Threads       int64 `bson:"threads"`
	UnreadThreads int64 `bson:"unreadThreads"`
	Deleted       int64 `bson:"deleted"`
}

func newMailboxDoc(m store.MailboxRecord) mailboxDoc {
	doc := mailboxDoc{
		ID:           m.ID,
		Version:      schemaVersion,
		Name:         m.Name,
		ParentID:     m.ParentID,
		NameKey:      string(m.ParentID) + "/" + m.Name,
		Role:         m.Role,
		SortOrder:    int64(m.SortOrder),
		IsSubscribed: m.IsSubscribed,
		UIDValidity:  int64(m.UIDValidity),
		UIDNext:      int64(m.UIDNext),
		Counts:       countsDoc(m.Counts),
		Created:      m.Created,
		PropsChanged: m.PropsChanged,
		Changed:      m.Changed,
		DestroyedAt:  m.DestroyedAt,
	}
	if !m.DestroyedAt.IsZero() {
		doc.NameKey = "#" + string(m.ID)
	}
	return doc
}

func (doc mailboxDoc) record() store.MailboxRecord {
	return store.MailboxRecord{
		Mailbox: store.Mailbox{
			ID:           doc.ID,
			ParentID:     doc.ParentID,
			Name:         doc.Name,
			Role:         doc.Role,
			SortOrder:    uint32(doc.SortOrder),
			IsSubscribed: doc.IsSubscribed,
			UIDValidity:  uint32(doc.UIDValidity),
			UIDNext:      store.UID(doc.UIDNext),
			Counts:       store.MailboxCounts(doc.Counts),
			Created:      doc.Created,
			PropsChanged: doc.PropsChanged,
			Changed:      doc.Changed,
		},
		DestroyedAt: doc.DestroyedAt.UTC(),
	}
}

type emailDoc struct {
	ID            store.EmailID   `bson:"_id"`
	Version       int             `bson:"v"`
	Blob          store.BlobID    `bson:"blobId,omitempty"`
	Size          int64           `bson:"size"`
	Thread        store.ThreadID  `bson:"threadId"`
	ThreadKeys    []string        `bson:"threadKeys,omitempty"`
	ThreadSubject string          `bson:"threadSubject,omitempty"`
	DeliveryKey   string          `bson:"deliveryKey,omitempty"`
	ReceivedAt    time.Time       `bson:"receivedAt"`
	Placements    []placementDoc  `bson:"placements,omitempty"`
	UIDKeys       []string        `bson:"uidKeys"` // unique
	Keywords      []store.Keyword `bson:"keywords,omitempty"`
	Created       store.ModSeq    `bson:"createdModSeq"`
	Changed       store.ModSeq    `bson:"modSeq"` // unique
	Toggled       store.ModSeq    `bson:"toggledModSeq,omitempty"`
	Envelope      *envelopeDoc    `bson:"envelope,omitempty"`
	Parser        int             `bson:"parser,omitempty"`
	Preview       string          `bson:"preview,omitempty"`
	HasAttachment bool            `bson:"hasAttachment,omitempty"`
	DestroyedAt   time.Time       `bson:"destroyedAt,omitempty"`
}

type placementDoc struct {
	Mailbox store.MailboxID `bson:"mailboxId"`
	UID     int64           `bson:"uid"`
	Deleted bool            `bson:"deleted"`
}

type envelopeDoc struct {
	Subject string    `bson:"subject,omitempty"`
	SentAt  time.Time `bson:"sentAt,omitempty"`
	// SentOffset is the sender's time zone, in seconds east of UTC.
	SentOffset int         `bson:"sentOffset,omitempty"`
	From       []personDoc `bson:"from,omitempty"`
	Sender     []personDoc `bson:"sender,omitempty"`
	ReplyTo    []personDoc `bson:"replyTo,omitempty"`
	To         []personDoc `bson:"to,omitempty"`
	CC         []personDoc `bson:"cc,omitempty"`
	BCC        []personDoc `bson:"bcc,omitempty"`
	MessageID  []string    `bson:"messageId,omitempty"`
	InReplyTo  []string    `bson:"inReplyTo,omitempty"`
	References []string    `bson:"references,omitempty"`
	TooLarge   bool        `bson:"tooLarge,omitempty"`
}

type personDoc struct {
	Name  string `bson:"name,omitempty"`
	Email string `bson:"email"`
}

func newEmailDoc(e store.EmailRecord) emailDoc {
	doc := emailDoc{
		ID:            e.ID,
		Version:       schemaVersion,
		Blob:          e.Blob,
		Size:          e.Size,
		Thread:        e.Thread,
		ThreadKeys:    e.ThreadKeys,
		ThreadSubject: e.ThreadSubject,
		DeliveryKey:   e.DeliveryKey,
		ReceivedAt:    e.ReceivedAt,
		Keywords:      e.Keywords,
		Created:       e.Created,
		Changed:       e.Changed,
		Toggled:       e.Toggled,
		Parser:        e.Content.Parser,
		Preview:       e.Content.Preview,
		HasAttachment: e.Content.HasAttachment,
		DestroyedAt:   e.DestroyedAt,
	}
	for _, p := range e.Placements {
		doc.Placements = append(doc.Placements, placementDoc{p.Mailbox, int64(p.UID), p.Deleted})
		doc.UIDKeys = append(doc.UIDKeys, fmt.Sprintf("%s/%d", p.Mailbox, p.UID))
	}
	if !e.DestroyedAt.IsZero() {
		doc.UIDKeys = []string{"#" + string(e.ID)} // no list at all could exist only once
		return doc
	}
	_, offset := e.Envelope.SentAt.Zone()
	doc.Envelope = &envelopeDoc{
		Subject:    e.Envelope.Subject,
		SentAt:     e.Envelope.SentAt,
		SentOffset: offset,
		From:       convert(e.Envelope.From, toPersonDoc),
		Sender:     convert(e.Envelope.Sender, toPersonDoc),
		ReplyTo:    convert(e.Envelope.ReplyTo, toPersonDoc),
		To:         convert(e.Envelope.To, toPersonDoc),
		CC:         convert(e.Envelope.CC, toPersonDoc),
		BCC:        convert(e.Envelope.BCC, toPersonDoc),
		MessageID:  e.Envelope.MessageID,
		InReplyTo:  e.Envelope.InReplyTo,
		References: e.Envelope.References,
		TooLarge:   e.Envelope.TooLarge,
	}
	return doc
}

func (doc emailDoc) record() store.EmailRecord {
	e := store.EmailRecord{
		Email: store.Email{
			ID:         doc.ID,
			Blob:       doc.Blob,
			Thread:     doc.Thread,
			Size:       doc.Size,
			ReceivedAt: doc.ReceivedAt.UTC(),
			Keywords:   doc.Keywords,
			Content:    store.Content{Preview: doc.Preview, HasAttachment: doc.HasAttachment, Parser: doc.Parser},
			Created:    doc.Created,
			Changed:    doc.Changed,
			Toggled:    doc.Toggled,
		},
		ThreadKeys:    doc.ThreadKeys,
		ThreadSubject: doc.ThreadSubject,
		DeliveryKey:   doc.DeliveryKey,
		DestroyedAt:   doc.DestroyedAt.UTC(),
	}
	e.Placements = convert(doc.Placements, func(p placementDoc) store.Placement {
		return store.Placement{Mailbox: p.Mailbox, UID: store.UID(p.UID), Deleted: p.Deleted}
	})
	if v := doc.Envelope; v != nil {
		e.Envelope = store.Envelope{
			Subject:    v.Subject,
			From:       convert(v.From, toAddress),
			Sender:     convert(v.Sender, toAddress),
			ReplyTo:    convert(v.ReplyTo, toAddress),
			To:         convert(v.To, toAddress),
			CC:         convert(v.CC, toAddress),
			BCC:        convert(v.BCC, toAddress),
			MessageID:  v.MessageID,
			InReplyTo:  v.InReplyTo,
			References: v.References,
			TooLarge:   v.TooLarge,
		}
		if !v.SentAt.IsZero() {
			e.Envelope.SentAt = v.SentAt.In(time.FixedZone("", v.SentOffset))
		}
	}
	return e
}

func toPersonDoc(a store.Address) personDoc { return personDoc(a) }
func toAddress(a personDoc) store.Address   { return store.Address(a) }

func convert[A, B any](list []A, f func(A) B) []B {
	var out []B
	for _, a := range list {
		out = append(out, f(a))
	}
	return out
}
