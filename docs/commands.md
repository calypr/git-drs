# Commands Reference

Current reference for the cleaned `git-drs` CLI.

> **Navigation:** [Getting Started](getting-started.md) -> **Commands Reference** -> [Troubleshooting](troubleshooting.md)

See [Logging](logging.md) for repository log levels and HTTP debugging controls.

## Core Setup

### `git drs install`

Install global Git filter configuration for `git-drs`.

```bash
git drs install
```

This sets the global `filter.drs.*` entries used by Git clean/smudge/filter operations.

### `git drs init`

Initialize or repair repo-local `git-drs` wiring in the current repository.

```bash
git drs init [flags]
```

Common flags:

- `--transfers <n>`: concurrent transfers
- `--multipart-threshold <mib>`: multipart threshold in MiB (default 128)
- `--enable-data-client-logs`: enable lower-level client logging

Use this when you want explicit initialization or to repair repo-local hooks/config. For normal onboarding, `git drs remote add ...` now bootstraps repo-local setup automatically when it is missing.

## Remote Configuration

Repositories may commit canonical remote defaults in
`.git-drs/drs-policies.yaml`. Clone-local `drs.remote.<name>.*` Git
configuration overrides its endpoint and selection preference; local Globus
routing is never accepted from the shared file. Before credentials are sent to
an authenticated committed endpoint, confirm it with:

```bash
git config --local --add drs.trusted-endpoint https://drs.example.org
```

See [Access-method selection](access-method-selection-and-authentication.md)
for the strict versioned schema.

### `git drs remote add [name] <endpoint-or-alias> [flags]`

Add a DRS server with the unified remote command. The built-in aliases are
`calypr`, `terra`, `synapse`, and `cgc`; inspect their non-secret defaults with
`git drs preset list` or `git drs preset show <alias>`.

Calypr/Gen3 and Terra currently have operational runtime adapters. Synapse and
CGC are catalog-only; execution commands reject them explicitly rather than
constructing a partially authenticated client.

```bash
git drs remote add cgc --credential env:CGC_TOKEN
git drs remote add synapse --credential helper:synapse
git drs remote add terra --scope my-billing-project/my-workspace
git drs remote add https://drs.example.org --provider ga4gh --auth none
git drs remote add research https://gen3.example.org \
  --provider gen3 --scope PROGRAM/PROJECT \
  --auth provider-helper:gen3-profile --credential profile:research
```

