# plume

A small mail server in one Go binary. It receives mail over SMTP, keeps it in memory and serves it over IMAP. Everything
is lost when it stops.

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
| `--config` | `PLUME_CONFIG` | required | The file with the identity provider and the [users](#users) |
| none | `PLUME_OIDC_CLIENT_SECRET` | required | plume's client secret there. It is not a flag, because other users on the machine can see those |
| `--smtp-addr` | `PLUME_SMTP_ADDR` | `127.0.0.1:2525` | Where to receive mail |
| `--imap-addr` | `PLUME_IMAP_ADDR` | `127.0.0.1:1143` | Where to serve IMAP. It has to be on this machine unless `--imap-proxy` is set |
| `--imap-proxy` | `PLUME_IMAP_PROXY` | `none` | What handles TLS in front of IMAP. See [TLS](#tls) |
| `--hostname` | `PLUME_HOSTNAME` | `localhost` | The name that the SMTP server gives for itself |
| `--max-message-bytes` | `PLUME_MAX_MESSAGE_BYTES` | 10 MiB | Larger messages are refused |
| `--max-mailbox-bytes` | `PLUME_MAX_MAILBOX_BYTES` | 64 MiB | The most mail to keep for each user. Mail that does not fit is refused, and the sender can retry later. Deleted mail doesn't count, but uses memory for another day |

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

With a `sub`, only that person can ever sign in. Without one, the mailbox goes to the first person who signs in with that address as their
verified email.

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
- App passwords are held only in memory, and never logged.

## TLS

plume has no TLS. A load balancer or similar has to handle it, and pass the plain connection on. Until you say so with
`--imap-proxy`, plume serves IMAP only to its own machine.

plume limits wrong passwords for each client address, so it has to know that address. Otherwise one attacker could stop everyone from
signing in on a new device. Choose how the proxy passes it on:

- `plain`: connections arrive with the client's own address, as from an AWS Network Load Balancer with client IP preservation.
- `proxy-protocol`: each connection starts with a [PROXY header](https://www.haproxy.org/download/3.0/doc/proxy-protocol.txt), as from
  Fly.io with the `proxy_proto` handler. Connections without one are refused. Don't use this with an AWS
  Network Load Balancer: it can hold the header back until the client sends something, and IMAP clients wait for the server first.

Make sure that only the proxy can reach plume's IMAP port. Mail apps should use port 993 with TLS from the start, because plume
does not offer `STARTTLS`.

## What it does and doesn't do

- It accepts mail only for its users, and never relays. If a message to several users fails for one of them, the sender is asked to
  send it again, and the others don't get it twice. This needs a `Message-ID`, which mail servers add.
- Messages are stored as they arrive, with `Return-Path` and `Received` headers added. HTML and attachments are neither
  blocked nor treated specially.
- Clients can read, search, flag and delete mail, and `IDLE` reports new mail at once. The store has folders, but IMAP shows only
  `INBOX` so far, and refuses `COPY` and `APPEND`.
- There is no spam filtering and no SPF, DKIM or DMARC check. SMTP has no `STARTTLS` either, so other servers deliver mail unencrypted.

## Layout

- `internal/store` has the rules for mail, such as UIDs, threads, counts and changes. It does not depend on SMTP or IMAP, so a JMAP
  server can use it too. The [data model](decisions/0000-data-model.md) explains it.
- `internal/store/memory` is where the store keeps everything for now. Other backends implement the interfaces in
  `internal/store/backend.go`.
- `internal/smtpd` delivers to the store, with [go-smtp](https://github.com/emersion/go-smtp).
- `internal/auth` checks app passwords.
- `internal/imapd` serves the store, with [go-imap](https://github.com/emersion/go-imap) v2.

Run the tests with `go test -race ./...`.
