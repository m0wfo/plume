# 0. Data model

- **Status:** proposed, 30 December 2026
- **Scope:** the objects plume stores, where they live, and what the IMAP and JMAP servers can rely on. It does not cover
  sending mail, search inside message text, or login credentials.

## Summary

- **One database per account.** An account is one user's mailbox in one organisation. Someone with a mailbox in two organisations
  has two accounts, and can reach both with one login.
- **A small shared directory** holds organisations, domains, and which addresses and logins lead to which account.
- **JMAP's model is the stored model.** IMAP is derived from it. A message has one permanent ID, can be in several mailboxes,
  and has a separate IMAP UID in each.
- **Raw messages live in object storage**, one object per message. The database holds everything needed to list, sort,
  thread and sync mail without opening one.
- **Every change gets a number** from one counter per account. That number drives JMAP sync, IMAP updates and safe writes.
- **Any plume process can serve any account.** Each change is one database transaction, so processes don't need to coordinate
  with each other.
- **DocumentDB first, Invar next.** plume uses few database features. Transactions are the main one that Invar's Mongo API still
  needs.

## Decisions that are hard to reverse

| Decision | Why it is hard to change | Choice here |
| --- | --- | --- |
| Is a message in two folders one message or two? | Merging copies later means guessing which ones were the same | One message, chosen by Chris |
| Who may write to an account? | Every write path relies on the answer | Any process, using transactions, chosen by Chris |
| What an account is | Splitting or merging accounts changes every ID in them | One user in one organisation, with any number of addresses |
| ID format | Clients keep IDs for years | Random, prefixed, never reused ([IDs](#ids)) |
| How messages are threaded | JMAP forbids changing a message's thread | Fixed on arrival, never merged ([threads](#threads)) |
| Raw message bytes | They can't be rebuilt | Kept exactly as received, never rewritten |

These are easy to change later, so they need no decision now: indexes, previews and other parsed fields (rebuilt from the raw
message), how long deleted mail is remembered, bucket layout, and encrypting objects with a key per account (each blob record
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
  dir --> shared[("shared database<br/>organisations, domains,<br/>addresses, accounts, logins")]
  meta --> a[("one account's<br/>database")]
  meta --> b[("another account's<br/>database")]
  blob --> s3[("S3-compatible bucket<br/>one prefix per account")]
```

The rules live once, in the mail store. The three interfaces under it are thin, so a new backend is little code. DocumentDB
and Invar can share one `MetaStore` driver, and tests get an in-memory one.

**Shared database.** It has only what is needed to route a message or a login before the account is known:

| Collection | Fields |
| --- | --- |
| `organisations` | `_id` (organisation ID), `name`, `status`, `createdAt` |
| `domains` | `_id` (domain name), `orgId` |
| `accounts` | `_id` (account ID), `orgId`, `database`, `cluster`, `blobPrefix`, `status`, `createdAt` |
| `addresses` | `_id` (normalised address), `accountId` |
| `access` | `_id` (issuer, subject and account ID), `login` (issuer and subject, indexed), `accountId` (indexed) |

People's names, folder names, message counts, storage used, last login and app passwords all stay in the account's own database. `cluster`
names an entry in plume's configuration, so no connection secrets are stored here. It also lets one account move to Invar
while the rest stay on DocumentDB.

**Separate databases are not yet separate access.** In DocumentDB, a "database" is a label on tables in one Postgres database,
and plume connects to all of them. Until each account has its own Invar instance, plume's code is what keeps users apart. So a
store handle is opened for one account and has no way to name another.

## Organisations, accounts and logins

An organisation is what would otherwise be one Google Workspace. For example, Sam works for two of them:

```mermaid
flowchart LR
  login(["Sam's login"]) --> s1
  login --> s2
  subgraph acme [Acme]
    s1["Sam's Acme account<br/>sam@acme.example<br/>sam@acme-labs.example"]
  end
  subgraph birch [Birch]
    s2["Sam's Birch account<br/>sam@birch.example"]
  end
  s1 --> d1[("database")]
  s2 --> d2[("database")]
```

- **A domain belongs to one organisation**, which can have several. An account's addresses can use any of its organisation's
  domains, but not another organisation's. The directory checks this when an address is added.
- **Each account is fully separate**, with its own database, object prefix, IDs and change numbers. A message sent to both of Sam's
  accounts is stored twice.
- **A login is not an account.** One login can open several accounts, and `access` has one entry for each pair. This works whether the
  identity provider gives Sam one identity or one per organisation. It would also allow several people to share a mailbox.
- **Organisations manage only their own accounts.** The directory knows that one login opens accounts in both, but neither
  organisation is shown the other's.
- **Account IDs don't contain the organisation**, so an organisation can be renamed, or change domains, without touching any mail.

How a client picks an account:

- **IMAP** has one account per connection, chosen by the address used as the username. Any of the account's addresses works. Signing in
  with a token also needs an `access` entry for that login and account. Sam adds two accounts to their mail app.
- **JMAP** lists every account the login can open in its session object, and each request names one. So the webmail can show both
  mailboxes after one sign-in. Each has its own state, so they sync separately.

Adding an organisation means adding its record, its domains, and then an account, addresses and access for each user. How that is
driven from the identity provider is out of scope.

## Domain objects

```mermaid
erDiagram
  ORGANISATION ||--o{ DOMAIN : owns
  ORGANISATION ||--o{ ACCOUNT : has
  LOGIN }o--o{ ACCOUNT : "can open"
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

A **placement** is stored inside its email, so that filing, moving or deleting a message changes one document. A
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

An ID is one letter for its type (`o` organisation, `a` account, `m` email, `t` thread, `b` blob, `f` mailbox), then a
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

Each account's database has four collections. Comments mark fields that aren't obvious. `v` is the document's schema version.

**`account`** has one document:

```js
{
  _id: "account", v: 1,
  historyId: "h7k2",              // changes if the database is restored from a backup
  modSeq: NumberLong(4182),       // the last change
  changesFloor: NumberLong(900),  // changes up to here have been forgotten
  lastUidValidity: NumberLong(1798631261),
  usedBytes: NumberLong(73400320)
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

The unique indexes on `modSeq` and `uidKeys` are a safety net. Transactions already prevent duplicates, but if a bug breaks
that, the write fails instead of corrupting the mailbox.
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
	// ByLogin returns every account that a login can open, perhaps none.
	ByLogin(ctx context.Context, issuer, subject string) ([]AccountID, error)
	Open(ctx context.Context, id AccountID) (Account, error)
}

// Account is one user's mail in one organisation. It can't reach any other
// account, even one with the same login.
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
2. Each email changes completely or not at all, along with its folder's counts. A call that changes many may be split into several
   transactions, so it can stop partway. It returns a result for each email.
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

13. All of this holds whichever plume process handles each call.
14. `Deliver` puts the raw message in object storage first, then the database, so the database never points at a missing object.
15. Delivering the same message to the same account twice within 7 days stores it once.

**What the store does not promise**

- Nothing is atomic across accounts.
- `Watch` only says "look again", and may be a few seconds late if another process made the change. Callers find out what changed with `Changes`, or by comparing `Index`.
- `Query` returns `ErrUnsupported` for text inside messages. Until there is a search index, IMAP `SEARCH BODY` has to read each
  message from object storage.

## How a write works

Every change to an account is one transaction, and its **first statement adds to the account's `modSeq`**. That one rule does
most of the work:

```mermaid
sequenceDiagram
  participant S as SMTP server
  participant P as Any plume process
  participant O as Object storage
  participant D as Account's database
  S->>P: Deliver
  P->>O: put raw message
  P->>D: begin, add 2 to modSeq
  Note over D: other writers wait
  P->>D: read mailbox, get UID 57
  P->>D: insert email and blob record
  P->>D: update mailbox counts and next UID
  P->>D: commit
  P-->>S: delivered
```

- **Writers to one account take turns.** They all update the same document first, so the database orders them. Writers to
  different accounts never meet, which is what lets plume scale out by adding processes.
- **Syncing never misses a change.** Change numbers become visible in order, because a higher one can't commit before a lower one.
  Readers get the `modSeq` first and the data second, and need no transaction.
- **Snapshot isolation is enough.** Two writers to one account always conflict on that document, so the anomaly that
  serializable isolation prevents can't happen. The rule is also safe under DocumentDB's weaker default, read committed, because
  everything the transaction reads comes after it holds the document.
- **A crash leaves nothing half done.** The transaction rolls back. At worst, an unused object is left for clean-up.
- **A conflict is retried** by plume, from the start of the transaction. DocumentDB gives up waiting for a locked document after
  20 ms and returns `WriteConflict` without the label that makes the Go driver retry by itself.
- **An unclear commit is retried** too, as the Mongo API allows. If that still gives no answer, `Deliver` checks `deliveryKey`.
- **Transactions stay small.** Object storage is never touched inside one, and changes to many emails are split into batches.

This rule was tested on DocumentDB 1.2-0. Three clients with four writers each made 180 deliveries to one mailbox at about 300 a
second. No UID or count was wrong, and a reader syncing at the same time missed nothing.

### New mail in other processes

An IMAP `IDLE` connection may be on a different process from the one that delivers. Neither database has change streams today, so:

1. Within a process, `Watch` fires at once.
2. Across processes, each process reads `modSeq` every few seconds for the accounts that have a client waiting. That is one small
   read per account, however many clients are connected.

This needs no extra service. If a few seconds is too slow, or the reads cost too much, a message bus or change streams can sit
behind `Watch` later without changing anything above it. Losing a message on that bus would only cause a delay.

**Several recipients.** Each account has its own copy in its own database, so delivery to all can't be atomic. If one fails,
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

Clean-up can run in any process. It deletes the object of an email destroyed more than 24 hours ago, unless another email uses it. It also removes
expired uploads, and objects older than a day that have no blob record. It removes the blob record in a transaction before it
deletes the object, so no new email can start using an object that is about to go. Deleting an account drops its database and its
prefix.

## Rules for the database

The `MetaStore` driver may use only the first column. It works on DocumentDB 1.2-0. Invar's `docdb` branch at `b364feb` runs all of
it except the two marked rows.

| Use | Avoid |
| --- | --- |
| **Transactions on one account's database (Invar needs these)** | Transactions across databases |
| **`$inc` in `findAndModify` (Invar needs this)** | `$push`, `$addToSet` |
| `$set`, `$unset` and whole-document replacement | Update pipelines |
| `$eq`, `$in`, ranges, `$exists`, `$and`, `$or` | `$elemMatch`, regular expressions |
| Projections of top-level fields | Projections of nested fields |
| Plain and unique indexes | Partial, sparse and expiring indexes |
| Reading `modSeq` to notice changes | Change streams |

**What Invar needs for plume.** Its storage engine already has transactions with snapshot isolation. The Mongo API has to expose them:
sessions, `commitTransaction` and `abortTransaction`, and an error on conflict that says the transaction can be retried. `$inc` could be
replaced by a read and a conditional `$set`, but that means more retries when an account is busy.

One Invar process is the only writer to its storage, but it serves many clients, so many plume processes can share it.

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

- Writes to one account happen one at a time, however many processes there are. That limits one very busy mailbox, not plume as a
  whole.
- A flag change is a transaction of two or three small writes, not one.
- Opening a mailbox over IMAP reads one small record for every message in it. That is fine for tens of thousands. Beyond that, a
  process can cache the list and use `Changes` to keep it current.
- Processes with waiting clients keep reading `modSeq`, so an account's Invar instance can't go idle while a client is connected.
- plume can't run on Invar until its Mongo API has transactions.

## Alternatives considered

- **A separate collection of placements.** Easier to query by UID, but every move or delete would write more documents, and
  listing a folder would need a second read. IMAP sessions load the UID list anyway.
- **One plume process per account, holding a lease.** It needs no transactions, but it needs routing of each user's connections,
  recovery code, and a pause of about a minute when a process dies.
- **A change number per mailbox instead of per account.** Writers would collide less, but a move touches two mailboxes, and JMAP
  wants one state for all of an account's email.
- **Raw messages in the database.** Documents are limited to 16 MB, and mailboxes would be slow and costly to copy or back up.
- **Naming objects by a hash of their content.** It saves little, as delivery headers make each copy differ, and it makes safe
  deletion harder.

## Next

1. Reshape `internal/store` around `Account`, with in-memory `MetaStore` and `BlobStore`.
2. Add the DocumentDB driver and the S3 driver, and run the same contract tests against every backend.
3. Add folders, `COPY`, `MOVE` and `APPEND` to IMAP, then JMAP.
