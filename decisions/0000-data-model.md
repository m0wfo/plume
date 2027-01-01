# 0. Data model

- **Status:** proposed, 30 December 2026
- **Scope:** the objects plume stores, where they live, and what the IMAP and JMAP servers can rely on. It does not cover
  search inside message text, a sign-in page, or creating databases.

## Summary

- **One database per account.** An account is the mailbox of one user in the identity provider. A small shared directory says which
  address and which login lead to it.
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
| What an account is | Splitting or merging accounts changes every ID in them | One user in the identity provider |
| What links an account to its user | Following the wrong thing can orphan mail, or give it to someone else | The identity provider's fixed user ID, not the email address |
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
  jmap[JMAP server] --> store
  store["mail store<br/>IDs, UIDs, changes, threads, counts"]
  store --> dir[Directory]
  store --> meta[MetaStore]
  store --> blob[BlobStore]
  dir --> shared[("shared database<br/>addresses, accounts")]
  meta --> a[("one account's<br/>database")]
  meta --> b[("another account's<br/>database")]
  blob --> s3[("S3-compatible bucket<br/>one prefix per account")]
```

The rules live once, in the mail store. The three interfaces under it are thin, so a new backend is little code. DocumentDB
and Invar can share one `MetaStore` driver, and tests get an in-memory one.

**Shared database.** It has only what is needed to route a message or a login before the account is known:

| Collection | Fields |
| --- | --- |
| `accounts` | `_id` (account ID), `issuer`, `subject`, `loginKey` (both of them, unique), `disabled`, `createdAt` |
| `addresses` | `_id` (normalised address), `accountId` (indexed) |

People's names, folder names, message counts, storage used and last login all stay in the account's own database. For now, the
account ID gives the name of its database and the prefix of its objects. A `cluster` field can be added when the first account moves
to Invar while the rest stay on DocumentDB. It would name an entry in plume's configuration, so that no connection secrets are stored here.

**Creating databases is not plume's job.** plume uses a database that already exists, and creates only the collections and indexes
inside it. How Invar routes plume to a tenant's database is left open. For now, plume shares one driver client per cluster and picks
the account's database by name, which the driver sends with every command. The `MetaStore` driver does this in one place, so it can
change later without touching anything else.

**Separate databases are not yet separate access.** In DocumentDB, a "database" is a label on tables in one Postgres database,
and plume connects to all of them. Until each account has its own Invar instance, plume's code is what keeps users apart. So a
store handle is opened for one account and has no way to name another.

## Accounts, logins and addresses

plume is one uniform service, divided only into accounts. It has no notion of an organisation or workspace.

```mermaid
flowchart LR
  u1(["user sam@acme.example"]) --> a1["account"] --> d1[("database")]
  u2(["user sam@birch.example"]) --> a2["account"] --> d2[("database")]
```

- **One user, one account.** The identity provider treats an email address as one user. Someone with mailboxes in two companies is
  two users with two addresses, so they have two separate accounts and sign in to each.
- **An account is linked by the token's issuer and subject (`sub`), not by email.** In oidc-lite, `sub` is a random ID that is never
  changed or reused. If someone's email changes, they keep their mail, and only the `addresses` row changes.
- **A new user never inherits mail by having the same email.** If a user is deleted and created again, they get a new `sub`. The
  address still belongs to the old account until an administrator moves it.
- **Each account has one address for now.** Addresses have their own collection, so an alias can later be one more row that points to
  the same account, with no migration. Whether aliases and groups are managed in plume or the identity provider is a later decision.
- **An account must exist before mail can arrive for it**, so plume reads its [list of users](#the-list-of-users) from a file.

IMAP finds the account by the address used as the username, and checks that any token's issuer and subject match it. JMAP finds it
from the token, and lists that one account.

### The list of users

For now, plume learns about users from a YAML file, as Chris suggested. The details are proposed here:

```yaml
oidc:
  issuer: https://id.mowforth.com
  client_ids: [plume-webmail]    # tokens issued to any other client are refused

