# Pointer files and reference state

Git stores small text files that identify payloads. The payloads live in
provider storage or the local Git LFS cache.

## Pointer formats

For a content digest, pull and smudge can resolve a missing payload through
the selected server or a [clone-local lookup table](commands.md#sha-256-lookup-tables).
The pointer and cache key retain the original digest. Explicit DRS URIs and
placeholder OIDs keep their existing retrieval paths even if a table is installed.

`git add` on a tracked file hashes its bytes and stages a standard Git LFS
pointer. `git drs add-url --commit` writes the same format using the SHA-256
value in the S3 manifest.

```text
version https://git-lfs.github.com/spec/v1
oid sha256:<content-sha256>
size <bytes>
```

`git drs add-ref` writes a Git DRS pointer that preserves the input DRS URI.
It includes a `sha256` line when the resolved record supplies a checksum.

```text
version https://calypr.github.io/spec/v1
oid drs://example.org/object-1
size 123456
sha256 <optional-content-sha256>
```

The DRS URI identifies the object to resolve. The client derives a stable
local cache key from the URI so it can use the Git LFS cache layout.
The optional checksum verifies the payload. The derived key identifies its
cache location.

Older repositories may contain Git LFS pointers with an
`ext-0-gitdrsplaceholder` line. For those pointers, the OID identifies a
legacy local object. Payload verification uses an authoritative checksum
when one is available.

## What each command writes

| Command | Git and local state | Remote state |
| --- | --- | --- |
| `git add` on a tracked file | Stages a pointer and caches the original bytes | No remote request |
| `git drs add-ref` | Writes a read-only pointer, updates `.gitattributes`, and saves resolved metadata locally | Reads an existing DRS record |
| `git drs add-url` | With `--commit`, writes and commits Git LFS pointers | Probes existing S3 objects and registers them in Syfon |
| `git drs pull` | Caches verified downloads and hydrates files in the current checkout | Resolves records and requests temporary payload access |
| `git drs push` | Scans newly reachable pointer objects against the remote acknowledgment | Uploads required payloads, registers missing scoped metadata, and publishes Git refs |

After `add-ref`, stage the pointer and `.gitattributes` together.
Publish read-only reference commits with ordinary `git push`. See the
[AnVIL workflow](anvil.md) and the [Globus workflow](globus-add-url.md).

## Hydration

`git drs pull` resolves a standard Git LFS pointer by checksum within the
selected project. For a Git DRS pointer, it resolves the stored DRS URI
through the selected resolver configuration. The client obtains access for
the current download and leaves the committed pointer identity intact.

A hydrated working-tree file contains the real payload. A cached payload can
be reused by checkout or pull. Use `git show HEAD:data/sample.bam` to inspect
the committed pointer even when the working tree contains the payload.

## Deduplicate an existing checkout

`git drs dedup` re-creates working files as copy-on-write clones of the Git LFS
objects already in the local cache, so a checkout stops duplicating payload
bytes. It skips edited files, so it can run in a dirty checkout.

```bash
git drs dedup --test
git drs dedup
```

Pass a path as the first argument to limit the run to the tracked files under
that directory, recursively. The path may be absolute or relative to the
current directory; the whole checkout is scanned when no path is given. Paths
that escape the repository are rejected.

```bash
git drs dedup data/samples
git drs dedup --report --summary data
```

Use `--test` or `-t` to check whether the platform and file system support
copy-on-write cloning without touching any working files. The probe also
checks that the configured LFS cache and selected checkout directory are on
the same filesystem. The command reports each working file it clones and each file it skips, then summarizes the count
and total bytes. Cloning is cheap, so every tracked file whose contents match
its pointer is cloned, even when it already is a clone; use `--report` to see
which files are already clones. Files are skipped, not modified, when their
contents or cached bytes no longer match their pointer, when the cache holds
no object for them, when the pointer has no payload checksum, or when the
file system cannot create clones. Dedup rejects paths with symlink components
and skips files with metadata it cannot preserve, including extended
attributes and access control lists. macOS and Linux file systems with copy-on-write cloning are supported; other platforms report that
de-duplication is unsupported.

Use `--report` to scan without touching any working file and list every
tracked file with a status marker:

```bash
git drs dedup --report
git drs dedup --report --summary
```

Each line prints one marker and the file path:

- `c` — the working file is already a clone of its cache object. Clones are
  recognised by their current block mappings on supported macOS and Linux
  file systems after both copies pass checksum verification. `git drs dedup`
  re-clones such files anyway, because cloning is cheap.
- `d` — the working file matches its pointer and cache object, so it is a
  candidate for deduplication.
- `m` — dedup skipped the file. The working file or cache failed verification,
  the working file is unavailable or reached through a symlink, the pointer
  has no payload checksum, the cache is on a different filesystem, or the
  working file or cache object has metadata dedup cannot safely clone.
- `?` — the cache holds no object for the file.

`--report` always exits successfully when the scan completes and prints the
same unsupported-platform message as `--test` when deduplication is not
possible. Add `--summary` to print one line with per-marker counts after the
file list; `--summary` requires `--report`.
