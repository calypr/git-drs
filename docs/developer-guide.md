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
- `git drs push` performs the managed data push path: metadata registration, upload when needed, and then the Git push flow
- plain `git push` is plain Git only

## Go package layout

| Path | Responsibility |
| --- | --- |
| `cmd/...` | CLI flags, argument parsing, and command workflows |
| `pkg/gitrepo` | Git configuration, paths, path matching, and attribute rules |
| `pkg/gitrepo/setup` | Repository initialization and hook installation |
| `pkg/gitrepo/lfs` and `pkg/gitrepo/filter` | Pointer scanning, object caching, and clean/smudge integration |
| `pkg/gitrepo/pathcache` | Shared pre-commit and add-url path bookkeeping |
| `pkg/drs/{record,lookup,resolver}` | Local DRS metadata, scoped Syfon lookup, and DRS URI resolution |
| `pkg/remote` and `pkg/remote/config` | Remote setup, authentication, persisted configuration, and presets |
| `pkg/remote/globusauth` | Globus credentials and authorization |
| `pkg/transfer/{download,upload,progress}` | Payload transfer, upload registration, and progress reporting |
| `pkg/drslog` | Repository logs and HTTP diagnostics |
| `tests/testutils` | Shared test fixtures |

## Repository-Local State

`git-drs` keeps local state under `.git/drs/`.

The important split is:

- `.git/drs/lfs/objects`
  - authoritative local DRS metadata objects
  - consumed directly by commands such as `git drs push` and `git drs query`
- `.git/drs/pre-commit`
  - rebuildable local cache for path/OID/external URL bookkeeping
  - currently written by `git drs precommit` and `git drs add-url`

The pre-commit cache is non-authoritative and safe to rebuild. The local DRS metadata objects are the real local source of truth.

## Current Workflow Paths

### Setup path

The provider-neutral `git drs remote add [name] <endpoint-or-alias> ...` is the
standard entrypoint for connecting a repository. Provider selection, scope,
authentication, and credential sources are flags rather than subcommands.

That path:

- stores or refreshes remote config
- prepares credentials for the selected runtime
- bootstraps repo-local `git-drs` wiring when it is missing

You can still run `git drs init` explicitly, but the normal onboarding path is `remote add`.

### Push path

`git drs push`:

- traverses newly reachable Git objects and extracts every supported LFS/DRS pointer
- subtracts the remote `refs/git-drs/synced/*` acknowledgment history
- negotiates only unsatisfied content-addressed objects with Syfon
- registers only missing scoped records
- uploads only missing local payload bytes
- pushes Git refs and then advances the synchronization acknowledgment

The acknowledgment ref is remote synchronization state, not a local cursor. It allows a later invocation from another clone to recover objects that arrived through plain `git push`. Removing a path does not delete its DRS record while the pointer remains reachable from retained Git history; cleanup is a separate retention operation.

The managed push path runs directly through the current Syfon client/runtime stack.

### Pull path

`git drs pull`:

- scans tracked pointer files in the current checkout
- resolves matching DRS records for the configured remote scope
- downloads payload bytes into the local cache/object area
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
`lfs.ParseCanonicalPointer` for strict Git LFS pointer parsing,
`setup.Initialize` for Git setup, and `remote.ConfigureGen3` for repository
remote configuration. The CLI `git drs pull` handles the Git checkout and
index while `download.PullFiles` writes verified payloads to the given root.

### Filter path

Git clean/smudge/filter-process integration is handled by the current filter stack:

- `git-drs clean`
- `git-drs smudge`
- `git-drs filter`

These commands use `pkg/gitrepo/filter` for Git integration and `pkg/transfer/download` to acquire missing payloads.

## Pre-Commit Ownership

The current hook story is narrower than older versions of the repo:

- `git drs precommit`
  - reads staged Git content only
  - updates the rebuildable `.git/drs/pre-commit` cache
  - does not perform network I/O
- `git drs add-url`
  - writes a pointer file
  - writes authoritative local DRS metadata
  - updates the pre-commit cache for local coherence

Neither plain `git push` nor `git drs push` depends on the pre-commit cache for remote registration.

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
