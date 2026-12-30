# Troubleshooting

Use `git pull` to update commits and `git drs pull` to hydrate files in the
current checkout. Start with `git drs remote list` and `git drs ls-files --all`
to check the selected remote and tracked pointers.

## SHA-256 lookup

| Symptom | What to check |
| --- | --- |
| Support unknown | Check the selected endpoint and provider's lookup protocol. For a known Syfon deployment configure `sha256-lookup` locally. Otherwise install a trusted table. |
| Missing table or changed scope | Confirm the remote, DRS and hub endpoints, prefix and project. Install the appropriate TSV in this clone. |
| Local miss or corrupt snapshot | A local miss describes only the installed data. Obtain a complete current TSV and reinstall it. A replacement drops omitted rows. |
| No visible server match | Confirm the digest, account and project. A local table cannot override a confirmed server miss. |
| Ambiguous result | Identify the intended record with the provider and use its explicit DRS ID or URI. |
| Mapped ID missing, checksum missing or mismatch | Check for stale exports and ask the provider to verify the record and file. A blob needs a matching SHA-256 for digest retrieval. |
| Discovery or lookup failed | Resolve authentication, authorization, connectivity or rate limits and retry. A digest lookup 404 alone cannot establish support. |

## Repository setup

`git drs remote add` initializes repository-local state when needed.
Run `git drs init` to set up a repository before adding a remote or to repair
its Git filter configuration and hook. The settings persist in the clone.

## Commit and push failures

### Failed commit or pointer conversion issues

Check these in order:

1. confirm the file pattern was tracked before the add/commit flow

   ```bash
   git drs track
   ```

2. confirm `.gitattributes` was staged after changing tracking rules

   ```bash
   git status
   ```

3. confirm the file shows up in the tracked inventory

   ```bash
   git drs ls-files --all
   ```

4. inspect `.git/drs/` logs if the hook path failed

### Failed push: upload, registration, or authentication

