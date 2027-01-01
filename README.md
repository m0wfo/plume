# plume

A small mail server in one Go binary. It receives mail over SMTP, serves it over IMAP and JMAP, and sends it through
[Amazon SES](https://aws.amazon.com/ses/) or another SMTP relay. It keeps mail in
[DocumentDB](https://github.com/documentdb/documentdb) and an S3-compatible bucket, or in memory to try it out.

## Run

You need Go 1.27 or later, and an identity provider that issues app passwords, such as
[oidc-lite](https://github.com/m0wfo/oidc-lite#app-passwords). plume keeps no passwords of its own.

1. In oidc-lite, add a client at `/admin/new-client` with a secret, and turn on **Mail server that takes app passwords**.
2. At `/admin/access`, give yourself access to it. Then create an app password on your account page.
3. Put your own email address in a file, `plume.yaml`:

   ```yaml
   oidc:
     issuer: https://id.example.com
     client_id: plume
   users:
     - email: alice@example.com
   ```

4. Start plume. `read` keeps the client secret out of your shell history:

   ```bash
   go build .
   read -rs PLUME_OIDC_CLIENT_SECRET && export PLUME_OIDC_CLIENT_SECRET
   ./plume --config plume.yaml
   ```

Mail is lost when plume stops, until you give it [somewhere to keep it](#keeping-mail).

Send a message, then read it back. The last command asks for the app password:

```bash
printf 'From: bob@example.org\nTo: alice@example.com\nSubject: Hello\n\nLunch tomorrow?\n' |
  curl --crlf smtp://127.0.0.1:2525 --mail-from bob@example.org --mail-rcpt alice@example.com -T -
curl 'imap://127.0.0.1:1143/INBOX;MAILINDEX=1' -u alice@example.com
```

[JMAP](#jmap) is at `http://127.0.0.1:8080`. To send mail too, [set up a relay](#sending-mail).

## Options

Each option is a flag or an environment variable. The flag wins if both are set.

| Flag | Variable | Default | Purpose |
| --- | --- | --- | --- |
| `--config` | `PLUME_CONFIG` | required | The file with the identity provider and the [users](#users) |
| none | `PLUME_OIDC_CLIENT_SECRET` | required | plume's client secret there. It is not a flag, because other users on the machine can see those |
| none | `PLUME_DATABASE_URI` | none | The `mongodb://` URI of the database. It is not a flag, because it has a password in it |
| none | `PLUME_RELAY_USERNAME`, `PLUME_RELAY_PASSWORD` | none | The credentials for `--relay-addr`. They are not flags either |
| `--database-prefix` | `PLUME_DATABASE_PREFIX` | `plume` | What the names of plume's databases begin with |
| `--s3-bucket` | `PLUME_S3_BUCKET` | none | The bucket for raw messages |
| `--s3-endpoint` | `PLUME_S3_ENDPOINT` | AWS | The URL of the object store, if it isn't AWS |
| `--smtp-addr` | `PLUME_SMTP_ADDR` | `127.0.0.1:2525` | Where to receive mail |
| `--imap-addr` | `PLUME_IMAP_ADDR` | `127.0.0.1:1143` | Where to serve IMAP. It has to be on this machine unless `--imap-proxy` is set |
| `--imap-proxy` | `PLUME_IMAP_PROXY` | `none` | What handles TLS in front of IMAP. See [TLS](#tls) |
| `--jmap-addr` | `PLUME_JMAP_ADDR` | `127.0.0.1:8080` | Where to serve [JMAP](#jmap). It has to be on this machine unless `--jmap-proxy` is set |
| `--jmap-proxy` | `PLUME_JMAP_PROXY` | `none` | What handles TLS in front of JMAP. See [TLS](#tls) |
| `--relay-addr` | `PLUME_RELAY_ADDR` | none | The SMTP server that [sends mail](#sending-mail), as `host:port`. Without it, nobody can send |
| `--submission-addr` | `PLUME_SUBMISSION_ADDR` | `127.0.0.1:1465` | Where mail apps [send mail](#sending-mail). It has to be on this machine unless `--submission-proxy` is set |
| `--submission-proxy` | `PLUME_SUBMISSION_PROXY` | `none` | What handles TLS in front of it. See [TLS](#tls) |
| `--hostname` | `PLUME_HOSTNAME` | `localhost` | The name that the SMTP servers give for themselves |
| `--max-message-bytes` | `PLUME_MAX_MESSAGE_BYTES` | 10 MiB | Larger messages are refused |
| `--max-mailbox-bytes` | `PLUME_MAX_MAILBOX_BYTES` | 64 MiB | The most mail to keep for each user. Mail that does not fit is refused, and the sender can retry later. Deleted mail doesn't count, but takes up space for another day |

## Keeping mail

Set both `PLUME_DATABASE_URI` and `--s3-bucket`. The bucket has to exist. plume creates its databases by using them: `plume`
for the list of accounts, and one for each account, such as `plume_a01kdq…`.

```bash
export PLUME_DATABASE_URI='mongodb://user:password@db.example.com:10260/?tls=true'
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=… AWS_REGION=…
./plume --config plume.yaml --s3-bucket mail --s3-endpoint https://s3.example.com
```

- **Database:** it needs transactions. Only DocumentDB 1.3 has been tested.
- **Bucket credentials** come from the usual AWS variables, files or machine role. They must allow `GetObject`, `PutObject` and `DeleteObject` on the
  objects, and `ListBucket` on the bucket. Don't let anything else write to or expire objects in it.
- **After a crash**, no confirmed mail is lost. DocumentDB can keep one account locked for 30 seconds, so new mail and flag changes for
  it wait. Creating accounts can wait as long. Raw messages that were left behind are deleted after a day.
- **Several plume processes** can share the same storage. But if mail arrives through one process, an `IDLE` connection on another
  doesn't report it yet. The client sees it at its next command. JMAP clients hear of it within 5 seconds.

## Sending mail

plume hands mail to an SMTP relay, with `STARTTLS` and a password. It is made for Amazon SES:

1. In SES, [verify the domain](https://docs.aws.amazon.com/ses/latest/dg/creating-identities.html) of your users' addresses with **Easy DKIM**, and add
   the DNS records that it shows. SES then signs every message with DKIM. plume doesn't sign, and has no keys.
2. A new AWS account can only send to verified addresses. [Ask for production access](https://docs.aws.amazon.com/ses/latest/dg/request-production-access.html)
   to send to everyone.
3. Create [SMTP credentials](https://docs.aws.amazon.com/ses/latest/dg/smtp-credentials.html) in the same region. They are not the same as AWS access keys.
4. Start plume with them, and with the [endpoint](https://docs.aws.amazon.com/general/latest/gr/ses.html) of the region:

   ```bash
   read -r PLUME_RELAY_USERNAME && export PLUME_RELAY_USERNAME
   read -rs PLUME_RELAY_PASSWORD && export PLUME_RELAY_PASSWORD
   ./plume --config plume.yaml --relay-addr email-smtp.eu-west-1.amazonaws.com:587
   ```

Ports 465 and 2465 don't work, because they expect TLS from the start. EC2 limits port 25.

Webmail sends over [JMAP](#jmap). Mail apps send over SMTP at `--submission-addr`, with the same address and app password as for IMAP.
They should use port 465 with TLS from the start, which a [proxy](#tls) has to handle.

- Everyone can send only from their own address.
- **If sending fails, the user hears at once**, and nothing is queued. plume tries for up to 45 seconds first, as long as the message can't have
  gone out yet.
- **Sometimes nobody knows whether a message went out**, because the connection broke or plume stopped before SES answered. plume then doesn't send it
  again by itself. The user is told, and can send it again, but the recipients may get it twice. If plume stopped, webmail's next try fails with
  that explanation and the one after it sends. plume can't warn mail apps in that case.
- **Bounces** go to the sender's own address, so they should arrive as mail if your domain's mail comes to plume.
  SES does this unless you turn [feedback forwarding](https://docs.aws.amazon.com/ses/latest/dg/monitor-sending-activity-using-notifications-email.html) off.
- **Messages go out as they are**, so signed and encrypted ones work. Only fields such as `Bcc` and `Sender` are removed.
- SES replaces the `Message-ID`. plume works out the new one from the answer, so that it can tell what a reply belongs to.
- A message can have 50 recipients and 40 MB. SES refuses [some types of file](https://docs.aws.amazon.com/ses/latest/dg/attachments.html).
- Messages between users of the same plume go through the relay as well.

## Users

The `--config` file lists who has a mailbox. plume reads it when it starts, and refuses to start if anything in it is wrong.

```yaml
oidc:
  issuer: https://id.example.com   # the identity provider that issues app passwords
  client_id: plume                 # plume's client ID there
users:
  - email: alice@example.com
  - email: bob@example.com
    sub: 0b9c6d1e-5a7f             # optional: Bob's user ID at the identity provider
```

If you remove a user, their account is disabled at the next start, and nothing is deleted. They can't sign in, and senders are asked to try again
later. Put them back to undo it.

To change someone's address, set their `sub` and the new address at the same time. Without the `sub`, plume can't tell that it is the same
person, and creates an empty mailbox.

With a `sub`, only that person can ever sign in. Without one, the mailbox goes to the first person who signs in with that address as their
verified email.

## Folders

A new account has `INBOX`, `Drafts`, `Sent`, `Archive`, `Junk` and `Trash`. They are marked with what they are for, so that mail apps use
the same ones. All but `INBOX` can be renamed or deleted, and are not created again. plume doesn't sort mail into them by itself.

- Folders can be in other folders, separated by `/`. Creating `Work/2026` also creates `Work`. A folder with others inside can't be deleted.
- **A message in two folders is one message.** It counts once towards the size limit, and marking it read in one folder marks it read in
  both. Deleting it from one folder leaves it in the other.
- Deleting a folder deletes the messages that are in no other folder.
- Subscriptions belong to the folder, so they go when it is deleted.

## JMAP

JMAP is for webmail and other apps that talk JSON over HTTP. plume has the [core](https://www.rfc-editor.org/rfc/rfc8620) and
[mail](https://www.rfc-editor.org/rfc/rfc8621) standards, and [sends mail](#sending-mail) if a relay is set up. Clients start at `/.well-known/jmap`, which leads to everything else:

```bash
curl http://127.0.0.1:8080/.well-known/jmap -u alice@example.com
```

- **It has** folders, threads, search with highlighted results, reading and changing mail, drafts with attachments, importing, uploads, downloads, and
  a stream of events for live updates.
- **Left out:** vacation replies, and push to phones through another service. Clients can see that from the session. Copying between accounts always fails, because every user has one.
- Each user has one sender identity, which can't be changed. A message can't be sent later or taken back, and submissions are not kept, so
  clients learn only from the answer whether a message was sent.
- Searching inside messages reads each one that the other conditions leave over, so it is slow in a large mailbox. Words in quotes have to be together.
- In one call, folders can't swap names, and a folder can't take the name of one that the call deletes.
- A message that an IMAP client has marked as deleted, but not removed yet, is not shown.
- One request can have 32 calls of 500 objects, and an account 8 requests and 50 event streams at a time. An upload can be as large as a
  message, and is deleted after about a day unless it became part of one.
- Web apps on any site can use it, but only with a password or token that they have.

## Signing in

The username is the email address and the password is an app password. plume asks the identity provider about it with
[token introspection](https://www.rfc-editor.org/rfc/rfc7662).

- A working app password must be for mail, be issued to plume, and belong to the [owner of the mailbox](#users). plume remembers
  the person, not the email, until it stops.
- Answers count for 5 minutes, and open connections are checked again as often. So a deleted app password can work for up to
  5 minutes more.
- If the identity provider can't answer, app passwords that it confirmed in the last hour keep working. Others get a temporary
  error, not "wrong password". Mail still arrives.
- Each network address can try 20 different wrong passwords in 5 minutes. After that, new ones get the temporary error.
- JMAP takes the same address and app password with HTTP Basic authentication. It also takes an app password alone as a `Bearer` token.
- A webmail app can also send the access token it got when the user signed in at oidc-lite. Add the app there as a client of its own, and
  choose plume under **Access to mail**. This needs [oidc-lite#15](https://github.com/m0wfo/oidc-lite/pull/15).
- App passwords are held only in memory, and never logged.

## TLS

plume has no TLS. A load balancer or similar has to handle it, and pass the plain connection on. Until you say so with
`--imap-proxy`, `--jmap-proxy` and `--submission-proxy`, plume serves IMAP and JMAP and takes mail from apps only on its own machine.

plume limits wrong passwords for each client address, so it has to know that address. Otherwise one attacker could stop everyone from
signing in on a new device. Choose how the proxy passes it on:

- `plain`: connections arrive with the client's own address, as from an AWS Network Load Balancer with client IP preservation.
- `proxy-protocol`: each connection starts with a [PROXY header](https://www.haproxy.org/download/3.0/doc/proxy-protocol.txt), as from
  Fly.io with the `proxy_proto` handler. Connections without one are refused. Don't use this with an AWS
  Network Load Balancer: it can hold the header back until the client sends something, and IMAP clients wait for the server first.

- `x-forwarded-for`, only for JMAP: the proxy adds the client's address at the end of that HTTP header, as an AWS Application Load Balancer does. On
  Fly.io, use `proxy-protocol` instead, because it ends the header with an address of its own.

The proxy in front of JMAP has to pass on the `Host` header, because the addresses in the session are built from it.

Make sure that only the proxy can reach plume's IMAP, JMAP and submission ports. Mail apps should use ports 993 and 465 with TLS from the
start, because plume does not offer `STARTTLS`.

## What it does and doesn't do

- On the port that receives mail, it accepts mail only for its users, and never relays. If a message to several users fails for one of them, the sender is asked to
  send it again, and the others don't get it twice. This needs a `Message-ID`, which mail servers add.
- Messages are stored as they arrive, with `Return-Path` and `Received` headers added. HTML and attachments are neither
  blocked nor treated specially.
- Mail apps can read, search, flag and delete mail, file it in [folders](#folders), and add drafts and sent mail. `IDLE` reports new mail
  at once.
- There is no spam filtering and no SPF, DKIM or DMARC check. SMTP has no `STARTTLS` either, so other servers deliver mail unencrypted.

## Layout

- `internal/store` has the rules for mail, such as UIDs, threads, counts and changes. It does not depend on
  SMTP, IMAP or JMAP. The [data model](decisions/0000-data-model.md) explains it.
- `internal/store/mongodb` keeps accounts and everything about mail except the raw messages, which are in `internal/store/s3`.
  `internal/store/memory` replaces both when plume runs without them. All implement the interfaces in `internal/store/backend.go`.
- `internal/smtpd` delivers to the store, and takes mail to send from mail apps, with [go-smtp](https://github.com/emersion/go-smtp).
- `internal/outbound` sends mail through the relay, also with go-smtp.
- `internal/message` takes messages apart: header fields, text and attachments.
- `internal/auth` checks app passwords.
- `internal/imapd` serves the store, with [go-imap](https://github.com/emersion/go-imap) v2.
- `internal/jmapd` serves the store over JMAP.

## Tests

`go test -race ./...` needs nothing else, but skips the tests on real servers. The integration suite runs all of them. It needs Docker, and
`mbsync` from the package `isync`:

```bash
scripts/integration                              # everything
scripts/integration -run TestSyncWithMbsync .    # or one test, with the arguments of go test
docker compose down                              # stops the servers
```

On Ubuntu 26.04, `mbsync` can't read the test's files in `/tmp` until you allow it, as the
[workflow](.github/workflows/checks.yml) does.

Every pull request runs it, and there a test that lacks a server or `mbsync` fails instead of being skipped. It covers:

- The store, and every SMTP, IMAP and JMAP test, on DocumentDB and an S3 server as well as in memory.
- Crashes while mail arrives: plume is killed, the database is killed, or the answer to a commit is lost. Also a crash while mail is sent.
- Sending, with a stand-in for SES that behaves as its documentation says, over SMTP with TLS. Nothing is tested against SES itself.
- plume as a separate process: a restart after a crash, and two copies of a mailbox that `mbsync` keeps the same, and a
  JMAP [client library](https://git.sr.ht/~rockorager/go-jmap) that reads mail and saves a draft.
