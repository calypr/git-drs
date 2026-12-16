# Logging Guidelines

## Goals
- Provide actionable information for users.
- Avoid logging sensitive values or high-volume details by default.
- Keep logs stable and minimal in production usage.

## Trace logging

`GIT_TRANSFER_TRACE=1` selects the debug log level, overriding `drs.loglevel`.
Keep detailed or noisy messages at debug level. See the user-facing
[Logging](logging.md) guide for configuration and HTTP debugging.

## What belongs in default logs
- Errors that block normal operation.
- User-facing warnings that require action.
- High-level lifecycle messages that are essential for support.

## What belongs in trace logs only
- Per-file or per-object identifiers (OIDs, DRS IDs).
- Raw command invocations or argument dumps.
- Repetitive status messages in loops.
- Internal bookkeeping or intermediate state.

## Sensitive data handling
- Redact credentials and tokens, except HTTP headers when explicitly enabled
  with `GIT_DRS_DEBUG_NO_REDACT`.
- Avoid logging full file paths unless needed for actionable errors.

## User-facing documentation

The [Logging](logging.md) guide documents log locations, log levels, HTTP
body limits, redaction, and debugging examples. Keep it synchronized with
changes to logging behavior.

## Changes to existing logs
- When adding new logs, default to minimal output and gate detailed output behind trace.
- When reviewing existing logs, move verbose entries behind trace and remove entries that expose sensitive data without clear value.
