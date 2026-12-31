# plume

The [README](README.md) explains what plume does, how the code is laid out and how to run the tests. The
[data model](decisions/0000-data-model.md) has the rules for stored mail. Keep both true when you change something.

## Integration tests

`scripts/integration` runs every test on real servers, and so does every pull request. Extend the suite as part of each change that it doesn't
cover yet, in the same pull request:

- **Rules for mail, or a storage backend:** `internal/store`. Use `testservers.Each`, which runs a test in memory and on the servers.
- **SMTP or IMAP:** `internal/imapd`, also with `testservers.Each`.
- **Settings, starting, stopping, or what a real mail client does:** `integration_test.go`, which runs plume as a separate process.
- **A new way to write mail:** check what is left if plume or the database is killed halfway, as `TestKilledProcesses` and `TestKilledDatabase` do.
- **A new server or program that tests need:** add it to `compose.yaml` or the workflow, and to `scripts/integration`. Call
  `testservers.Missing` if it isn't there, so that the test is skipped on a laptop but fails on a pull request.

If you check something by hand, such as a crash or a mail client, add it to the suite so that it is checked every time. If you can't, say so in
the pull request.

A test that fails only sometimes may have found a real bug, because mail is written concurrently. Find the cause instead of running it again.