For a preset, its alias becomes the default local name; for a URL, the name is
derived from the host. Use the two-argument form to choose a name explicitly.
`--credential` accepts `env:VARIABLE`, `file:PATH`, `helper:NAME`,
or `profile:NAME`; it never accepts an inline secret. Other options include `--scope`, `--auth`, `--provider`, `--storage`, and
`--checkout`. Checkout mode is `pointers` or `hydrate`. For Terra,
`--hub-endpoint` selects [Terra DRS Hub](anvil.md#configure-an-anvil-repository).

Provider values are `auto`, `ga4gh`, `gen3`, `terra`, `cgc`, and `synapse`.
Built-in aliases resolve `auto` to their catalog provider; a raw HTTPS endpoint
must specify a concrete `--provider` before any repository state is modified.
Authentication values are `auto`, `none`, `bearer`, `basic`, `google-adc`,
`provider-helper`, or `provider-helper:<name>`. Presets are
expanded once and the resolved endpoint, provider, authentication method, and
catalog version are saved, so a later release cannot silently redirect an
existing remote. Only HTTPS endpoints without embedded credentials are
accepted.

`git drs remote add gen3 [remote-name] <organization/project>` remains a
supported Gen3 setup command. It accepts `--cred <credentials.json>` or
`--token <access-token>` and creates the local Gen3 profile. The `local` and
`terra` command shapes are deprecated, hidden compatibility forms.

### `git drs preset list` / `git drs preset show <alias>`

Display the presets embedded in this release. `list` shows each alias,
provider, authentication default, endpoint, and catalog version. `show` displays
the same details vertically and, when present, the registry service ID. Presets
contain no credential or secret values.

| Alias | Provider | Authentication default |
| --- | --- | --- |
| `calypr` | Gen3 | Gen3 profile provider helper |
| `terra` | Terra | Google Application Default Credentials |
| `synapse` | Synapse | bearer token |
| `cgc` | Cancer Genomics Cloud | bearer token |

The provider-specific `remote add gen3` form remains available for Gen3
workflows. The `remote add local` and `remote add terra` forms remain only as
hidden, deprecated compatibility commands.

### `git drs remote list`

List configured `git-drs` remotes.

```bash
git drs remote list
```

### `git drs ping [remote-name]`

Show the effective `git-drs` remote configuration and verify that the remote responds.

```bash
git drs ping
git drs ping anvil
```

What it checks:

- prints the selected remote, remote type, endpoint, scope, bucket, storage prefix, and auth mode
- runs a health check against the selected remote
- for Gen3 and Terra DRS remotes, pings the GA4GH DRS service-info endpoint at `<endpoint>/ga4gh/drs/v1/service-info`
- for Terra/AnVIL TDR-hosted data in production, use `https://data.terra.bio` as the endpoint; Terra also uses DRSHub for DRS URI resolution, but DRSHub is a resolver service rather than the GA4GH DRS service-info host
- for scoped Syfon-style remotes, verifies that the configured organization/project and bucket are visible and readable

### `git drs auth globus [login|status|logout]`

Manage the Globus Transfer API credential used for `globus://` access methods.
The Globus CLI is not required; `git-drs` uses `globus-go-sdk` directly.

```bash
export GIT_DRS_GLOBUS_CLIENT_ID='<native-application-client-id>'
git drs auth globus login
git drs auth globus status
git drs auth globus logout
```

`login` uses OAuth authorization code with PKCE, requests a refresh token, and
stores the resulting credentials in the user configuration directory. Access
tokens are refreshed automatically. Supply collection-dependent consent scopes
when required:

```bash
git drs auth globus login --scope \
  'https://auth.globus.org/scopes/<collection-id>/data_access'
```

For noninteractive automation, `GIT_DRS_GLOBUS_TRANSFER_TOKEN` supplies a
non-persistent access token and takes precedence over stored credentials.

Example Terra preset configuration and ping:

```bash
git drs remote add anvil terra --scope my-billing-project/my-workspace
git drs ping anvil
```

Terra credential configuration:

- The `terra` preset selects `google-adc`, which means Application Default Credentials from the local Google Cloud environment.
- Do not put Google access tokens, refresh tokens, service-account JSON, or other secrets in repo-local Git configuration or in `--credential`.
- Configure ADC outside `git-drs`, for example with `gcloud auth application-default login` for an interactive user credential or by setting `GOOGLE_APPLICATION_CREDENTIALS` to a service-account key path in automation.
- At runtime, Terra-aware resolution obtains Google credentials from the ADC provider chain; credential material is not written to committed repository files.
- `git drs ping` checks the public DRS service-info endpoint without sending the ADC credential. Authenticated object resolution and access requests still use ADC.

A successful Terra ping includes:

```text
remote: anvil (default)
type: terra
endpoint: https://data.terra.bio
health: ok
```

Troubleshooting:

- `no remote configuration found`: run `git drs remote list` and pass an existing remote name, or add one with `git drs remote add anvil terra`.
- endpoint errors: remove the remote and add it again with the `terra` preset or a complete HTTPS URL.
- `terra DRS service-info returned ...`: verify the server is up and that the base endpoint is correct. You can test the exact URL with `curl -i https://data.terra.bio/ga4gh/drs/v1/service-info`.
- network, DNS, or TLS errors: check VPN/proxy/firewall settings and retry with `GIT_CURL_VERBOSE=1 git drs ping <remote-name>` for additional HTTP diagnostics from Git-adjacent workflows.

For developers, the live Terra ping integration test is intentionally behind the `integration` build tag because it reaches the public Terra DRS service:

```bash
go test -tags=integration ./cmd/ping -run TestIntegrationPingTerraDRSServer -count=1
```

Set `GIT_DRS_TERRA_DRS_ENDPOINT` to point the test at a different Terra DRS deployment. Terra's DRSHub resolver URL follows the `https://drshub.dsde-<env>.broadinstitute.org/api/v4/drs/resolve` pattern used by `terra-notebook-utils`, but `git drs ping` needs the GA4GH DRS service base URL that exposes `/ga4gh/drs/v1/service-info`; for Terra production that service base URL is `https://data.terra.bio`.

### `git drs remote remove <remote-name>`

Remove a configured `git-drs` remote.

```bash
git drs remote remove <remote-name>
git drs remote rm <remote-name>
```

This removes `git-drs` remote config, not normal Git remotes.

### `git drs remote set <remote-name>`

Set the default `git-drs` remote.

```bash
git drs remote set production
```

### Remote roles: primary and source authorities

A repository can have multiple `git-drs` remotes. The configured default remote, `drs.default-remote`, or an explicit command-level remote is the **primary remote** for repository-scoped operations such as push, registration, checksum lookup, and provider inspection.

A **source DRS authority/resolver** is the DRS service named by a `drs://...` URI or by source metadata recorded for a reference-first object. For `git drs add-ref`, the client resolves the input `drs://...` URI against that source authority/resolver using source credentials. The primary remote does not act as a proxy for other source DRS servers.

When the source authority is also configured as one of the repository remotes, `git-drs` can use that remote's endpoint and credentials for the source request. When the source authority is not configured as a named remote, the source URI itself remains the retrieval identity; adding the reference still does not create or mutate a primary-remote DRS record.

## Tracking and Local Inventory

### `git drs track <pattern>`

Track files or globs with `git-drs` pointer behavior.

```bash
git drs track "*.bam"
git drs track "data/**"
```

Stage `.gitattributes` after changing tracked patterns.

### `git drs untrack <pattern>`

Stop tracking a pattern.

```bash
git drs untrack "*.bam"
```

### `git drs ls-files [path...]`

List visible entries from the current directory or from the requested paths.
Directory paths list their immediate contents. File paths list the file itself.
The default listing includes untracked files and directories and omits hidden
entries.

```bash
git drs ls-files
git drs ls-files results/
git drs ls-files --all
git drs ls-files --all UMB/
git drs ls-files -l
git drs ls-files --drs
git drs ls-files -I "*.bam"
git drs ls-files -n results/**
```

Important behavior:

- default mode lists the current directory and does not query Git or DRS
- path operands can name files or directories
- hidden entries are omitted from directory listings
- `-a, --all` lists every tracked DRS/Git-LFS pointer in the project using the
  original object ID, localization status, and path format
- `--pointers` remains an alias for the pointer inventory
- a directory operand in pointer mode includes tracked pointers beneath it
- `*` means localized/hydrated in the worktree
- `-` means the worktree still contains a pointer
- `--drs` selects pointer inventory and adds DRS registration checks
- pointer inventory flags such as `--long`, `--json`, `-I`, `-n`, and remote
  options also select pointer mode

Common flags:

- `-I, --include <pattern>`: include filter; may be repeated
- `-a, --all`: list every tracked DRS/Git-LFS pointer
- `-l, --long`: show full object IDs in pointer mode
- `-n, --name-only`: path-only output
- `--json`: structured output
- `--drs`: include DRS lookup details
- `-r, --git-remote`: select the Git remote for pointer inventory
- `-d, --drs-remote`: select the DRS remote for lookup
- `-h, --help`: show command help

## Hydration and Push

### `git drs pull`

Hydrate tracked pointer files already present in the current checkout.

```bash
git drs pull
git drs pull -I "*.bam"
git drs pull -I data/
git drs pull -r -I data/
git drs pull -I "data/**" -I "results/*.txt"
git drs pull --dry-run -I "results/**"
git drs pull research --access-method globus
```

Directory includes select tracked DRS/Git-LFS files directly inside the directory.
Use `-r` / `--recursive` to include files in its subdirectories.
Include paths and glob patterns are relative to the current directory. Existing
repository-relative paths are also accepted when there is no local match. Plain
`pull` recursively selects tracked DRS/Git-LFS files beneath the current directory;
from the repository root it selects the whole checkout.

HTTP downloads for files up to 32 MiB use two concurrent transfers by default.
Use `--jobs 1` on a constrained connection or set `--jobs` to a value from 1
to 4. Larger files transfer one at a time.
Pull resolves access in bounded batches and checks out each successful
object as it finishes. A slow, locked, or failed object can leave the
command waiting or returning an error while other objects in the batch finish.

Access-method policy:

- `auto` is the default. It prefers HTTPS, then Globus among implemented
  data-plane handlers. S3 or GS access IDs may resolve to HTTPS.
- `--access-method <type>` strictly requires that type for this pull. It does
  not fall back.
- `GIT_DRS_ACCESS_METHOD=prefer:<type>` prefers a type but falls back to another
  ready method.
- `GIT_DRS_ACCESS_METHOD=require:<type>` requires a type for commands that do
  not expose the flag as well as for `pull`.
- A repository can set a per-remote default with
  `git config --local drs.remote.<name>.access-method prefer:<type>`.

The precedence is command flag, `GIT_DRS_ACCESS_METHOD`, legacy
`GIT_DRS_TRANSFER_PROVIDER`, remote Git configuration, then `auto`. Bare method
names in environment and Git configuration remain compatible aliases for
`prefer:<type>`.

Important behavior:

- `git drs pull` does not run `git pull`
- it only hydrates tracked pointer files already present in the checkout
- include matching is against repo-relative paths
- access-method selection does not change pointer paths, cache paths, include
  matching, or checkout behavior
- `/access` resolution is planning, so a preferred candidate may fall back
  when resolution or destination routing fails
- git-drs does not switch providers after the first byte request or Globus task
  submission

See [Access-method selection](access-method-selection-and-authentication.md)
for readiness states and diagnostics.

### `git drs push [remote-name]`

Run the managed `git-drs` push path.

```bash
git drs push
git drs push production
```

What it does:

- resolves local pointer/object metadata
- discovers all newly reachable LFS/DRS pointer objects in the Git object graph
- uses the scoped `refs/git-drs/synced-v2/*` acknowledgment ref to limit the pointer scan
- uploads required payloads in batches and then registers their Syfon records
- publishes the Git branch and advances the acknowledgment after all batches succeed

Notes:

- use the same name for the Git remote and the DRS remote
- rerun a failed push from the same checkout and remote
- existing scoped records may be reused without probing each bucket object.
  See [recovery for missing payloads](troubleshooting.md#network-timeout-during-push-or-download).
- there is no provider-specific push command; Globus access methods do not
  change tracking, registration, upload, or Git push behavior
- plain `git push` does not trigger `git-drs` registration or upload behavior
- synchronization is history-derived; pointers deleted from the tip remain covered while reachable from Git history
- the remote acknowledgment ref allows a later `git drs push` from another clone to recover after plain `git push`
- unreachable-object cleanup is separate from normal push and is not performed implicitly

## Provider/Object Reference Workflows

For details on pointer file formats and lifecycle state, see [Pointer Files and Reference State](pointer-files.md).

### `git drs add-url <manifest.tsv>`

Index existing S3 objects in Syfon. Run the command from a repository with a
configured git-drs remote, or select one with `--repo`. The remote must specify
an organization and project.

```bash
git drs add-url files.tsv --remote origin
```

The tab-separated manifest needs `s3_path`, `repo_path`, `sha256`, and
`size_bytes` columns. `s3_path` can be a physical `s3://bucket/key` URL or a
key relative to the configured project scope. Extra columns are ignored.
Paths are relative to the repository root. SHA-256 values must be unique.

Syfon probes objects in batches and checks their sizes. The command trusts the
manifest's checksums; it does not download objects or verify their hashes.
To also create standard Git LFS pointers and a Git commit, add `--commit --branch main`.
The selected branch must already be checked out and the working tree must be
clean. Syfon records are registered first. Use plain `git push` to publish the
resulting commit. Your Git LFS pre-push hook must be configured to use a Syfon
endpoint that recognizes the indexed objects.

```bash
git drs add-url files.tsv --repo /path/to/repository --remote origin \
  --commit --branch main
```

#### Resolve manifest URLs through a scope

By default, an `s3_path` that starts with `s3://` is a physical storage URL.
Syfon probes that bucket and key directly. A value without a scheme is a key
relative to the remote's organization/project scope; Syfon applies that scope's
bucket and prefix before probing.

Use `--strip-prefix` when every `s3_path` starts with the same prefix but the
remaining path should be resolved through the scope. The option removes the
exact, case-sensitive prefix from every row. If any row does not start with
it, the command fails. For example, with this fictional manifest row:

```text
s3_path	repo_path	sha256	size_bytes
s3://source-bucket/study/sample.bam	data/sample.bam	aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa	12345
```

This command removes `s3://source-bucket/`, leaving the scoped key
`study/sample.bam`:

```bash
git drs add-url files.tsv --remote origin --strip-prefix s3://source-bucket/
```

If the server maps the scope to `s3://mapped-bucket/project-root/`, Syfon
resolves that key to `s3://mapped-bucket/project-root/study/sample.bam`. The
mapping belongs to the server; `--strip-prefix` does not create or change it.
The checksum and size above are placeholders, not values for a real file.

Use `--git-only --branch main` when the Syfon records already exist. This
checks their checksum, size, scope, and storage location, creates the pointer
commit, and runs `git push` with the Git LFS upload hook skipped. It does not
write Syfon records or upload payloads. The branch needs a Git upstream. If
the push fails, the commit remains local; retry with
`GIT_LFS_SKIP_PUSH=1 git push`.

The command prints the selected remote endpoint and scope before probing.

Use `--dry-run` to probe without creating records or a commit. A failed import
can leave registered records or local files; inspect the output and repository
before retrying.

### `git drs add-ref <drs-uri> <path>`

Write a pointer for an existing DRS object. The pointer preserves its DRS
URI and includes a SHA-256 checksum when the record provides one.

```bash
git drs add-ref drs://example/object-id data/object.bin
git drs add-ref --manifest references.tsv --remote origin --dry-run
```

A reference manifest uses tab-separated `drs_uri` and `path` columns.
Optional `size` and `sha256` columns assert values against the record.
`--dry-run` validates the references before writing pointers.

`add-ref` also adds an exact read-only `filter=drs` rule for the destination to
`.gitattributes`. Stage that file together with the pointer so local inventory
commands such as `git drs ls-files` can discover the reference.

### SHA-256 lookup tables

```bash
git drs lookup install [--remote <name>] <mapping.tsv>
```

Install or replace a private SHA-256 table for one configured remote. Omit
`--remote` to use the default. Installation runs offline. Each row associates
a file's content digest with its DRS URI. For example, this tab-separated
table uses the digest of an empty file.

```text
sha256	drs_uri
e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855	drs://archive.example.org/file-1
```

Use one row per line with unique `sha256` and `drs_uri` headers in either
order. Extra columns are ignored. The client accepts 64 hex digits in either
case, surrounding whitespace and an optional `sha256:` prefix. Use the
configured DRS hostname and percent-encode special characters in the ID.
For compact URIs such as `drs://drs.anv0:v2_example`, first confirm the
prefix with the provider and set it locally for that remote.

```bash
git config --local drs.remote.archive.drs-prefix drs.anv0
git drs lookup install --remote archive /private/path/mapping.tsv
```

The limits are 64 MiB per file, lines shorter than 64 KiB and 500,000 data
rows. Identical pairs collapse. Conflicting digests for one ID reject the
entire import. Multiple IDs for one digest require an explicit ID at lookup.
Replacement removes omitted entries. A failed import leaves the previous
snapshot intact. Keep the source TSV outside the working tree. Linked
worktrees share the snapshot under Git's common `drs/lookup` directory.
Install separately in each clone and reinstall after a remote or scope change.

#### Prepare a Terra inventory with custom headers

The Python scripts in `tests/terra-sha256-table/` convert Terra exports to
the `sha256` and `drs_uri` columns required by `git drs lookup install`.
Run this example from the source repository root with a new project path.
Pass the export twice when it contains precomputed SHA-256 values.

```bash
python3 -B tests/terra-sha256-table/setup.py "$project" \
  --inventory export.tsv --checksums export.tsv
```

| Inventory value | Recognized headers | Setup override |
| --- | --- | --- |
| DRS URI | `file_ref`, `drs_uri`, `object_uri`, or `uri` as a fallback | `--uri-column` |
| Relative path | `path`, `file_path` | `--path-column` |
| Size in bytes | `size_in_bytes`, `size` | `--size-column` |
| Base64 MD5 | `md5_hash`, `md5` | `--md5-column` |

Automatic matching ignores case and surrounding whitespace. If multiple
headers match, select the exact source header with the override. A dedicated
DRS header takes precedence over `uri`, which may contain a GCS URL.

For `--checksums`, both `setup.py` and `install_table.py` recognize the same
URI headers and `sha256`, `sha-256` or `sha256_hash`. Use
`--checksum-uri-column` and `--sha256-column` to select custom headers in
that input. The scripts match rows by DRS URI.

### `git drs query <drs-id>`

Query a DRS object by ID on Syfon. Use `--checksum` to look up content by SHA-256 on Syfon or Terra.

```bash
git drs query drs://example/object-id
git drs query --checksum <sha256>
```

Use `--remote <name>` to select a remote and `--pretty` for indented JSON.
When the server supplies a matching SHA-256, the query prints one verified
record. If the server omits SHA-256, the query exits successfully with a
warning on stderr and no JSON on stdout. Multiple visible IDs produce
an ambiguity error. Direct ID queries and URI pointers bypass digest discovery.

**Upgrading Syfon remotes.** If the service does not advertise lookup and
you know it supports `/index/bulk/hashes`, declare that protocol in each
clone. Substitute your remote name for `production`.

```bash
git config --local drs.remote.production.sha256-lookup syfon-bulk-hashes
```

For an ID-only service, set the value to `unsupported`. Leave it unset if
unsure. The client checks `/ga4gh/drs/v1/service-info` first. It recognizes
the optional provider convention `drs.sha256Lookup` with
`{"version":1,"protocol":"syfon-bulk-hashes"}` or protocol `unsupported`.
This is a git-drs convention outside DRS 1.5.0. Pull and smudge on Syfon use discovery when a lookup protocol or clone-local table is configured; otherwise they use the existing scoped checksum path.

With confirmed support the server result is final, including an empty result.
With an explicit negative the client uses the installed table. Missing,
unknown or conflicting declarations allow a matching table with a warning on
stderr. Request failures stop the operation. In all cases the client checks
the selected object through the authorized metadata path before using it.
See [lookup troubleshooting](troubleshooting.md#sha-256-lookup).

## Delete and Copy Workflows

### `git drs rm <path>...`

Remove tracked `git-drs` files from the worktree and index.

```bash
git drs rm data/sample.bam
git drs rm data/sample1.bam data/sample2.bam
```

What it does:

- validates that each path is tracked as a `git-drs` pointer-managed file
- runs `git rm` for those paths
- leaves the remote DRS record and stored payload unchanged

Remote behavior on push:

- `git drs push` removes the pointer from the Git tip but does not delete the DRS record or payload
- historical DRS objects remain available while their pointers are reachable from Git history

### `git drs copy-records [source-remote] <target-remote> <organization/project>`

Copy Syfon metadata records from one configured remote to another for one scope.

```bash
git drs copy-records prod example-org/example-project
git drs copy-records dev prod example-org/example-project
git drs copy-records @local prod example-org/example-project
git drs copy-records @local dev example-org/example-project --include-path META --include-path CONFIG
git drs copy-records local dev example-org/example-project --include-path META --include-path CONFIG
```

Behavior:

- with one remote arg:
  - source defaults to the configured default remote
  - the arg is treated as the target remote
- with two remote args:
  - first is source
  - second is target
- copies metadata only, not object bytes
- `@local` explicitly means the current repository's local records
- the legacy `local` alias means repository-local only when no configured remote is named `local`
- `--include-path` limits a copy to records matching a file or directory path; repeat it to select multiple paths
- for indexd/Syfon sources, paths are resolved through the current repository's tracked files and source records are selected by SHA-256

Merge behavior for existing target records:

- match by DID first, then by checksum where applicable
- union `controlled_access`
- union `access_methods`
- preserve existing target metadata otherwise

Use `--overwrite-existing` when the source metadata must replace existing
target metadata. This mode requires a Syfon target that supports
`PUT /index/bulk/overwrite`; it matches a checksum sibling only inside the
requested target project and preserves that target record's DID.

## Bucket Mapping Commands

These are typically steward/admin setup commands, not normal day-to-day end-user commands.

### `git drs bucket add`

Declare bucket credentials for a remote.

### `git drs bucket add-organization`

Map an organization to a bucket path.

```bash
git drs bucket add-organization production \
  --organization example-org \
  --path s3://example-bucket/example-prefix
```

### `git drs bucket add-project`

Map a project to a bucket path.

```bash
git drs bucket add-project production \
  --organization example-org \
  --project example-project \
  --path s3://example-bucket/example-prefix
```

## Version

### `git drs version`

Display version information. Works from any directory, without a Git repository
or git-drs initialization, and does not create a repository log file.

```bash
git drs version
```
