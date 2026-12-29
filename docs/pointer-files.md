# Pointer files and reference state

Git stores small text files that identify payloads. The payloads live in
provider storage or the local Git LFS cache.

## Pointer formats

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
bytes. Run it from a checkout whose files are unchanged.

```bash
git drs dedup --test
git drs dedup
```

Use `--test` or `-t` to check whether the platform and file system support
copy-on-write cloning without touching any working files. The command reports
each working file it clones and each file it skips, then summarizes the count
and total bytes. Files are skipped, not modified, when their contents no longer
match their pointer, when the cache holds no object for them, or when the file
system cannot create clones. macOS and Linux file systems with copy-on-write
cloning are supported; other platforms report that de-duplication is
unsupported.