users:
  - email: sam@acme.example
  - email: kim@birch.example
    sub: 0b9c6d1e-…              # optional, links the account without waiting for a sign-in
```

The file holds no secrets. At startup, plume copies it into the shared directory. Everything else reads the directory, not the file, so
syncing with the identity provider can replace the file later.

- **A new entry creates the account at once**, so mail can arrive before the person has ever signed in.
- **The first sign-in links it.** If the account has no `sub` yet, and the identity provider confirms the listed email as verified, plume
  saves the issuer and `sub`. This works from the webmail or a mail app. After that, only those count. A `sub` that is already linked to one account can't be linked to another.
- **To change someone's email**, edit the entry and give it their `sub`. Without the `sub`, plume can't tell a changed address from a new
  person, so it would start an empty account.
- **Removing an entry disables the account, and never deletes mail.** Sign-in stops, and senders get a temporary error, so a mistake in
  the file can be fixed before mail bounces. Putting the entry back restores everything.
- **A bad file changes nothing.** plume refuses to start if the file is invalid, has no users, or lists an address twice.
- **Every process needs the same file.** Loading it is safe to repeat, or to finish after a crash, so processes can start in
  any order.

Until an account is linked, whoever has that email in the identity provider can claim it. That is acceptable because one person
controls both lists. oidc-lite marks every email as verified, but for users added by hand it relies on that person having checked.

### Signing in from a mail app

plume keeps no passwords. The identity provider will issue long-lived tokens for mail apps, as Chris suggested, and people paste one in
as the password. To them it is just a password. oidc-lite can't issue these yet, so this depends on separate work there.

```mermaid
sequenceDiagram
  participant A as Mail app
  participant P as plume
  participant I as Identity provider
  A->>P: LOGIN sam@acme.example, token
  P->>I: is this token active?
  I-->>P: active, sub, scope
  Note over P: checks that sub owns that address
  P-->>A: signed in
