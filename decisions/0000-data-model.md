# 0. Data model

- **Status:** proposed, 30 December 2026
- **Scope:** the objects plume stores, where they live, and what the IMAP and JMAP servers can rely on. It does not cover
  sending mail, search inside message text, or login credentials.

## Summary

- **One database per user.** A small shared directory maps email addresses to accounts and holds nothing else.
- **JMAP's model is the stored model.** IMAP is derived from it. A message has one permanent ID, can be in several mailboxes,
  and has a separate IMAP UID in each.
- **Raw messages live in object storage**, one object per message. The database holds everything needed to list, sort,
  thread and sync mail without opening one.
- **Every change gets a number** from one counter per account. That number drives JMAP sync, IMAP updates and safe writes.
- **One plume process writes to an account at a time.** This replaces multi-document transactions, which Invar doesn't have.
- **Only features that both DocumentDB and Invar have today.** The operations below were tried against real servers of both.

## Decisions that are hard to reverse

| Decision | Why it is hard to change | Choice here |
| --- | --- | --- |
| Is a message in two folders one message or two? | Merging copies later means guessing which ones were the same | **Open.** Drafted as one message |
| Who may write to an account? | Every write path relies on the answer | **Open.** Drafted as one process at a time |
| What an account is | Splitting or merging accounts changes every ID in them | One person, with any number of addresses |
| ID format | Clients keep IDs for years | Random, prefixed, never reused ([IDs](#ids)) |
| How messages are threaded | JMAP forbids changing a message's thread | Fixed on arrival, never merged ([threads](#threads)) |
| Raw message bytes | They can't be rebuilt | Kept exactly as received, never rewritten |

These are easy to change later, so they need no decision now: indexes, previews and other parsed fields (rebuilt from the raw
message), how long deleted mail is remembered, bucket layout, and encrypting objects with a key per user (each blob record
says how it is encoded).

## Where data lives

```mermaid
flowchart TB
  smtp[SMTP server] --> store
  imap[IMAP server<br/>go-imap] --> store
  jmap[JMAP server<br/>later] --> store
  store["mail store<br/>IDs, UIDs, changes, threads, counts"]
  store --> dir[Directory]
  store --> meta[MetaStore]
  store --> blob[BlobStore]
  dir --> shared[("shared database<br/>addresses, accounts")]
  meta --> a[("Alice's database")]
  meta --> b[("Bob's database")]
  blob --> s3[("S3-compatible bucket<br/>one prefix per account")]
```

The rules live once, in the mail store. The three interfaces under it are thin, so a new backend is little code. DocumentDB
and Invar can share one `MetaStore` driver, and tests get an in-memory one.

**Shared database.** It has only what is needed to route a message or a login before the account is known:

| Collection | Fields |
| --- | --- |
| `accounts` | `_id` (account ID), `database`, `cluster`, `blobPrefix`, `status`, `createdAt` |
| `addresses` | `_id` (normalised address), `accountId` |
| `logins` | `_id` (OIDC issuer and subject), `accountId` |

Names, folder names, message counts, storage used, last login and app passwords all stay in the user's own database. `cluster`
names an entry in plume's configuration, so no connection secrets are stored here. It also lets one account move to Invar
while the rest stay on DocumentDB.

**Separate databases are not yet separate access.** In DocumentDB, a "database" is a label on tables in one Postgres database,
and plume connects to all of them. Until each account has its own Invar instance, plume's code is what keeps users apart. So a
store handle is opened for one account and has no way to name another.

## Domain objects

```mermaid
erDiagram
  ACCOUNT ||--o{ ADDRESS : "receives mail at"
  ACCOUNT ||--|{ MAILBOX : has
  ACCOUNT ||--o{ EMAIL : has
  MAILBOX |o--o{ MAILBOX : "parent of"
  EMAIL ||--|{ PLACEMENT : "is filed by"
  MAILBOX ||--o{ PLACEMENT : contains
  THREAD ||--|{ EMAIL : groups
  EMAIL }o--|| BLOB : "raw message"

  ACCOUNT {
    string id
    int64 modSeq "last change number"
  }
  MAILBOX {
    string id
    string name
    int64 uidValidity
    int64 uidNext
  }
  EMAIL {
    string id
    int64 modSeq
    string[] keywords
  }
  PLACEMENT {
    string mailboxId
    int64 uid
    bool deleted
  }
  BLOB {
    string id
    int64 size
  }
```

A **placement** is stored inside its email, because then filing, moving and deleting a message are each one atomic write. A
**thread** is not stored: it is the set of emails with the same `threadId`.

How each protocol sees them:

| Stored | JMAP | IMAP |
| --- | --- | --- |
| Mailbox | `Mailbox`, a tree by `parentId` | A path such as `Work/Invoices`, built from the tree |
| Email | `Email` | One message in each mailbox it is filed in |
| Placement `uid` | Not shown | `UID` |
| Placement `deleted` | Not shown, as JMAP has no such state | `\Deleted`, in that mailbox only |
| Keywords | `keywords`, such as `$seen` | `\Seen`, `\Answered`, `\Flagged`, `\Draft` and custom flags |
| `modSeq` | State strings | `MODSEQ`, if CONDSTORE is added |
| Email ID, thread ID, mailbox ID | `id`, `threadId`, `mailboxIds` | `EMAILID`, `THREADID`, `MAILBOXID`, if OBJECTID is added |

Sequence numbers are not stored. They depend on what one IMAP connection has been told, so the IMAP server keeps them.

### IDs

An ID is one letter for its type (`a` account, `m` email, `t` thread, `b` blob, `f` mailbox), then a
[ULID](https://github.com/ulid/spec) in lowercase: `m01kdq3v8e2x4n7r9t0w5y6z1ab`. This meets the rules for both
[JMAP IDs](https://datatracker.ietf.org/doc/html/rfc8620#section-1.2) and
[IMAP object IDs](https://datatracker.ietf.org/doc/html/rfc8474). IDs are random, not derived from content, so they reveal
nothing about it.

### Threads

On arrival, an email joins the thread of the oldest email that shares a message ID with it (from `Message-ID`, `In-Reply-To`
or `References`) and has the same subject once prefixes such as `Re:` are removed. This is what
[JMAP suggests](https://datatracker.ietf.org/doc/html/rfc8621#section-3). If it matches two threads, they stay separate,
because a thread ID can't change without giving the email a new ID.

## Documents

Each user's database has four collections. Comments mark fields that aren't obvious. `v` is the document's schema version.

**`account`** has one document:

```js
{
  _id: "account", v: 1,
  historyId: "h7k2",              // changes if the database is restored from a backup
  modSeq: NumberLong(4182),       // the last complete change
  changesFloor: NumberLong(900),  // changes up to here have been forgotten
  lastUidValidity: NumberLong(1798631261),
  usedBytes: NumberLong(73400320),
  writer: { id: "plume-1", epoch: NumberLong(12), expiresAt: ISODate("2026-12-30T12:01:00Z") }
}
```

**`mailboxes`**:

```js
{
  _id: "f01kdq…", v: 1,
  name: "Invoices", parentId: "f01kdp…", nameKey: "f01kdp…/Invoices",  // unique
  role: null,                     // "inbox", "sent", "trash", and so on
  sortOrder: 10, isSubscribed: true,
  uidValidity: NumberLong(1798631261), uidNext: NumberLong(58),
  counts: { emails: 57, unreadEmails: 3, threads: 41, unreadThreads: 2 },
  createdModSeq: NumberLong(12), propsModSeq: NumberLong(12), modSeq: NumberLong(4182)
}
```

`propsModSeq` leaves out changes to counts, so JMAP can say "only the counts changed".

**`emails`**:

```js
{
  _id: "m01kdq…", v: 1,
  blobId: "b01kdq…", size: NumberLong(48211),   // exact size of the raw message
  threadId: "t01kdq…",
  threadKeys: ["9f2c…", "41ab…"],               // hashed message IDs, at most 100
  threadSubject: "lunch tomorrow?",
  deliveryKey: "c07e…",                         // recognises a repeated delivery
  receivedAt: ISODate("2026-12-30T11:47:41Z"),

  placements: [
    { mailboxId: "f01kdq…", uid: NumberLong(57), deleted: false },
    { mailboxId: "f01kdr…", uid: NumberLong(9),  deleted: false }
  ],
  uidKeys: ["f01kdq…/57", "f01kdr…/9"],         // unique
  keywords: ["$flagged", "$seen"],              // lowercase, sorted

  createdModSeq: NumberLong(4180), modSeq: NumberLong(4182),

  parser: 1,                                    // everything below can be rebuilt from the raw message
  envelope: { subject: "Re: Lunch tomorrow?", sentAt: ISODate("…"), from: [{ name: "Bob", email: "bob@example.org" }],
              to: […], cc: […], bcc: […], replyTo: […], sender: […], messageId: […], inReplyTo: […], references: […] },
  structure: { type: "multipart/mixed", parts: [{ type: "text/plain", offset: 812, length: 340, … }, …] },
  preview: "Sounds good, see you at…", hasAttachment: true
}
```

- `keywords` is an array, not an object, because keywords can contain `.` and start with `$`, which are awkward in field names.
- `structure` holds the byte range of each part, so opening one attachment doesn't download the whole message.
- Parsed fields have size limits. A message that exceeds them is marked, and read from its raw form instead.

**Deleted emails** shrink to a marker, in place: `_id`, `threadId`, `uidKeys`, `deliveryKey`, `createdModSeq`, `modSeq`,
`destroyedAt`, and `blobId` until the object is gone. No subject, address or preview is kept. A deleted mailbox does the same.
Markers go after 30 days, the period for which
[JMAP asks servers to remember changes](https://datatracker.ietf.org/doc/html/rfc8620#section-5.2).

**`blobs`** tracks each stored object, including JMAP uploads that no email uses yet:

```js
{ _id: "b01kdq…", v: 1, size: NumberLong(48211), sha256: BinData(0, "…"), encoding: "identity",
  type: "message/rfc822", createdAt: ISODate("…"), uploadExpiresAt: null }
```

### Indexes

| Collection | Index | Used for |
| --- | --- | --- |
| `emails` | `modSeq`, unique | Changes since a state |
| `emails` | `uidKeys`, unique | Stops a UID being given out twice |
| `emails` | `placements.mailboxId, receivedAt desc, _id` | Listing a mailbox, newest first |
| `emails` | `threadId, receivedAt` | Showing a thread |
| `emails` | `threadKeys`, `deliveryKey`, `blobId`, `destroyedAt`, each alone | Threading, repeated deliveries, clean-up |
| `mailboxes` | `modSeq` and `nameKey`, both unique | Changes, and no two siblings with one name |
| `blobs` | `uploadExpiresAt` | Clean-up |

The unique indexes also catch bugs: if two processes ever write at once, one gets an error instead of corrupting the mailbox.
A deleted mailbox sets `nameKey` to `#` and its ID, and a deleted email keeps `uidKeys`, because an empty value would
collide with other empty ones.

### Go types

```go
type (
	AccountID string
	MailboxID string
	EmailID   string
	ThreadID  string
	BlobID    string
	UID       uint32
	ModSeq    int64
	Keyword   string // lowercase
)

type Mailbox struct {
	ID           MailboxID
	ParentID     MailboxID // empty at the top level
	Name         string
	Role         string
	SortOrder    uint32
	IsSubscribed bool
	UIDValidity  uint32
	UIDNext      UID
	Counts       MailboxCounts

	Created, PropsChanged, Changed ModSeq
}

type MailboxCounts struct{ Emails, UnreadEmails, Threads, UnreadThreads int64 }

type Placement struct {
	Mailbox MailboxID
	UID     UID
	Deleted bool // IMAP's \Deleted
}

type Email struct {
	ID         EmailID
	Blob       BlobID
	Thread     ThreadID
	Size       int64
	ReceivedAt time.Time
	Placements []Placement
	Keywords   []Keyword

	Envelope      Envelope
	Structure     Part
	Preview       string
	HasAttachment bool

	Created, Changed ModSeq
}

type Envelope struct {
	Subject                            string
	SentAt                             time.Time
	From, Sender, ReplyTo, To, CC, BCC []Address
	MessageID, InReplyTo, References   []string
}

type Address struct{ Name, Email string }

// Part is a node of the MIME tree. Offset and Length locate its encoded body
// in the raw message.
type Part struct {
	ID, Type, Charset, Encoding string
	Disposition, Filename, CID  string
	Offset, Length              int64
	Parts                       []Part
}
```

## The store boundary

IMAP, JMAP and SMTP use only this. They never see BSON, bucket keys or the database driver.

```go
// Accounts finds accounts through the shared directory.
type Accounts interface {
	ByAddress(ctx context.Context, address string) (AccountID, error)
	ByLogin(ctx context.Context, issuer, subject string) (AccountID, error)
	Open(ctx context.Context, id AccountID) (Account, error)
}

// Account is one user's mail. It can't reach any other account.
type Account interface {
	State(ctx context.Context) (State, error)
	Changes(ctx context.Context, kind Kind, since State, max int) (Changes, error)
	Watch() (changed <-chan struct{}, stop func())

	Mailboxes(ctx context.Context) ([]Mailbox, State, error)
	Emails(ctx context.Context, ids []EmailID) ([]Email, State, error)
	Threads(ctx context.Context, ids []ThreadID) (map[ThreadID][]EmailID, State, error)
	Query(ctx context.Context, q Query) (ids []EmailID, state State, err error)
	// Index returns the UID, flags and change number of every email in a
	// mailbox, in UID order. An IMAP session loads it on SELECT.
	Index(ctx context.Context, id MailboxID) ([]IndexEntry, State, error)

	// Raw returns the exact message: Email.Size bytes.
	Raw(ctx context.Context, id EmailID) (io.ReadCloser, error)
	// PartBody returns the decoded body of one part.
	PartBody(ctx context.Context, id EmailID, part string) (io.ReadCloser, error)
	OpenBlob(ctx context.Context, id BlobID) (io.ReadCloser, error)
	Upload(ctx context.Context, mediaType string, r io.Reader) (BlobID, int64, error)

	Deliver(ctx context.Context, d Delivery) (Email, error)
	Add(ctx context.Context, a NewEmail) (Email, error) // IMAP APPEND, JMAP Email/import
	Update(ctx context.Context, changes []EmailUpdate) ([]Result, error)
	// Remove takes emails out of one mailbox. An email in no other mailbox is
	// destroyed.
	Remove(ctx context.Context, from MailboxID, ids []EmailID) ([]Result, error)
	Destroy(ctx context.Context, ids []EmailID) ([]Result, error)

	CreateMailbox(ctx context.Context, m NewMailbox) (Mailbox, error)
	UpdateMailbox(ctx context.Context, id MailboxID, u MailboxUpdate) (Mailbox, error)
	DestroyMailbox(ctx context.Context, id MailboxID, removeEmails bool) error
}

type Changes struct {
	Created, Updated, Destroyed []string
	CountsOnly                  bool // mailboxes: only counts changed
	New                         State
	More                        bool
}

type EmailUpdate struct {
	ID               EmailID
	IfUnchangedSince ModSeq // 0 for no condition
	AddKeywords      []Keyword
	RemoveKeywords   []Keyword
	SetKeywords      *[]Keyword
	AddTo            []MailboxID
	RemoveFrom       []MailboxID
	SetDeleted       map[MailboxID]bool
}
```

### What the layers above can rely on

**Durability and order**

1. When a write returns, it is durable, and every later read sees it.
2. Each email or mailbox changes completely or not at all. A call that changes many may stop partway, and returns a result for each.
3. States only move forward. Every change gets a higher number than all changes before it.
4. `Changes` never misses a change after the given state. It may repeat one that the client has already seen, which is harmless.
5. If a state is too old, or from before a restore, `Changes` returns `ErrStateTooOld`. The client then syncs from scratch.

**Messages**

6. An email's ID, thread, raw bytes, size and received time never change.
7. An email is always in at least one mailbox. Removing it from the last one destroys it.
8. `Raw` returns exactly `Email.Size` bytes or an error, never a short read that looks complete.
9. An email's content stays readable for at least 24 hours after it is destroyed, because an open IMAP session can still ask for it.

**UIDs**

10. In a mailbox, a later arrival has a higher UID, and UIDs are never reused. Gaps are normal.
11. A mailbox keeps its `UIDVALIDITY` when renamed. One created later always has a higher value, even under the same name.
12. Moving a message gives it a new UID in the target mailbox and keeps its email ID.

**Delivery**

13. `Deliver` puts the raw message in object storage first, then the database, so the database never points at a missing object.
14. Delivering the same message to the same account twice within 7 days stores it once.

**What the store does not promise**

- Nothing is atomic across accounts.
- `Watch` only says "look again". Callers find out what changed with `Changes`, or by comparing `Index`.
- `Query` returns `ErrUnsupported` for text inside messages. Until there is a search index, IMAP `SEARCH BODY` has to read each
  message from object storage.

## How a write works

Neither database is asked for a multi-document transaction. Instead, the order of writes makes a crash recoverable.

```mermaid
sequenceDiagram
  participant S as SMTP server
  participant P as Mail store
  participant O as Object storage
  participant D as User's database
  S->>P: Deliver
  P->>O: 1. put raw message
  P->>D: 2. insert blob record
  P->>D: 3. insert email, change 4181, UID 57
  P->>D: 4. update mailbox, change 4182
  P->>D: 5. set account to 4182, if still the writer
  P-->>S: delivered
  P-->>P: wake IMAP and JMAP listeners
```

- **One writer.** A process must hold the account's `writer` lease to change it, and it makes one change at a time. Taking over
  raises `epoch`, so step 5 fails for a process that has lost the lease.
- **Conditional updates.** Every update names the `modSeq` it expects to replace, and does nothing if that has moved on.
- **Unclear results.** If a database write times out, the store repeats it until the answer is definite, before it starts another.
  Database timeouts are shorter than the lease, so a late write can't land under the next writer.
- **Recovery.** On opening an account, the store looks for anything numbered above the account's `modSeq`. If it finds some, a
  change was cut short, so it recounts the mailboxes and moves the account forward. The email in step 3 is kept.
- **Readers** read the account's `modSeq` first and the data second. They can only see too much, never too little.

**Several recipients.** Each user has their own copy in their own database, so delivery to all can't be atomic. If one fails,
plume asks the sender to retry, and `deliveryKey` (a hash of the sender and the message as sent) skips those who already have it.
This replaces the all-or-none rule in the current in-memory store.

## Raw messages in object storage

Objects are named `<blobPrefix>/<blobId>` and never change once written. `BlobStore` is deliberately small:

```go
type BlobStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get reads length bytes from offset, or to the end if length is -1.
	Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error]
}
```

`Account.Raw` and `Account.PartBody` join the two sides: they look up the email in the database, then stream the right bytes
from object storage. Lists, flags, threads and envelopes never touch object storage.

Clean-up deletes the object of an email destroyed more than 24 hours ago, unless another email uses it. It also removes
expired uploads, and objects older than a day that have no blob record. Deleting an account drops its database and its prefix.

## Rules for the database

The `MetaStore` driver may use only this list, which works on DocumentDB 1.2-0 and on Invar's `docdb` branch at `b364feb`:

| Use | Avoid | Why |
| --- | --- | --- |
| `$set`, `$unset` and whole-document replacement | `$inc`, `$push`, `$addToSet` | Not in Invar yet |
| Updates that match on `_id` and `modSeq` | Multi-document transactions | Not in Invar yet |
| `$eq`, `$in`, ranges, `$exists`, `$and`, `$or` | `$elemMatch`, regular expressions | Not in Invar yet |
| Projections of top-level fields | Projections of nested fields | Not in Invar yet |
| Plain and unique indexes | Partial, sparse and expiring indexes | Not in Invar yet |
| Notifications inside plume | Change streams | In neither |

`uidKeys` exists because of one more difference. A unique index on `placements.mailboxId` and `placements.uid` works in DocumentDB,
but Invar indexes every combination of the two, so it would refuse valid messages.

## Rules at the edges

- **Copying to a folder that already has the message** succeeds and returns the UID it has there. Copying a message into its
  own folder is refused, because a client that then deletes the original would lose the message.
- **Flags are shared between folders**, apart from `\Deleted`. Marking a message read in one folder marks it read in all.
- **`INBOX`** always exists and can't be deleted. Renaming it moves its messages to a new folder, as IMAP requires.
- **A folder with children** can't be deleted. Folder names can't contain `/`.
- **`\Recent`** is not supported. IMAP4rev2 removed it.

## Costs we accept

- Opening a mailbox over IMAP reads one small record for every message in it. That is fine for tens of thousands. Beyond that,
  the process that holds the lease can cache it.
- A flag change is up to three small writes, not one.
- If a plume process dies, its accounts can't be written until its lease expires, about a minute.

## Alternatives considered

- **A separate collection of placements.** Easier to query by UID, but every move or delete would span two collections with no
  transaction to hold them together. IMAP sessions load the UID list anyway.
- **DocumentDB transactions now, Invar later.** Less code today, but the store's guarantees would rest on something Invar lacks.
- **Raw messages in the database.** Documents are limited to 16 MB, and mailboxes would be slow and costly to copy or back up.
- **Naming objects by a hash of their content.** It saves little, as delivery headers make each copy differ, and it makes safe
  deletion harder.

## Next

1. Reshape `internal/store` around `Account`, with in-memory `MetaStore` and `BlobStore`.
2. Add the DocumentDB driver and the S3 driver, and run the same contract tests against every backend.
3. Add folders, `COPY`, `MOVE` and `APPEND` to IMAP, then JMAP.
