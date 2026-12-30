# plume

A small mail server in one Go binary. It receives mail over SMTP, keeps it in memory and serves it over IMAP. Everything
is lost when it stops.

## Run

You need Go 1.27 or later, and an identity provider that issues app passwords, such as
[oidc-lite](https://github.com/m0wfo/oidc-lite#app-passwords). plume keeps no passwords of its own.

1. In oidc-lite, add a client at `/admin/new-client` with a secret, and turn on **Mail server that takes app passwords**.
2. At `/admin/access`, give yourself access to it. Then create an app password on your account page.
3. Start plume with your own email address. `read` keeps the client secret out of your shell history:

   ```bash
   go build .
   read -rs PLUME_OIDC_CLIENT_SECRET && export PLUME_OIDC_CLIENT_SECRET
   ./plume --mailbox alice@example.com --oidc-issuer https://id.example.com --oidc-client-id plume
   ```

Send a message, then read it back. The last command asks for the app password:

```bash
printf 'From: bob@example.org\nTo: alice@example.com\nSubject: Hello\n\nLunch tomorrow?\n' |
  curl --crlf smtp://127.0.0.1:2525 --mail-from bob@example.org --mail-rcpt alice@example.com -T -
curl 'imap://127.0.0.1:1143/INBOX;MAILINDEX=1' -u alice@example.com
```

## Options

Each option is a flag or an environment variable. The flag wins if both are set.

| Flag | Variable | Default | Purpose |
| --- | --- | --- | --- |
| `--mailbox` | `PLUME_MAILBOXES` | required | The address of a mailbox. Repeat the flag or separate with commas for more |
| `--oidc-issuer` | `PLUME_OIDC_ISSUER` | required | The identity provider that issues app passwords, such as `https://id.example.com` |
| `--oidc-client-id` | `PLUME_OIDC_CLIENT_ID` | required | plume's client ID there |
| none | `PLUME_OIDC_CLIENT_SECRET` | required | plume's client secret there. It is not a flag, because other users on the machine can see those |
| `--smtp-addr` | `PLUME_SMTP_ADDR` | `127.0.0.1:2525` | Where to receive mail |
| `--imap-addr` | `PLUME_IMAP_ADDR` | `127.0.0.1:1143` | Where to serve IMAP. It has to be on this machine, because there is no TLS yet |
| `--hostname` | `PLUME_HOSTNAME` | `localhost` | The name that the SMTP server gives for itself |
| `--max-message-bytes` | `PLUME_MAX_MESSAGE_BYTES` | 10 MiB | Larger messages are refused |
| `--max-mailbox-bytes` | `PLUME_MAX_MAILBOX_BYTES` | 64 MiB | Mail that does not fit is refused, and the sender can retry later |

## Signing in

The username is the email address and the password is an app password. plume asks the identity provider about it with
[token introspection](https://www.rfc-editor.org/rfc/rfc7662).

- A working app password must be for mail, be issued to plume, and belong to the owner of the mailbox. The owner is the first person
  to sign in with that address as their verified email. plume then remembers the person, not the email, until it stops.
- Answers count for 5 minutes, and open connections are checked again as often. So a deleted app password can work for up to
  5 minutes more.
- If the identity provider can't answer, app passwords that it confirmed in the last hour keep working. Others get a temporary
  error, not "wrong password". Mail still arrives.
- Each network address can try 20 different wrong passwords in 5 minutes. After that, new ones get the temporary error.
- App passwords are held only in memory, and never logged.

## What it does and doesn't do

- It accepts mail only for the mailboxes it serves, and never relays. A message to several mailboxes reaches all of them or none.
- Messages are stored as they arrive, with `Return-Path` and `Received` headers added. HTML and attachments are neither
  blocked nor treated specially.
- Each user has one folder, `INBOX`. Clients can read, search, flag and delete mail, and `IDLE` reports new mail at once.
  Other folders, `COPY` and `APPEND` are refused.
- There is no TLS, so plume refuses to serve IMAP to other machines. There is no spam filtering and no SPF, DKIM or DMARC check either. Keep it off the public internet for now.

## Layout

- `internal/store` holds the mail. It does not depend on SMTP or IMAP, so a JMAP server can use it too.
- `internal/smtpd` delivers to the store, with [go-smtp](https://github.com/emersion/go-smtp).
- `internal/auth` checks app passwords.
- `internal/imapd` serves the store, with [go-imap](https://github.com/emersion/go-imap) v2.

Run the tests with `go test -race ./...`.
