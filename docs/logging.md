# Logging

Use the repository log to investigate authentication, DRS resolution, and
transfer problems. Enable HTTP debugging when you need to see which endpoints
were called and what they returned.

## SHA-256 lookup diagnostics

Keep mapping files and snapshots private. A digest paired with a DRS ID can
reveal dataset membership. Report the failing stage, HTTP status and TSV row
number when available. Review logs and query output before sharing them.
Remove file paths, identifiers, hashes, credentials and signed URLs.

## Find and follow the log

In a standard checkout, the log is `.git/drs/git-drs.log`. Commands append to
this file across runs. To find its absolute path from any repository directory,
including a linked Git worktree, run:

```bash
drs_log_path="$(git rev-parse --path-format=absolute --git-path drs/git-drs.log)"
tail -n 50 "$drs_log_path"
```

Follow new entries while running a command in another terminal:

```bash
tail -f "$drs_log_path"
```

Each linked worktree has its own log. Ordinary CLI log messages also go to
stderr. HTTP diagnostics and messages about skipped unsupported access methods
go only to the log file.

When a command fails, the repository log includes the command name and its
redacted final error, including argument and flag failures. Commands outside a
checkout can still run and report errors on stderr. If an existing repository
log cannot be opened, git-drs warns on stderr and continues. `add-url --repo`
uses the selected repository's log.

## Diagnose a push

At the default `info` level, the repository log records push stages and
per-file upload starts, progress, and outcomes. Use the file path, SHA-256
OID, DRS ID, and timestamps to correlate events with Syfon. Progress reports
bytes processed by the client. The completion entry confirms that the upload
returned successfully and its pending marker was cleared.

On failure, the upload plan records how many files and bytes completed and
how many files remain. The final push error identifies the phase that failed,
including Git ref publication and the synchronization acknowledgment.

Failed Syfon and storage HTTP attempts appear at `error` level in the log even
when a later retry succeeds. Entries include the method, URL without query
parameters, elapsed time, HTTP status or network error, and server request
IDs when available. During a push, the file OID links HTTP attempts to the
upload retry messages. A truncated response also records how many bytes the
client read before the error.

Set `drs.loglevel` to `debug` to see successful HTTP attempts and when each
attempt started. These entries omit headers and bodies. Use `GIT_DRS_DEBUG`
for the separate request and response dumps described below.

## Set the log level

The default level is `info`. Set a level for this repository:

```bash
git config --local drs.loglevel debug
```

| Level | Messages recorded |
| --- | --- |
| `debug` | Debug messages and all higher levels |
| `info` | Informational messages, warnings, and errors |
| `warn` | Warnings and errors |
| `error` | Errors only |

Values are case-insensitive; `warning` is an alias for `warn`. To override the
level for a single command:

```bash
git -c drs.loglevel=debug drs pull -I 'HG*.*'
```

Remove the repository setting when finished:

```bash
git config --local --unset drs.loglevel
```

`GIT_TRANSFER_TRACE=1` also selects the debug level, overriding `drs.loglevel`:

```bash
GIT_TRANSFER_TRACE=1 git drs pull -I 'HG*.*'
```

Debug-level or trace logging does not enable HTTP request and response logging.
Use `GIT_DRS_DEBUG` for that. HTTP diagnostics and file-only access-method skip
messages are written regardless of `drs.loglevel`.

## Enable HTTP debugging

Enable it for one command:

```bash
GIT_DRS_DEBUG=1 git drs pull -I 'HG*.*'
```

This records the URL, method, request headers, response status and headers,
and a bounded body preview. Headers include those added by authentication and
the HTTP transport, including HTTP/2 pseudo-headers such as `:path`.
Recognized credentials are redacted by default.

Each request has one log line containing all its header values. Each response
has a separate line, written when its body reaches EOF, fails, or is closed.
Redirects produce entries for each request. The `pid` field distinguishes
processes, including Git clean/smudge filters.

| Body | Maximum preview |
| --- | --- |
| Request, any content type | 64 KiB |
| Response, `application/octet-stream` | 32 bytes |
| Response, other content types | 64 KiB |

The binary-response limit also applies when the content type has parameters.
Limits count body bytes before escaping and redaction. Newlines and binary
bytes are escaped so each entry stays on one line. Logging captures bytes as
they are read and preserves the full transfer.

- `body_truncated=true` means the body exceeded its preview limit.
- `body_complete=false` means EOF was not observed, for example after an early
  close or read error.
- `body_read_error` records a body read failure when one occurs.

HTTP diagnostics go only to the log file, even if the regular log level is
`error`. Debug mode restricts the log file to owner read/write permissions
(`0600`). A pull that uses cached files may make no HTTP requests. External
programs invoked by `git-drs` are not traced by this logger.

Any set value of `GIT_DRS_DEBUG` enables HTTP logging, including an empty value
or `0`. Unset it to disable logging; setting it to `0` does not disable it.

## Redaction and full header logging

The logger replaces recognized credential values with `[REDACTED]` in headers,
bodies, URL fields, messages, and errors. This includes authorization, cookies,
API keys, OAuth tokens and secrets, private keys, and Google/AWS signing fields.
Header names and diagnostic fields such as `x-user-project` remain visible.
Redaction changes only the log output, preserving the actual requests and
responses.

To inspect full request and response headers:

```bash
GIT_DRS_DEBUG=1 GIT_DRS_DEBUG_NO_REDACT=1 git drs pull -I 'HG*.*'
```

This writes header credentials, including authorization and cookies, to disk.
All headers bypass redaction, including signed URLs in `Location` or HTTP/2
`:path` values. Body previews, separate URL fields, messages, and errors remain
redacted.

Any set value of `GIT_DRS_DEBUG_NO_REDACT` bypasses header redaction, including
empty or `0`. This variable does not enable HTTP logging by itself.

If you exported debugging variables in your shell, restore normal behavior:

```bash
unset GIT_DRS_DEBUG GIT_DRS_DEBUG_NO_REDACT GIT_TRANSFER_TRACE
```

These settings apply to new entries. Existing log entries are not rewritten.
Body previews can contain sensitive data beyond the recognized credential
fields; review logs before sharing, especially after full header logging.

## Inspect requests and responses

After setting `drs_log_path` as shown above, list each called URL, excluding
response entries:

```bash
sed -nE '/msg="HTTP request"/s/^.* method=[^ ]+ url="?([^" ]+)"?.*$/\1/p' \
  "$drs_log_path"
```

Show response entries with their status codes and body previews:

```bash
grep 'msg="HTTP response"' "$drs_log_path"
```

For a support report, include `git drs version`, the command that failed, and
the relevant log entries with their timestamps. See
[Troubleshooting](troubleshooting.md) for checks specific to common failures.