Run `git drs remote list` and `git drs ls-files --drs` to confirm the remote
and the recorded object metadata. Look for expired credentials, a missing
bucket mapping, or denied upload or registration permissions. For request
errors and retry details, see [push logging](logging.md#diagnose-a-push).

### Network timeout during push or download

After an interrupted `git drs push`, rerun the same command from the same
checkout and remote. Multipart uploads skip completed parts while the local
checkpoint and remote upload session are still available. Interrupted single
PUTs restart from the beginning of the file.

If an upload completed and the client saved its local receipt, the next push
can retry Syfon registration without resending the file. Git publication
happens after every batch succeeds.

A successful push can reuse a scoped Syfon record without checking the
bucket object again. If a published file still cannot be downloaded, ask a
project administrator to check the record and its mapped object in the
Gecko storage audit. Keep the Git pointer and recover the original bytes.
If the remote acknowledgment already covers the current commit, rerun
`git drs push` from that branch. It rechecks the current commit's pointers
with Syfon's bulk checksum check when supported. It can restore missing
records and their payloads from the checkout or local LFS cache.

New repositories use multipart uploads at 128 MiB. If your repository has
an older threshold, update it before retrying a large upload over a slow
connection:

```bash
git config --local drs.multipart-threshold 128
git drs push
```

If you use SSH remotes, keepalives help:

```
Host github.com
    TCPKeepAlive yes
    ServerAliveInterval 30
```

### Globus-backed pull fails

For `globus://` access URLs, first verify Globus Transfer API authentication:

```bash
git drs auth globus status
```

Then check the destination collection:

```bash
echo "$GIT_DRS_GLOBUS_DESTINATION_COLLECTION"
```

By default the destination collection root must expose the Git repository so
`/.git/lfs/objects/...` addresses its local cache. For an institutional
collection, configure the repository path:

```bash
git config --local --add \
  drs.remote.<remote-name>.globus-destination-path \
  '<destination-collection-id>=/projects/repository>'
```

The stored credential must include
the Globus Transfer API `all` scope and any collection-specific `data_access`
dependent scopes. Rerun `git drs auth globus login --scope <scope>` when Globus
reports missing consent. If the DRS object offers multiple access methods,
prefer Globus selection while debugging:

```bash
GIT_DRS_ACCESS_METHOD=prefer:globus git drs pull
```

If HTTPS fallback hides the Globus readiness error, require Globus for that
pull:

```bash
git drs pull --access-method globus
```

Selection diagnostics classify a candidate as `disabled` when it is
unavailable or not configured, and `broken` when configuration is invalid or a
credential is expired without refresh. DRS `/access` resolution is planning;
fallback ends when the first byte request or Globus task submission starts.

See [Globus Access Methods](globus.md) for setup and troubleshooting details.

### Committed DRS endpoint is not trusted for credentials

`git-drs` does not treat repository content as permission to send credentials.
Review `.git-drs/drs-policies.yaml`, then trust the exact canonical endpoint in
this clone:

```bash
git config --local --add drs.trusted-endpoint https://drs.example.org
```

Alternatively, configure a clone-local endpoint override. Never place tokens,
credential profiles, Globus destinations, or destination paths in the shared
YAML file.

## Checkout, tracking, and remote problems

### `git drs pull` did not update my branch

Update the branch with Git first. Then hydrate files from the new checkout.

```bash
git pull
git drs pull
```

### `git drs ls-files --all` does not show my file

This is not expected for a pointer created by a current `git drs add-ref`:
`add-ref` automatically adds its destination to `.gitattributes`. For pointers
created with an older version, add the tracking rule with
`git drs track path/to/file` and stage `.gitattributes`.

Check these in order:

1. is the path actually tracked?

```bash
git drs track
```

2. did you stage `.gitattributes` after adding the pattern?

```bash
git add .gitattributes
```

3. is the file part of the current checkout?

```bash
git ls-files -- path/to/file
```

4. inspect the local view:

```bash
git drs ls-files --long
```

### `git add ... git drs add-ref --remote ...` reports `unknown option 'remote'`

`git add` and `git drs add-ref` are separate commands. If they are entered on
the same command line, Git interprets `--remote` as an option to `git add`,
which does not have that option.

Create the reference first, then stage the generated pointer and tracking rule:

```bash
git drs add-ref --remote anvil drs://drs.anv0:v2_example subject.tsv
git add .gitattributes subject.tsv
git commit -m "Add subject.tsv reference"
```

Do not prefix the `git drs add-ref` command with `git add`.

### `git remote remove` did not remove my `git-drs` remote

That is expected.

Git remotes and `git-drs` remotes live in different config domains.

Use:

```bash
git drs remote list
git drs remote remove <name>
```

or:

```bash
git drs remote rm <name>
```

### `git drs pull` does nothing

That usually means one of these:

- the current checkout already has localized bytes
- there are no tracked pointer files matching your include filters
- the file is not tracked by `git-drs`

Check:

```bash
git drs ls-files --all
git drs ls-files -I "*.bam"
git drs pull --dry-run -I "*.bam"
```

### `git drs pull` still leaves pointer files

Check DRS registration status:

```bash
git drs ls-files --drs
```

If the object is not registered or not resolvable from the configured remote, hydration cannot succeed.

Also confirm the remote configuration:

```bash
git drs remote list
```

If needed, inspect the detailed logs:

```bash
ls -la .git/drs/
```

### `git drs remote add` fails on bucket mapping

Current shape:

```bash
git drs remote add [remote-name] calypr --scope <organization/project> \
  --credential <source>
```

Credential sources use an explicit scheme such as `file:/path/to/key.json`,
`env:GEN3_TOKEN`, or `profile:production`; inline secrets are not accepted.

If this fails, the likely cause is missing bucket mapping for that scope.

That mapping is usually steward/admin setup, not something the end user invents ad hoc.

### My credentials expired

Run `git drs remote list` to confirm the remote and scope. If the Gen3 API
key remains valid, the client can refresh an expired access token.

For a remote that uses `file:PATH`, replace that file with fresh Gen3
credentials and retry the command. If you need to change the source path,
follow [changing the credential source](getting-started.md#change-a-credential-source).
If the remote uses `env:VARIABLE`, update that variable before retrying.

### Files are not being tracked

Symptoms:

- large files were committed directly to Git
- `git drs ls-files` does not show the file

Recovery:

```bash
git drs track "*.bam"
git add .gitattributes
git rm --cached large-file.bam
git add large-file.bam
git commit -m "Track large file with git-drs"
```

### Clone or checkout hydrates more data than you need

The default checkout mode leaves pointer files in the worktree. To restore
this behavior for a checkout configured for automatic hydration, run:

```bash
git config --local drs.skipsmudge true
```

For one Git checkout, set `GIT_LFS_SKIP_SMUDGE=1`. Then download the files
you need:

```bash
git drs pull -I "*.bam"
```

If you want automatic hydration, configure the remote with `--checkout hydrate`
or set `drs.skipsmudge` to `false`.

## Debugging Workflow

When behavior is unclear, use this sequence:

```bash
git drs remote list
git drs track
git drs ls-files --long
git drs ls-files --drs
git drs pull --dry-run
```

That usually tells you whether the problem is:

- tracking
- hydration state
- DRS registration
- remote configuration

## Log and State Inspection

See [Logging](logging.md) for the log location, verbosity settings, HTTP request
and response debugging, and credential-redaction controls.

Useful checks:

```bash
git drs remote list
git drs track
git drs ls-files --long
git drs ls-files --drs
ls -la .git/drs/
```
