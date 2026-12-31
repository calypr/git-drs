# Developer Guide

This guide describes the current `git-drs` architecture after the CLI and internal cleanup passes.

## High-Level Model

`git-drs` sits between normal Git workflows and Syfon/Gen3-backed object workflows.

Use the tools at the right layer:

- use `git` for commits, branches, merges, `git pull`, and plain `git push`
- use `git-drs` for remote configuration, tracking rules, object hydration, and object registration/upload

The important command split is:

- `git pull` updates Git history and checkout state
- `git drs pull` hydrates tracked pointer files already present in the checkout
- `git drs push` uploads required payloads, registers their records, and publishes Git refs
- plain `git push` is plain Git only

## Go package layout

| Path | Responsibility |
| --- | --- |
| `cmd/...` | CLI flags, argument parsing, and command workflows |
| `pkg/git` | Git config, worktree paths, and path matching |
| `pkg/git/attributes` | Tracking and routing rules in `.gitattributes` |
| `pkg/git/filter` | Clean, smudge, and the filter-process protocol |
| `pkg/git/setup` | Repository initialization and hook installation |
| `pkg/lfs` | Pointer inventory across refs, history, index, and worktree |
| `pkg/lfs/cache` | Local payload storage paths, verification, and download locks |
| `pkg/lfs/pointer` | Git LFS and Git DRS pointer formats |
| `pkg/drs` | Remote configuration, credentials, and connection setup |
| `pkg/drs/lookup` | DRS object reads, bulk checksum queries, and project matching |
| `pkg/drs/preset` | Embedded catalog of built-in DRS remotes |
| `pkg/drs/record` | DRS object construction, checksums, and local metadata storage |
| `pkg/drs/reconcile` | Record copying, registration, and verification |
| `pkg/drs/terra` | Terra DRS Hub and AnVIL metadata and access resolution |
| `pkg/transfer/globus` | Globus credentials and transfer jobs |
| `pkg/transfer/{download,upload,progress}` | Payload transfer, upload registration, and terminal progress rendering |
| `pkg/logger` | Repository logs and HTTP diagnostics |
| `tests/testutils` | Shared test fixtures |

## Repository-Local State

`git-drs` keeps local state under `.git/drs/`.

The DRS object records in `.git/drs/lfs/objects` are used by commands such as
`git drs push` and `git drs query`. The previous pre-commit path cache is obsolete.

## Follow a workflow through the code

### Configure a DRS remote

Start in [the remote add command](../cmd/remote/add/unified.go).
[Remote config](../pkg/drs/config.go) writes the settings.
[Connection setup](../pkg/drs/connection.go) uses those settings to open the
configured remote.

The provider-neutral `git drs remote add [name] <endpoint-or-alias> ...` is the
standard entrypoint for connecting a repository. Provider selection, scope,
authentication, and credential sources are flags rather than subcommands.

That path:

- stores or refreshes remote config
- prepares credentials for the selected runtime
- bootstraps repo-local `git-drs` wiring when it is missing

You can still run `git drs init` explicitly, but the normal onboarding path is `remote add`.

### Push tracked data

Start in [the push command](../cmd/push/main.go). It scans Git history using
[the LFS inventory](../pkg/lfs/history.go) and hands the objects to
[upload synchronization](../pkg/transfer/upload/sync.go).

`git drs push`:

- traverses newly reachable Git objects and extracts every supported LFS/DRS pointer
- subtracts the remote `refs/git-drs/synced-v2/*` acknowledgment history
- negotiates only unsatisfied content-addressed objects with Syfon
- uploads required local payloads in batches
- registers missing scoped records after each batch uploads
- pushes Git refs and then advances the synchronization acknowledgment

The acknowledgment ref is remote synchronization state, not a local cursor. It allows a later invocation from another clone to recover objects that arrived through plain `git push`. Removing a path does not delete its DRS record while the pointer remains reachable from retained Git history; cleanup is a separate retention operation.

### Hydrate a checkout

Start in [the pull command](../cmd/pull/main.go). It selects the pointers
and passes batches to [the downloader](../pkg/transfer/download/batch.go).

`git drs pull`:

- scans tracked pointer files in the current checkout
- resolves records and download access in bounded batches
- downloads payload bytes into the local cache
- hydrates worktree files

It does not run `git pull`.

Go callers can pass an authenticated Syfon SDK client directly to
`download.PullFiles` when pulling payloads into an ordinary directory.

```go
import (
	"github.com/calypr/git-drs/pkg/transfer/download"
	syfon "github.com/calypr/syfon/client"
)

sdk, err := syfon.New("https://syfon.example.org", syfon.WithBearerToken(token))
if err != nil {
	return err
}
return download.PullFiles(ctx, sdk, download.PullOptions{
	Organization: "org",
	Project:      "project",
	Root:         "/executor/input",
	Files: []download.PullFile{
		{Path: "data/sample.bam", OID: sha256, Size: size},
	},
})
```

Callers migrating from `github.com/calypr/git-drs/client` can use
`pointer.ParseCanonical` in `pkg/lfs/pointer` for strict Git LFS parsing and
`setup.Initialize` in `pkg/git/setup` for Git setup. Use `git drs remote add gen3`
to configure a repository remote. The CLI `git drs pull` handles the Git checkout and
index while `download.PullFiles` writes verified payloads to the given root.

### Filter path

Git clean/smudge/filter-process integration is handled by the current filter stack:

- `git-drs clean`
- `git-drs smudge`
- `git-drs filter`

These commands use `pkg/git/filter` for Git integration and `pkg/transfer/download` to acquire missing payloads.

The long-running filter resolves its DRS remote on the first cache miss
that requires a download. Clean requests, cache hits, and smudge skips can
finish using local state.

## Pre-commit hook

`git drs init` installs a local hook that runs `git drs precommit`. The hook
checks staged Git blobs and asks for confirmation before committing oversized
files directly to Git. Files staged as Git LFS or DRS pointers are exempt.
The hook works offline.

To run the Terra fixtures, use:

```bash
go test ./pkg/drs/terra ./pkg/transfer/download ./cmd/addref ./cmd/pull ./cmd/filter ./cmd/smudge
```

The [live Terra test](terra-signed-url-test.md) requires Google ADC and
permission to read its test object.

## Development Notes

### Building

```bash
go build
```

### Compile-oriented sweep

```bash
GOCACHE=$(pwd)/.gocache go test ./... -run TestDoesNotExist -count=1 -vet=off
```

### Lint

```bash
GOCACHE=$(pwd)/.gocache make lint
```

Use `make lint-errors` to run just the discarded-error check. It flags
assignments such as `value, _ := read()` when the discarded result has type
`error`. Handle the error before using the value. The rule also checks
integration test code.

### Real-repo verification

When debugging behavior, validate the actual workflow split:

```bash
git drs remote list
git drs ls-files --all
git drs ls-files --drs
git drs pull --dry-run
```

That usually distinguishes:

- remote/config issues
- tracking issues
- hydration issues
- DRS registration issues
