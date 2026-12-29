# Testing Git DRS

Use `go test ./...` for the regular Go suite and `make coverage-html-full`
for the coverage report used by CI. Pull requests also run the Docker-backed
Syfon tests and the Calypr scenarios.

The shell suites below exercise configured local or remote deployments.
Use a test project and repository for these runs.

See also: [E2E Modes + Local Setup](../docs/e2e-modes-and-local-setup.md)

For a user-driven test against real Globus Auth and Transfer services, see the
[Globus tutorial integration test](globus-user-integration-test/README.md).

## Prerequisites

- `git`
- `git-lfs`
- `git-drs` (the binary you want to test)
- `jq`
- `curl`
- `shasum`

## Configure the shell suites

The six shell suites listed below read `git-drs/.env` by default.

Variable precedence:

- inline shell vars win (for example `TEST_BUCKET=... bash tests/...`)
- then `.env` values
- then script defaults

Use a different env file:

```bash
ENV_FILE=/path/to/.env bash tests/e2e-local-full.sh
```

Realistic `.env` template (local mode + optional remote/GitHub paths):

```bash
TEST_SERVER_MODE=local
TEST_DRS_URL=http://localhost:8080

TEST_ORGANIZATION=<organization>
TEST_PROJECT_ID=<project_id>
TEST_BUCKET=<bucket>
TEST_BUCKET_NAME=<bucket>
TEST_BUCKET_REGION=<region>
TEST_BUCKET_ACCESS_KEY=
TEST_BUCKET_SECRET_KEY=
TEST_BUCKET_ENDPOINT=

TEST_CREATE_BUCKET_BEFORE_TEST=true
TEST_DELETE_BUCKET_AFTER=false

DRS_BASIC_AUTH_USER=<username>
DRS_BASIC_AUTH_PASSWORD=<password>

GEN3_PROFILE=<profile_name>
TEST_GITHUB_TOKEN=
TEST_COLLAB_USER_EMAIL=

TEST_CLEANUP_RECORDS=true
TEST_STRICT_CLEANUP=true
```

## Test matrix

- `tests/e2e-gen3-remote-full.sh`
  - full push/pull workflow
  - multipart/resume checks
  - LFS compatibility path
- `tests/e2e-gen3-remote-addurl.sh`
  - add-url manifest registration with two existing S3 objects and known SHA-256 checksums
- `tests/e2e-local-full.sh`
  - wrapper for full suite in `local` server mode
- `tests/e2e-local-addurl.sh`
  - wrapper for add-url suite in `local` server mode
- `tests/monorepos/e2e-monorepo-remote.sh`
  - large fixture monorepo flow in remote mode
- `tests/monorepos/e2e-monorepo-local.sh`
  - monorepo local-mode wrapper

## Quick runs

Run these commands from the repository root.

### Remote full

```bash
bash tests/e2e-gen3-remote-full.sh
```

### Local full

```bash
bash tests/e2e-local-full.sh
```

### Local add-url

```bash
bash tests/e2e-local-addurl.sh
```

### Monorepo remote

```bash
bash tests/monorepos/e2e-monorepo-remote.sh
```

### Monorepo local

```bash
TEST_PARALLEL_WORKERS=24 \
bash tests/monorepos/e2e-monorepo-local.sh
```

`TEST_PARALLEL_WORKERS` is accepted by monorepo suite as an alias for transfer concurrency (`MONO_TRANSFERS`).

## Auth and mode variables

- Remote mode:
  - `TEST_SERVER_MODE=remote` (default for remote scripts)
  - `TEST_GEN3_TOKEN` or `GEN3_PROFILE` / `TEST_GEN3_PROFILE`
- Local mode:
  - `TEST_SERVER_MODE=local` (set by local wrappers)
  - `TEST_LOCAL_USERNAME` + `TEST_LOCAL_PASSWORD`, or `TEST_ADMIN_AUTH_HEADER`

## Bucket provisioning variables

Use when bucket credentials are not already configured on server:

- `TEST_CREATE_BUCKET_BEFORE_TEST=true`
- `TEST_BUCKET_NAME`
- `TEST_BUCKET_REGION`
- `TEST_BUCKET_ACCESS_KEY`
- `TEST_BUCKET_SECRET_KEY`
- `TEST_BUCKET_ENDPOINT`
- optional: `TEST_BUCKET_ORGANIZATION`, `TEST_BUCKET_PROJECT_ID`
- `TEST_DELETE_BUCKET_AFTER=true|false`

If bucket credentials are preconfigured, keep `TEST_CREATE_BUCKET_BEFORE_TEST=false`.

## Debugging variables

- `TEST_KEEP_WORKDIR=true` keeps temp repo dirs for inspection
- `TEST_CLEANUP_RECORDS=true|false`
- `TEST_STRICT_CLEANUP=true|false`
- `TEST_DEBUG_AUTH=true|false`
- monorepo:
  - `MONO_RUN_CLONE_VERIFY=true|false`
  - `MONO_RUN_MULTIPART_SMOKE=true|false`

## Common failures and direct causes

- `APIKey is required to refresh access token`
  - local test is accidentally running remote auth path
- `401 Unauthorized` on `/data/upload/...`
  - missing/invalid local basic auth
- `bucket credential not found` or `credential not found`
  - server missing bucket credential mapping for `TEST_BUCKET`
- `expected first resumable multipart upload attempt to fail`
  - multipart path not triggered (threshold/binary mismatch)

## Standalone tools

- [Terra DRS Hub harness](terra-drs-hub/README.md) runs against local TDR
  and Hub checkouts.
- `tests/scripts/bench_pull_inventory.py` measures exact-path pull discovery
  with an existing `git-drs` binary. Pass `--hydrated` to measure a populated
  worktree.
- `tests/scripts/anvil-add-ref-commands.sh` converts an AnVIL export into
  `git drs add-ref` commands.
