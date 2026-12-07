# SFTP

The SFTP connector (`config.type: "sftp"`) transfers files over SFTP. It works both as a source (consumer) and a destination (producer). Both use the same connection fields; each role adds a few of its own.

## As a source (consumer)

A consumer node connects to a remote SFTP server, reads files from a directory, and emits them into the pipeline. The `after_action` setting controls what happens to a file once it has been read.

### What gets published, and when again

The consumer remembers which files it published, with the size and modification time each had, in the connection's checkpoint (one per tenant, connection and node). It survives restarts, deploys and the nightly park, so with `after_action: "none"` a file left in the folder is published once, not again at every start (#538).

- **First start.** Every file already in the folder is published. A start after the host, port, username or folder was edited counts as a first start too.
- **Replaced file.** A file overwritten under the same name (its size or modification time changed) is published again, once.
- **Deleted, then added again.** A file that a poll finds gone from the folder is forgotten; if it comes back it is published again. One deleted and put back between two polls with the same size and modification time (`scp -p`, `rsync -t`) looks unchanged and is not.
- **Failed after-action.** If `delete` or `move` fails, the file is still counted as published and is not published again. The consumer tries the `delete` or `move` again at later polls: one minute after the failure, then 2, 4, 8 minutes and so on, up to one hour between tries (#640). Each try that fails logs one warning (`after-action failed`, with `failures` and `retry_in`); a try that works logs `after-action done on retry`. A file someone else removes in the meantime is dropped from the retries. After a restart the consumer tries every such file once at its first poll, and at most 20 files per poll, made before the poll publishes anything, so a folder full of leftovers is cleared over a few polls. The file must still match `file_pattern`; a file the pattern no longer selects is left alone. Only a file that looks as it did when it was published is retried (same size and modification time); a replaced one is published again first. A file replaced after the poll listed the folder, but before its retry a moment later, is deleted or moved unpublished; so is one replaced with the same size and modification time (`scp -p`, `rsync -t`), which the list of published files can't tell from the old one. A `move` onto a name that already exists in `move_dir` replaces it, as on the first try; on a server without the `posix-rename@openssh.com` extension that rename fails and keeps failing until the name in `move_dir` is removed.
- **Checkpoint unreadable.** If the database can't be read at start, the consumer publishes nothing and logs `Could not read which files were already published`. It tries again at every poll and carries on as normal once the read works. A one-shot connection (`poll_interval_seconds: 0`) ends with status `error` instead.
- **Two pollers at once.** During a deploy the old and the new pod can both poll the connection. Each notices the other's save and merges it before writing. If both save at the same instant, one of them can briefly keep saving where the other no longer reads. It checks again after at most 8 saves or 5 minutes, whichever comes first, and writes the full list then. A restart before that can publish the files from those saves once more (#723).
- **Checkpoint damaged.** If the saved list is there but can't be decoded (a hand edit, or another version's format), it counts as no saved list: the consumer logs one warning, `The saved list of published files can't be decoded`, publishes every file in the folder as on a first start, and replaces the row at its next save. Files published before may go out once more; none is skipped. If only the small row of recent changes is damaged, the rest of the list is kept and only the files published since the last full save go out again (#617).
- **Crash.** The list is saved every 32 files and at the end of each poll, so a crash in the middle of a long poll publishes at most the files since the last save again.

A limit: a file replaced with the same size within the same second (most servers keep modification times in whole seconds) looks unchanged and is not published again.

After the release that added this, each running SFTP connection's first start has no saved list yet, so it publishes what is in its folder once more, as every restart did before.

During a deploy the old SFTP consumer stops before the new one starts (#620), so only one ever lists a folder and two can't both publish the same file before `delete` or `move` removes it. For those few seconds nothing is listing: files that land then are published a little later, by the new consumer's first polls. If the new one can't read its saved list at start it publishes nothing until it can, so no file is skipped.

### Files still being uploaded

A file is published only once its size and modification time are the same on two looks in a row, a settle gap apart, so a file still being uploaded is not published half-written (#562). The settle gap is `poll_interval_seconds`, but at least 5 and at most 30 seconds. When a poll finds a new or changed file, the next poll comes one settle gap later instead of a whole interval, so a new file goes out between one settle gap and one interval plus 30 seconds after it lands, and a long interval (a daily pickup) still publishes when the consumer is restarted or parked more often than that. While a file keeps changing the consumer looks every settle gap and does not publish it. If the server can't be reached or listed meanwhile, the wait doubles after each failed poll in a row, up to `poll_interval_seconds`, so a server that refuses the login is not retried every 30 seconds. The wait is kept in memory, so a restart starts it again from the first poll. A one-shot run (`poll_interval_seconds: 0`) looks twice, 5 seconds apart, and leaves a file still changing at the second look for its next run. An uploader that pauses for longer than the settle gap mid-file can still be caught half-way; uploading under a temporary name, then renaming it, avoids that (see below).

### Temporary names

Names an uploader uses while it is still writing are skipped until the file is renamed (#590), the same names the file consumer skips (#374): names that start with `.` or `~`, and names that end in `.tmp` or `.part`, in any case (`.x.csv`, `~x.csv`, `x.csv.part`, `X.TMP`). A skipped name is not tracked, not waited on and not published, and it is left in the folder, also with `after_action` `delete` or `move`. A file uploaded as `x.csv.part` and renamed to `x.csv` is published once, as `x.csv`, after the usual two looks. A file that sits under a temp name for longer than the settle gap is no longer published under it.

`file_pattern` can ask for temp names, but only by naming them: a pattern that itself starts with `.` or `~`, or ends in `.tmp` or `.part` (`*.part`, `.*`, `~*`), and matches the name publishes those files. A pattern that merely matches one, such as `*` or `*.csv` on `x.csv.part`, does not. Patterns are case-sensitive; `*.part` does not match `X.PART`. A real file whose name looks temporary, such as `.export.csv` or `~report.csv`, is published only when `file_pattern` names it in temp form, e.g. `".*.csv"` or `"~*"`. A connection that relied on getting `.part` files before (no `file_pattern`) now needs `file_pattern: "*.part"` to keep that. The sample preview in the builder follows the same rule (#601): it does not pick a temp name unless `file_pattern` names it.

## As a destination (producer)

A producer node connects to a remote SFTP server and writes files into the configured directory.

## Config reference

Both roles use an `sftp` block. The connection fields are the same for both:

- `type` — `"sftp"`.
- `sftp.host` — server hostname. Required.
- `sftp.port` — server port. Default `22`.
- `sftp.username` — login username. Required.
- `sftp.password_secret_id` — reference to the password secret.
- `sftp.private_key_secret_id` — reference to the private key secret (PEM).
- `sftp.host_key` — the server's public key as one line, e.g. `ssh-ed25519 AAAA…` (the key part of its `known_hosts` line). When set, a server that presents another key is refused. When empty, any key is accepted and the worker logs a warning; set it in production.
- `sftp.remote_dir` — remote directory to read from or write to. Required.

Source only:

- `sftp.file_pattern` — glob matched against the file name, e.g. `*.csv`. Empty means every file except temporary names (see "Temporary names"). Subdirectories are never read.
- `sftp.poll_interval_seconds` — seconds between polls. `0` or unset means one poll, after which the connection shows as stopped. A new source in the editor saves `60` here without you touching the field. A node saved before that change (#589) has no value and polls once: open it, press Save Configuration so it gets the `60`, and redeploy. Type `0` to choose one poll on purpose.
- `sftp.after_action` — what to do with a file once it is published: `"none"` (default, leave it), `"delete"`, or `"move"`. Switching from `"none"` to `"delete"` or `"move"` also removes the files already published and still in the folder (#640).
- `sftp.move_dir` — directory to move files into when `after_action` is `"move"`; created if missing. With `"move"` and no `move_dir`, every move fails and the files stay where they are. A `move_dir` that is the same directory as `remote_dir` is refused at start (`invalid move_dir` in the log), because a moved file would be found and moved again at every poll.

Destination only:

- `sftp.filename_template` — Go template for the file name, rendered against the record when it is a JSON object, plus `{{.timestamp}}` (UTC, `20060102T150405Z`) and `{{.uuid}}` (the message id). Default `{{.uuid}}.json`. A record field named `timestamp` or `uuid` takes the place of the built-in. A template that names a field the record doesn't have drops the message, with an error in the producer's log (`invalid filename template; dropping message`). The result is cut to a single file name, so it can't point outside `remote_dir`. `remote_dir` is created if missing.

```json
{
  "type": "sftp",
  "sftp": {
    "host": "sftp.example.com",
    "port": 22,
    "username": "vrsky",
    "private_key_secret_id": "sec_sftpkey_01",
    "host_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA...",
    "remote_dir": "/remote/in",
    "file_pattern": "*.csv",
    "poll_interval_seconds": 60,
    "after_action": "move",
    "move_dir": "/remote/in/processed"
  }
}
```

## Notes

- **Authentication.** Set a password (`password_secret_id`) or a private key (`private_key_secret_id`). With neither, a source doesn't start and a destination fails each message, which ends in the DLQ (see the next point). With both, the key is tried first, then the password.
- **Failed uploads.** A destination missing `host`, `username` or `remote_dir`, one with no credentials, and a `filename_template` that cannot be parsed or rendered against the message (a field the record does not have included) each log an error and fail the message, which goes to the DLQ on its first attempt with an error that names the setting (#825). Nothing is connected or written. Fix the node, wait 5 minutes (the worker keeps a connection's config that long) and retry the messages from the DLQ (#734). A failure to connect (after three tries, one and two seconds apart), to create `remote_dir` or to write the file is retried and then dead-lettered. Duplicates: when one node of a fan-out has a config error, the other nodes of that producer get the message again on a DLQ replay, and on each of the 5 attempts if another node failed in a way that is retried, because this producer keeps no record of which node took it. Fix the node quickly or expect duplicates (skip set for these four: #758). A `filename_template` that fails for one record (a missing field with `missing-key=error`, a name that renders to `""` or `..`, a payload that is not a JSON object or is an array) now dead-letters that message at once; use `{{index . "field"}}` or make sure every record has the field. The error text quotes the rendered filename. Cloud storage differs: it falls back to a generated key instead. See the [operator troubleshooting guide](../operator/troubleshooting.md#which-failed-messages-reach-the-dlq).
- **Secrets.** `password` and `private_key` are secret fields. You enter them as plaintext in the editor; at deploy they are minted into encrypted tenant secrets and replaced with `<field>_secret_id` references. Stored and example JSON therefore shows only the `_secret_id` form.
- **Test connection.** Use the **Test connection** button in the editor, backed by the `/test-connection` endpoint (#82), to validate host, credentials, and remote directory before deploying.
