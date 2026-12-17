# SHA-256 lookup implementation notes

**Status** — Proposed engineering work for [ADR 0006](./sha256-lookup-adr.md). The installation command and configuration values below are proposals. The existing `query --checksum` command already uses Syfon.

## Scope

Given a known file digest, resolve one authorized DRS record for the selected remote. Use the same decision for a metadata query, a single download and a batch pull. A local table supplies candidate identifiers only. The configured service still controls metadata and file access.

Keep explicit ID and URI retrieval, pointer formats and the DRS API unchanged. TSV is the only installation format. [PFB conversion](./sha256-lookup-adr.md#future-tool-integrations) is future work.

## Implementation

### Install a scoped snapshot

This proposed workflow assumes an ID-only remote named `archive` with an empty file registered as `file-1` on `archive.example.org`. The query should return that object's metadata without downloading the file.

```bash
digest=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
mapping=$(mktemp) || exit 1
printf 'sha256\tdrs_uri\n%s\tdrs://archive.example.org/file-1\n' "$digest" > "$mapping"
git drs lookup install --remote archive "$mapping"
git drs query --remote archive --checksum "$digest"
```

Register the installer in [`cmd/root.go`](../cmd/root.go). Select the named or default remote through [`internal/config`](../internal/config/config.go). Installation needs configuration only. Avoid credential refresh, discovery and per-row network calls.

### Keep inventory conversion outside the core CLI

The core Go installer accepts one canonical mapping schema: `sha256` and
`drs_uri`. It remains responsible for digest normalization, DRS URI trust,
duplicate handling, remote scope and atomic snapshot replacement.

Keep transformations for a particular inventory producer in the accompanying
Python tool. Do not make the core Go command infer schemas from every producer.
If multiple workflows need a general import command, add it as a separate
input layer that converts source data to the canonical two-column mapping and
then uses the existing installer behavior.

For a reusable Python importer:

1. Normalize header matching by trimming whitespace and comparing
   case-insensitively. Support documented aliases for DRS URI
   (`drs_uri`, `file_ref`, `object_uri`), path (`path`, `file_path`),
   size (`size`, `size_in_bytes`), MD5 (`md5`, `md5_hash`) and SHA-256
   (`sha256`, `sha-256`, `sha256_hash`).
2. Allow explicit options such as `--uri-column`, `--path-column`,
   `--size-column`, `--md5-column` and `--sha256-column`. Overrides name
   the exact header in the source file and take precedence over aliases.
3. Fail with a clear ambiguity error if multiple headers map to one semantic
   role and no override selects one. Require URI and path for pointer-project
   creation. Require URI plus either a SHA-256 column, payload source, or
   separate checksum file for table creation.
4. Prefer supplied SHA-256 values. Normalize optional `sha256:`, trim,
   require 64 hexadecimal digits and lowercase. For blank values, compute
   only when the matching payload exists. If values are mixed, report missing
   row numbers instead of silently omitting mappings.
5. For a separate checksum TSV, support explicit join keys such as DRS URI or
   inventory path. Reject duplicate conflicting join keys and unmatched
   inventory rows. Never select a join key by guessing when both path and URI
   are present.

Keep the source file's row order for stable pointer generation. Report source
row numbers in validation errors. These alias and override rules are an
importer design, not part of the installed mapping file contract.

1. **Bind the table to its destination.** Record the remote name, normalized DRS endpoint including any base path, resolver endpoint if configured, organization and project where applicable. An unscoped remote has its own exact binding. A missing project must never act as a wildcard. Recheck the binding on use so repointing a remote cannot silently reuse a table.
2. **Read TSV incrementally.** Follow the tab-delimited `encoding/csv` pattern in [`runManifest`](../cmd/addref/add-ref.go). Require unambiguous `sha256` and `drs_uri` headers and at least one data row. Ignore other columns. Bound input size, record size and entry count. Report the row number and reason without echoing the row.
3. **Normalize once for import and lookup.** Trim surrounding whitespace, strip an optional `sha256:`, require exactly 64 hex digits and lowercase the result. Use [`NormalizeDRSURI`](../internal/resolver/resolver.go) for URI parsing and check the authority or compact prefix against trusted remote settings separately. Reject credentials, access URLs, empty IDs and untrusted destinations. Preserve opaque ID case and escaping.
4. **Index pairs.** Group distinct URIs by digest and check the reverse association during import. Collapse repeated pairs, retain multiple URIs for one digest and reject a URI assigned conflicting digests. A valid replacement completely supersedes the previous snapshot.
5. **Publish atomically.** Under [`gitrepo.ResolveDRSDir`](../internal/gitrepo/paths.go), use a private lookup directory shared by linked worktrees. Derive a safe filename from the scope. Write the binding, sanitized source label, installation time and normalized pairs together to an owner-only temporary file. Close successfully before renaming in the same directory. Clean up failed writes and retain the last good snapshot. Readers use one complete version per operation. Keep source TSVs, snapshots and row contents out of Git and logs.

### Select the lookup source

Put the read decision in [`internal/lookup`](../internal/lookup/lookup.go). Let single and batch callers submit known content digests to the same logic. Deduplicate requests and retain the result for each original digest. For downloads, check the payload cache first. Discover once per operation and scope. Reevaluate on a change of remote, credentials or project.

Move the service URL construction and bounded response handling from [`cmd/ping`](../cmd/ping/main.go) into shared internal code. Preserve HTTP status, cancellation and existing ping output. Query the DRS endpoint's `/ga4gh/drs/v1/service-info`, even when a separate hub resolves objects. Only interpret documented, recognized declarations. DRS 1.5.0 defines no standard lookup flag.

For services without a declaration, propose a clone-local `drs.remote.<name>.sha256-lookup` setting. Use `syfon-bulk-hashes` for a deployment known to implement that operation and `unsupported` for an explicit negative. Read only trusted local settings. Leave it unset when uncertain. A provider name, `CanResolve()`, or a returned checksum cannot establish support.

| Evidence or result | Action |
| --- | --- |
| Recognized protocol with SHA-256 support | Call its lookup operation. For Syfon, batch the hashes and filter results with [`MatchesScope`](../internal/lookup/scope.go). A definitive empty result ends lookup, even if a table exists. |
| Explicit negative | Read the matching snapshot. If absent, explain how to install one. |
| No evidence, conflicting evidence or unfamiliar protocol | Report inconclusive discovery. Use an explicitly installed matching snapshot if available. Otherwise explain how to configure the remote or install a table. Never send a trial digest. |
| Missing service-info endpoint | Consider trusted local configuration. Without it, support remains unknown. |
| Authorization failure, timeout, rate limit or server error | Stop and propagate the failure. Never change source or cache a negative decision. |
| Digest lookup 404 | Report an indeterminate result unless the known protocol defines it as a miss. Neither outcome triggers local fallback. |

Keep a local miss distinct from a server miss, a missing snapshot, a binding mismatch and a corrupt or unreadable snapshot. Return an ambiguity error for multiple distinct in-scope IDs and request an explicit identifier. Never choose the first record.

### Verify the candidate and retrieve bytes

Resolve a unique candidate by ID using [`lookup.GetObject`](../internal/lookup/lookup.go) for Syfon or [`Resolver.GetObject`](../internal/resolver/resolver.go) for Terra. Preserve authorization, requester billing and endpoint trust. Verify the returned identity and scope, reject bundles and require a matching `sha-256` or `sha256` checksum. Preserve enough metadata in each adapter to detect bundles and conflicting checksums. A missing checksum is unverifiable. A mapped ID returning 404 may be stale. Neither permits access resolution.

Keep the original digest as the expected content hash and cache key. Pass the verified record or mapped URI to the existing access and download path. If the resolver reloads metadata, validate it again before using its access methods. Verify bytes before checkout or streaming them to Git. Preserve any prior worktree file on failure.

### Callers and compatibility

| Area | Change |
| --- | --- |
| [Query](../cmd/query/main.go) | Replace length-only classification for `--checksum` with shared validation. Print one verified record, retain `--pretty`, and keep warnings on stderr. Report misses and ambiguity without emitting candidate JSON. |
| [Pull](../cmd/pull/main.go) and [transfer](../internal/transfer/download.go) | Cover both `ResolvedAccessURLForHashScope` and batch prefetch, including today's first-record selections. For Terra, replace the blanket rejection of SHA-256 pointers with mapped URI resolution. Keep the URI separate from the pointer OID. Avoid a second hash request from `buildPullDownloadDebugContext`. |
| [Smudge](../cmd/smudge/main.go) and [filter process](../cmd/filter/main.go) | Preserve pointer kind through [`SmudgeDownloadFunc`](../internal/filter/smudge.go), which currently receives only the OID and cache path alongside context. Use the same decision on cache misses. Preserve skip-smudge and cached-file verification. |
| [Runtime](../internal/remoteruntime/runtime.go) | Terra has no Syfon client or project. Use its configured resolver and authority binding. Do not apply Syfon's project filter to Terra or enable providers that lack a working adapter. |

Keep URI and placeholder pointers on their existing paths. `ObjectsByHashes` currently retries missing hashes as placeholder keys. Isolate that retry from content lookups. Preserve the existing server-only helpers for [push](../internal/transfer/push.go), [delete](../cmd/delete/main.go) and copy operations. The standalone [Go client](../client/client.go) must remain independent of Git configuration and clone-local files.

## Test plan

Use temporary Git repositories and local HTTP fixtures. Extend [lookup request tests](../internal/lookup/lookup_test.go) and [pull tests](../cmd/pull/pull_test.go). Check the returned result and request counts. Fail on unexpected requests.

| Test | Expected evidence |
| --- | --- |
| Parser and index | Mixed case, whitespace and prefixed digests converge. Bad lengths, non-hex, duplicate required headers, empty input, malformed rows, unsafe URIs and limit violations fail. Escaped IDs survive. Repeats collapse, conflicts abort, and reversing rows cannot change ambiguity. |
| Installation | No network calls. Linked worktrees see the same snapshot. Another clone, endpoint or project cannot reuse it. Reinstall removes omitted rows. Interrupted writes and invalid replacements leave the previous version readable. Concurrent readers see complete versions. Check permissions and redacted errors. |
| Discovery and routing | Exercise every row above, including conflicting declarations, absent fields, service-info 404, lookup 404, 401/403, 429, 5xx and cancellation. A supported miss ignores a deliberately conflicting table. Local resolution sends only the mapped ID to the object endpoint. A batch performs one discovery and no placeholder retries. |
| Metadata and access | Test both algorithm spellings, missing and conflicting hashes, wrong ID, wrong scope, bundle, stale mapping and denied access. No payload request follows a failed check. Verify billing headers and that credentials stay on the trusted service. |
| CLI and hydration | Install and query the example. Use a nonempty payload for hydration from an ID-only fixture. Exercise single and mixed batch pulls, Terra, smudge and filter-process. Verify cache reuse, two paths sharing one digest, byte mismatch before checkout, clean JSON stdout and actionable stderr. |
| Regression | Explicit IDs, URI pointers, placeholder downloads, dry runs and cache hits bypass digest discovery. Push, delete and the standalone client ignore installed mappings. Retain existing Syfon bulk and scope tests. |

Run the focused packages during development, then the full suite before merging.

```bash
go test ./internal/lookup ./internal/config ./internal/remoteruntime ./internal/resolver ./internal/transfer ./internal/filter
go test ./cmd/query ./cmd/ping ./cmd/pull ./cmd/smudge ./cmd/filter ./client
go test ./...
```

## Documentation needs

- **CLI help and [command reference](./commands.md)** — Show installation, replacement, remote selection, TSV headers, query output and ambiguity recovery. Label proposed syntax until shipped.
- **[Getting started](./getting-started.md) and [pointer files](./pointer-files.md)** — Walk through one ID-only remote from import through pull. Explain per-clone setup, linked worktrees, authority trust and the difference between content digests and derived OIDs.
- **[Troubleshooting](./troubleshooting.md) and [logging](./logging.md)** — Distinguish unknown support, local and server misses, stale or corrupt snapshots, permission errors and failed verification. Explain what diagnostics are safe to share.
- **Upgrade guidance** — Existing Syfon users may need an explicit protocol setting when discovery is silent. Document that migration before changing the current default. Call out the change from multiple query results or first-match downloads to an ambiguity error.