```

- **The token is an opaque random string.** A signed ML-DSA token would be several kilobytes long, and couldn't be revoked before it
  expired.
- **plume asks the identity provider about it**, using [token introspection](https://datatracker.ietf.org/doc/html/rfc7662). The answer
  must say that the token is active, was issued for mail, and belongs to the `sub` linked to the address used as the username. For an
  account that isn't linked yet, it must also include the verified email.
- **A yes is remembered for 5 minutes**, in memory, under a hash of the token. Connections that stay open are checked again as often. So
  revoking a token, or blocking a user, reaches mail apps within about 5 minutes.
- **If the identity provider can't be reached**, tokens confirmed in the last hour keep working. Others get a temporary error, not "wrong
  password", so that mail apps don't ask people for a new one.
- **Failed attempts are limited** for each network address, so guesses don't turn into a flood of requests to the identity provider.
- **Tokens are accepted only over TLS**, and are never logged or stored.
- **plume needs its own credentials** to ask these questions. They come from the environment, not the YAML file.

Mail apps that support OAuth could sign in directly later, but few can use a private identity provider today. Thunderbird can
[from version 156](https://support.mozilla.org/kb/tb-custom-oauth), if set up by hand.

## Domain objects

```mermaid
erDiagram
  LOGIN ||--|| ACCOUNT : opens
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
| Placement `deleted` | The email is [not in that mailbox](#deleted-in-jmap) | `\Deleted`, in that mailbox only |
| Keywords | `keywords`, such as `$seen` | `\Seen`, `\Answered`, `\Flagged`, `\Draft` and custom flags |
| `modSeq` | State strings | `MODSEQ`, if CONDSTORE is added |
| Email ID, thread ID, mailbox ID | `id`, `threadId`, `mailboxIds` | `EMAILID`, `THREADID`, `MAILBOXID`, if OBJECTID is added |

All JMAP types share one state: the account's `modSeq`, after its `historyId`. A client may hear that emails changed when only a mailbox did, and then
gets an empty list. Partway through a long list of changes, the state also has the number where the list began. Without it, an email that arrived
after that and has changed since would be reported as changed, although the client never heard of it.

Sequence numbers are not stored. They depend on what one IMAP connection has been told, so the IMAP server keeps them.

### Deleted in JMAP

[JMAP forbids](https://datatracker.ietf.org/doc/html/rfc8621#section-4.1.1) showing a message that an IMAP client has marked `\Deleted` but not
removed yet. So to JMAP, an email isn't in a mailbox where it is marked, and if that is all of its mailboxes, it doesn't exist:

- It is in no list, thread, search or count. Changing or destroying it fails as if it weren't there.
- Marking it counts as destroying it. If the mark is cleared, it is created again, with the same ID. `toggledModSeq` has the last such change.
- A mailbox that has only such emails can be destroyed as if it were empty.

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

Amazon SES replaces the message ID of a sent email. plume works out the new one from the answer and adds it to the `threadKeys` of the sender's copy,
so that replies find it. The message itself stays as it is. If plume stops before that, the first reply starts a new thread.

## Documents

Each account's database has three collections. Comments mark fields that aren't obvious. `v` is the document's schema version.

**`account`** has one document:

```js
{
  _id: "account", v: 1,
  historyId: "h7k2",              // changes if the database is restored from a backup
  modSeq: NumberLong(4182),       // the last change
  changesFloor: NumberLong(900),  // changes up to here have been forgotten
  lastUidValidity: NumberLong(1798631261),
  transactions: NumberLong(977),  // every transaction starts by raising this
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
  counts: { emails: 57, unreadEmails: 3, threads: 41, unreadThreads: 2, deleted: 1 },  // deleted ones are in no other count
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
  threadKeys: ["9f2c…", "41ab…"],               // hashed message IDs, at most 100, not all from the message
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
  toggledModSeq: NumberLong(4181),              // the last change that hid it from JMAP or showed it again, if any

  parser: 1,                                    // everything below can be rebuilt from the raw message
  envelope: { subject: "Re: Lunch tomorrow?", sentAt: ISODate("…"), from: [{ name: "Bob", email: "bob@example.org" }],
              to: […], cc: […], bcc: […], replyTo: […], sender: […], messageId: […], inReplyTo: […], references: […] },
  preview: "Sounds good, see you at…", hasAttachment: true
}
```

- `keywords` is an array, not an object, because keywords can contain `.` and start with `$`, which are awkward in field names.
- The MIME structure is not stored. plume limits messages to 10 MiB by default, so it reads the whole message to show its text or an
  attachment. The byte range of each part could be added later.
- `parser` is missing from emails that were stored before previews were. They are then read from the raw message.
- Parsed fields have size limits. A message that exceeds them is marked, and read from its raw form instead.

**Deleted emails** shrink to a marker, in place: `_id`, `threadId`, `uidKeys`, `deliveryKey`, `size`, `receivedAt`, `createdModSeq`,
`modSeq`, `toggledModSeq`, `destroyedAt`, and `blobId` until the object is gone. No subject, address or preview is kept. A deleted mailbox does the same.
Markers go after 30 days, the period for which
[JMAP asks servers to remember changes](https://datatracker.ietf.org/doc/html/rfc8620#section-5.2).

**Uploads** over JMAP are objects without a record. An email that uses one gets an object of its own, and [clean-up](#raw-messages-in-object-storage)
removes the upload after about a day.

### Indexes

| Collection | Index | Used for |
| --- | --- | --- |
| `emails` | `modSeq`, unique | Changes since a state |
| `emails` | `uidKeys`, unique | Stops a UID being given out twice |
| `emails` | `placements.mailboxId, receivedAt desc, _id` | Listing a mailbox, newest first |
| `emails` | `threadId, receivedAt` | Showing a thread |
| `emails` | `threadKeys`, `deliveryKey`, `blobId`, `destroyedAt`, each alone | Threading, repeated deliveries, clean-up |
| `mailboxes` | `modSeq` and `nameKey`, both unique | Changes, and no two siblings with one name |

The unique indexes on `modSeq` and `uidKeys` are a safety net. Transactions already prevent duplicates, but if a bug breaks
that, the write fails instead of corrupting the mailbox.
A deleted mailbox sets `nameKey` to `#` and its ID, and a deleted email does the same with `uidKeys`, because an empty value would
collide with other empty ones. An account without a login does it with `loginKey`.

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

// Emails that are marked \Deleted are only in Deleted.
type MailboxCounts struct{ Emails, UnreadEmails, Threads, UnreadThreads, Deleted int64 }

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

	Envelope Envelope
	Content  Content // the preview, and whether there is an attachment

	Created, Changed, Toggled ModSeq
}

type Envelope struct {
	Subject                            string
	SentAt                             time.Time
	From, Sender, ReplyTo, To, CC, BCC []Address
	MessageID, InReplyTo, References   []string
}

type Address struct{ Name, Email string }
```

## The store boundary

IMAP, JMAP and SMTP use only this. They never see BSON, bucket keys or the database driver.

```go
// Accounts finds accounts through the shared directory.
type Accounts interface {
	ByAddress(ctx context.Context, address string) (AccountID, error)
	ByLogin(ctx context.Context, issuer, subject string) (AccountID, error)
	Address(ctx context.Context, id AccountID) (string, error)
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
	// List returns the emails in a mailbox, or all of them, without their
	// envelopes and previews. JMAP queries start with it.
	List(ctx context.Context, id MailboxID) ([]Email, State, error)
	// Index returns the UID, flags and change number of every email in a
	// mailbox, in UID order. An IMAP session loads it on SELECT.
	Index(ctx context.Context, id MailboxID) ([]IndexEntry, State, error)

	// Raw returns the exact message: Email.Size bytes.
	Raw(ctx context.Context, id EmailID) (io.ReadCloser, error)
	// Blob returns a raw message or an upload.
	Blob(ctx context.Context, id BlobID) (io.ReadCloser, error)
	Upload(ctx context.Context, data []byte) (BlobID, error)

	Deliver(ctx context.Context, d Delivery) (Email, error)
	Add(ctx context.Context, a NewEmail) (Email, error) // IMAP APPEND, JMAP Email/import
	// AddMessageID makes replies to another message ID find an email's thread.
	AddMessageID(ctx context.Context, own, seen string) (found bool, err error)
	Update(ctx context.Context, changes []EmailUpdate) ([]Result, error)
	// Remove takes emails out of one mailbox. An email in no other mailbox is
	// destroyed.
	Remove(ctx context.Context, from MailboxID, ids []EmailID) ([]Result, error)
	Destroy(ctx context.Context, ids []EmailID) (missing []EmailID, err error)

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
	IfUnchangedSince ModSeq    // 0 for no condition
	IfPlaced         Placement // the UID it must have in a mailbox, zero for no condition
	AddKeywords      []Keyword
	RemoveKeywords   []Keyword
	SetKeywords      *[]Keyword
	AddTo            []MailboxID
	RemoveFrom       []MailboxID
	SetMailboxes     *[]MailboxID // instead of the two above
	HideDeleted      bool         // JMAP: treat mailboxes where it is marked \Deleted as above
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
- Nothing searches inside messages quickly. Until there is a search index, IMAP `SEARCH BODY` and JMAP's `text` and `body` filters have to read each
  message that the other conditions leave over from object storage.

## How a write works

Every change to an account is one transaction, and its **first statement adds to the account's `transactions` counter**. That one
rule does most of the work:

```mermaid
sequenceDiagram
  participant S as SMTP server
  participant P as Any plume process
  participant O as Object storage
  participant D as Account's database
  S->>P: Deliver
  P->>O: put raw message
  P->>D: begin, add 1 to transactions
  Note over D: other writers wait
  P->>D: read mailbox, get UID 57
  P->>D: insert email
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
- **An unclear commit is sent again**, as the Mongo API allows, but the transaction is never run again. If there is still no answer, the
  caller gets an error. The sender then delivers the message again, and `deliveryKey` recognises it.
- **A process that dies in the middle of a transaction** leaves the account locked until DocumentDB gives up on it, after 30 seconds.
  Others wait up to 45 seconds for the lock.
- **Transactions stay small.** Object storage is never touched inside one, and changes to many emails are split into batches.

This rule was tested on DocumentDB 1.2-0. Three clients with four writers each made 180 deliveries to one mailbox at about 300 a
second. No UID or count was wrong, and a reader syncing at the same time missed nothing.

Crash recovery was tested on DocumentDB 1.3-0: with plume processes killed while they wrote to one account, with commit replies lost, and
with the database itself killed. No confirmed message was lost or stored twice.

### New mail in other processes

An IMAP `IDLE` connection or a JMAP event stream may be on a different process from the one that delivers. Neither database has change streams today, so:

1. Within a process, `Watch` fires at once.
2. Across processes, each JMAP event stream reads `modSeq` every 5 seconds. That is one small read for each stream. IMAP `IDLE` doesn't do this yet.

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

`Account.Raw` joins the two sides: it looks up the email in the database, then streams the message from object storage. Lists, flags, threads and envelopes never touch object storage.

Clean-up can run in any process. It deletes the object of an email destroyed more than 24 hours ago, unless another email uses it. It also removes
expired uploads, and objects older than a day that no email uses. A new email always brings a new object, so nothing can start using one that is about
to go. Deleting an account empties its database and its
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
  own folder is refused, because a client that then deletes the original would lose the message. If the message is marked `\Deleted` in
  the target folder, copying or moving it there clears the mark.
- **A message that another client has moved away** is gone from its old folder, even if it has come back since, because it has a new UID.
  Commands about the old UID don't touch it.
- **Flags are shared between folders**, apart from `\Deleted`. Marking a message read in one folder marks it read in all.
- **`INBOX`** always exists and can't be deleted. Renaming it moves its messages to a new folder, as IMAP requires.
- **A folder with children** can't be deleted. Folder names can't contain `/`.
- **A new account** has `INBOX`, `Drafts`, `Sent`, `Archive`, `Junk` and `Trash`, each with its role. If apps created their own, each would
  use other names. All but `INBOX` can be deleted.
- **If a folder is deleted while a client has it open**, the client is told that all of its messages are gone.
- **A JMAP client can't send a message's last mailbox away.** It has to destroy the message instead.
- **`ifInState`** is checked once, before the first change of a JMAP call. Another client can still change something in the meantime, but each patch
  changes only the keywords and mailboxes that it names.
- **Sending isn't stored.** A message is sent during the JMAP or SMTP call that submits it, and there is no queue. While a draft
  is being sent over JMAP, it has the keyword `$submitpending`. If plume stops in the meantime, the draft stays where it is and keeps the keyword. The
  next try to send it is refused, because it may have been sent already, and removes the keyword. So the user decides whether to send it again.
- **A subscription** is a property of the folder, as in JMAP, and is deleted with it.
- **`\Recent`** is not supported. IMAP4rev2 removed it.

## Costs we accept

- Writes to one account happen one at a time, however many processes there are. That limits one very busy mailbox, not plume as a
  whole.
- A flag change is a transaction of two or three small writes, not one.
- A JMAP query reads a small record for every message in the folder, or in the account if no folder is given. `Email/queryChanges` does too.
- Opening a mailbox over IMAP reads one small record for every message in it. That is fine for tens of thousands. Beyond that, a
  process can cache the list and use `Changes` to keep it current.
- Processes with waiting clients keep reading `modSeq`, so an account's Invar instance can't go idle while a client is connected.
- Signing in depends on the identity provider being up. Mail is still delivered when it isn't.
- plume can't run on Invar until its Mongo API has transactions.

## Alternatives considered

- **App passwords kept by plume.** No dependency on the identity provider, but a second sign-in system to secure, and blocking a user
  there would leave their mail apps signed in.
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

1. Reshape `internal/store` around `Account`, with in-memory `MetaStore` and `BlobStore`, and read the list of users.
2. Add the DocumentDB driver and the S3 driver, and run the same contract tests against every backend.
3. Add folders, `COPY`, `MOVE` and `APPEND` to IMAP.
4. Add JMAP.
