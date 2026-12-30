# plume

A small mail server in one Go binary. It receives mail over SMTP, keeps it in memory and serves it over IMAP. Everything
is lost when it stops.

## Run

You need Go 1.27 or later.

```bash
go build .
./plume --mailbox alice@example.com:secret
```

Send a message, then read it back:

```bash
printf 'From: bob@example.org\nTo: alice@example.com\nSubject: Hello\n\nLunch tomorrow?\n' |
  curl --crlf smtp://127.0.0.1:2525 --mail-from bob@example.org --mail-rcpt alice@example.com -T -
curl 'imap://127.0.0.1:1143/INBOX;MAILINDEX=1' -u alice@example.com:secret
```

## Options

Each option is a flag or an environment variable. The flag wins if both are set.

| Flag | Variable | Default | Purpose |
| --- | --- | --- | --- |
| `--mailbox` | `PLUME_MAILBOXES` | required | A mailbox, as `address:password`. Repeat the flag or separate with commas for more. Write a comma in a password as `\,` |
| `--smtp-addr` | `PLUME_SMTP_ADDR` | `127.0.0.1:2525` | Where to receive mail |
| `--imap-addr` | `PLUME_IMAP_ADDR` | `127.0.0.1:1143` | Where to serve IMAP |
| `--hostname` | `PLUME_HOSTNAME` | `localhost` | The name that the SMTP server gives for itself |
| `--max-message-bytes` | `PLUME_MAX_MESSAGE_BYTES` | 10 MiB | Larger messages are refused |
| `--max-mailbox-bytes` | `PLUME_MAX_MAILBOX_BYTES` | 64 MiB | Mail that does not fit is refused, and the sender can retry later |

Other users on the machine can see flags, so prefer the variable for real passwords.

## What it does and doesn't do

- It accepts mail only for the mailboxes it serves, and never relays. A message to several mailboxes reaches all of them or none.
- Messages are stored as they arrive, with `Return-Path` and `Received` headers added. HTML and attachments are neither
  blocked nor treated specially.
- Each user has one folder, `INBOX`. Clients can read, search, flag and delete mail, and `IDLE` reports new mail at once.
  Other folders, `COPY` and `APPEND` are refused.
- There is no TLS, no spam filtering and no SPF, DKIM or DMARC check. Keep it off the public internet for now.

## Layout

- `internal/store` holds the mail. It does not depend on SMTP or IMAP, so a JMAP server can use it too.
- `internal/smtpd` delivers to the store, with [go-smtp](https://github.com/emersion/go-smtp).
- `internal/imapd` serves the store, with [go-imap](https://github.com/emersion/go-imap) v2.

Run the tests with `go test -race ./...`.
