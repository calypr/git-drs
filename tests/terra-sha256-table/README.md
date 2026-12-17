# Use a Terra file inventory with git-drs


See terr

If you use Terra, you may already have a table of files in your workspace.
**git-drs lets you version that file layout in Git and fetch the data when
you need it.** This walkthrough reads a local TSV export. It leaves the
Terra workspace and its files unchanged.

In the included inventory, each row's `file_ref` is a Data Repository Service (DRS) URI such as
`drs://drs.anv0:v2_…`. Setup writes a small text file called a **pointer**
at the row's `path`. Git tracks the pointer. When you run `git drs pull`,
git-drs asks Terra DRS Hub for access using your Google identity and puts
the file contents at that path on your computer.

What if you have a file's **SHA-256** checksum and want its Terra reference?
The local lookup table connects that checksum to the DRS URI.
`git drs query --checksum` also checks the object's metadata through Terra
DRS Hub. It can return a verified record only when Hub supplies a matching
SHA-256. Each user still needs permission to access the data.

The included `file_inventory.tsv` has 3,210 AnVIL references totaling
16,710,225,147 bytes. **It has MD5 and CRC32C, but no SHA-256.** Start with
[one file from Terra](#try-one-file-from-terra), supply
[local files or known hashes](#use-local-files-or-known-hashes), or
[preview the layout offline](#inspect-or-resume).

## Prepare the CLI

Use Bash, Python 3.9+, Git, Git LFS and a `git-drs` build with `lookup install`.
The scripts use the Python standard library. From the root of the git-drs
source repository, run the following in one terminal. The two build lines
require Go and can be skipped if a compatible `git-drs` is already on `PATH`.

```bash
work=$(mktemp -d)
go build -o "$work/git-drs" .
export PATH="$work:$PATH"
cd tests/terra-sha256-table
project="$work/anvil"
```

Use a persistent private location for `project` if you want to keep it. The
project directory must be new. Choose one setup command below. Each accepts
`--limit N` for the first N data rows or `--inventory FILE` for another export.

## Select inventory columns

`setup.py` recognizes these headers in any order, ignoring case and surrounding
whitespace. Use an override with the exact source header to select a different
column or resolve multiple matches.

| Required value | Accepted headers | Override |
| --- | --- | --- |
| AnVIL DRS URI | `file_ref`, `drs_uri`, `object_uri`, fallback `uri` | `--uri-column` |
| Relative destination | `path`, `file_path` | `--path-column` |
| Size in bytes | `size_in_bytes`, `size` | `--size-column` |
| Base64 MD5 | `md5_hash`, `md5` | `--md5-column` |

The sample export contains both `file_ref` and a GCS `uri`. The scripts
consider `uri` automatically only when no dedicated DRS header exists.
The selected inventory column must contain `drs://drs.anv0:` references.
For example, to use a custom inventory with four different headers, run

```bash
python3 -B setup.py "$project" --inventory export.tsv \
  --uri-column reference --path-column destination \
  --size-column bytes --md5-column md5sum
```

## Try one file from Terra

You need authorized AnVIL access and [Google Application Default Credentials](../../docs/anvil.md).
If you use the Google Cloud CLI, the login below sets up these credentials
on your computer. For requester-pays data, replace the project ID with a
billing project you are authorized to charge.

```bash
gcloud auth application-default login
export GOOGLE_PROJECT="your-billing-project-id"
python3 -B setup.py "$project" --limit 1 --pull
```

This creates the project, downloads the first file (1,238,373 bytes), computes
its SHA-256 and runs the installer. Look for `Installed 1 mapping(s) for anvil`,
then [test the lookup](#test-that-git-drs-uses-the-local-table). For the full
inventory, omit `--limit 1` and use a new directory. Allow space for both the
working files and Git's local cache. Only `--pull` downloads data during setup.

## Use local files or known hashes

**With local files**, point to the root containing the inventory's relative
paths, for example the directory containing `phs002409_c1/`. Files stay in
place. The script streams each file once, checks its size and base64 MD5
against the inventory, and computes SHA-256 over the original bytes.

```bash
python3 -B setup.py "$project" --payloads /private/terra-files
```

**With known hashes**, supply a trusted tab-separated file with a DRS URI
column and `sha256`, `sha-256` or `sha256_hash`. The same URI aliases apply.
Both scripts accept `--checksum-uri-column` and `--sha256-column` to override
the headers in `--checksums` independently of the inventory. You can pass
the same file to `--inventory` and `--checksums` if it contains both sets
of columns. The script joins by the exact DRS URI, ignores
unselected references and requires a digest for every selected row. It accepts
64 hex digits with an optional `sha256:` prefix. This mode trusts the supplied
hashes without reading payloads.

```bash
python3 -B setup.py "$project" --checksums /private/checksums.tsv
```

If one export contains the inventory and precomputed hashes, pass that file
to both options. For example, if the URI header is `reference` and the
SHA-256 header is `digest`, select the URI for both inputs.

```bash
python3 -B setup.py "$project" --inventory export.tsv --checksums export.tsv \
  --uri-column reference --checksum-uri-column reference --sha256-column digest
```

These commands install the table offline. Once installation succeeds,
[test the lookup](#test-that-git-drs-uses-the-local-table).

## Inspect or resume

To prepare the project offline before choosing a source, run the following
in a fresh directory. This creates pointers only. The dry run should count
3,210 files for the full export. You still need to install the table.

```bash
python3 -B setup.py "$project"
git -C "$project" drs remote list
git -C "$project" drs pull anvil --dry-run | wc -l
```

Setup configures the read-only Terra remote `anvil`, production DRS Hub,
the trusted compact prefix `drs.anv0`, and pointer-only checkout. Each selected
TSV `path` is relative to the project root. For example, `phs002409_c1/...`
lands at `$project/phs002409_c1/...`. Setup stages `.gitattributes` and
[URI pointers](../../docs/pointer-files.md) using `file_ref` and `size_in_bytes`.
Only the selected paths get read-only DRS rules. Setup never commits or pushes.
The GCS `uri` column and internal row IDs are not retrieval identifiers.

To finish later or retry a failed install, reuse the project. Pass
`--payloads DIR` or `--checksums FILE` to `install_table.py` as above.
With no option it reads each hydrated file at `$project/<path>`. For example,
after configuring Terra access, download the selected files and install.

```bash
git -C "$project" drs pull anvil
python3 -B install_table.py "$project"
```

## Test that git-drs uses the local table

Run these checks after `setup.py` reports an installation or after running
`install_table.py` separately. Keep the same `project` variable.

**1. Check a known mapping offline.** The generated `sha256.tsv` shows what
the installer submitted. Git-drs reads the installed JSON snapshot. Check
that the first digest maps to the expected URI in that snapshot.

```bash
python3 - "$project" <<'PY'
import csv, hashlib, json, sys
from pathlib import Path

drs = Path(sys.argv[1]) / ".git/drs"
with (drs / "sha256.tsv").open() as src:
    row = next(csv.DictReader(src, delimiter="\t"))
digest, uri = row["sha256"], row["drs_uri"]
name = hashlib.sha256(b"anvil").hexdigest() + ".json"
snapshot = json.loads((drs / "lookup" / name).read_text())
if snapshot["Pairs"].get(digest) != [uri]:
    sys.exit("Expected one matching URI. Check for duplicate IDs or reinstall the table.")
print("PASS: installed mapping", digest, uri)
PY
```

**2. Confirm the CLI uses the table.** The next two queries require a
network connection and [Google credentials](#try-one-file-from-terra).
Neither downloads file bytes. First, ask for a checksum absent from the table.

```bash
table="$project/.git/drs/sha256.tsv"
missing=$(printf '%064d' 0)
if ! test -s "$table"; then
  echo "Install the mapping table first."
elif grep -q "^$missing" "$table"; then
  echo "Choose a different 64-digit checksum absent from the table."
elif result=$(git -C "$project" drs query --remote anvil --checksum "$missing" 2>&1); then
  echo "Unexpected match. Check the project and remote."
elif [[ "$result" == *"no mapping in local SHA-256 table"* ]]; then
  echo "PASS: git-drs checked the local table."
else
  printf '%s\n' "$result"
fi
```

The expected query exits with an error. **Only the specific local miss
confirms this test passed.** A sign-in, network or missing-table error means
the check did not complete. A successful `pull` alone cannot prove table use
because the pointers already contain DRS URIs and files may be cached.

**3. Optionally verify the object with Terra.** This is a separate check.
Even if you calculated SHA-256 from the downloaded file, Terra may supply
only other checksums. In that case the CLI finds the URI, prints a warning
on stderr and exits successfully with no JSON on stdout.

```bash
IFS=$'\t' read -r digest uri < <(sed -n '2p' "$project/.git/drs/sha256.tsv")
printf 'Expected URI  %s\nExpected SHA-256  %s\n' "$uri" "$digest"
git -C "$project" drs query --remote anvil --checksum "$digest" --pretty
```

For example, the first file in this inventory can produce this output.

```text
SHA-256 lookup support unknown; using installed local table; found in local table
Warning: server returned DRS object without SHA-256 hash
```

The first line confirms git-drs found the digest in the table. The second
means it retrieved metadata without a recognized SHA-256. **The local
lookup succeeded. Metadata verification could not finish.** Reinstalling the
same mapping will not add a checksum to Terra. You can still use the URI
pointer with `git drs pull anvil`.

When verification succeeds, the JSON `self_uri` matches the printed URI and
the `sha-256` or `sha256` entry in `checksums` matches the printed digest.

| Result for the known checksum | What to do |
| --- | --- |
| `ambiguous SHA-256 lookup` | Several URIs share the digest. Choose a row with a unique digest for this test. |
| `no mapping in local SHA-256 table` | Check that the TSV and installed snapshot belong to the same project and remote. Rerun the installer with the original source. |
| `DRS object SHA-256 mismatch` | Check the source files or supplied hashes against the inventory before reinstalling. |

## What gets written to `.git/`

These paths are relative to `$project/.git/` in a new project. The scripts
stage only `.gitattributes` and the URI pointers. Keep the local tables,
logs and cached files private. Paths and URIs can reveal dataset membership.

| Path under `.git/` | Created when | Purpose |
| --- | --- | --- |
| `config` | Setup | Records the `anvil` default remote, Terra and Hub endpoints, `drs.anv0` prefix, Git filters and pointer-only checkout. The Google ADC setting selects an authentication method. Credentials stay outside the project. |
| `hooks/pre-commit` | Setup | Runs `git drs precommit` on subsequent commits. Git may also supply inactive `*.sample` hooks. |
| `index`, `objects/` | Staging | The index maps staged paths to Git objects containing the pointer text and `.gitattributes`. |
| `drs/terra.tsv` | Setup | Saves the selected inventory rows as `drs_uri`, `path`, `size` and `md5_hash`. Keep it to rerun `install_table.py`. Queries and pulls work without it. |
| `drs/git-drs.log` | First git-drs command | Collects [diagnostics](../../docs/logging.md) across runs. It may be empty. |
| `drs/lfs/objects/` | Setup | Holds local DRS metadata records. Creating URI pointers from the inventory leaves this directory empty. |
| `drs/sha256.tsv` | Successful table installation | Keeps the generated `sha256` and `drs_uri` pairs for inspection or reinstallation. |
| `drs/lookup/<remote-hash>.json` | Successful table installation | The active lookup snapshot. It stores the mappings, remote scope, source filename and installation time. The filename uses the SHA-256 of the remote name (`anvil`). |
| `lfs/objects/<aa>/<bb>/<key>` | Download | Caches payload bytes for reuse. For these URI pointers the key derives from the DRS URI, so it cannot serve as a content digest. Git's `lfs.storage` setting can relocate this cache. |
| `drs/pre-commit/v1/{paths,oids}/` | Later pre-commit runs | Caches associations between tracked paths and object IDs. |

During a Terra download, `<key>.git-drs-partial` holds resumable bytes and
`<key>.git-drs-partial.lock` coordinates concurrent downloads. The lock file
can remain after the download finishes.

**Changing the TSV alone leaves the active snapshot unchanged.** Rerun
`install_table.py` to regenerate the table and replace the snapshot with
[git drs lookup install](../../docs/commands.md#sha-256-lookup-tables).
Missing files, size or MD5 mismatches, missing hashes and conflicting mappings
stop installation before replacement. Each clone needs its own installation.

## Run the offline script tests

Run the offline tests with the same CLI on `PATH`.

```bash
python3 -B test_setup.py -v
```
