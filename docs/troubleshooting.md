# Troubleshooting

Common issues and solutions for the cleaned `git-drs` CLI.

> **Navigation:** [Getting Started](getting-started.md) -> [Commands Reference](commands.md) -> **Troubleshooting**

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

## Frequently Asked Questions

### Do I need to run `git drs init` each time?

No.

`git drs init` is repository setup. In most cases you do not need to run it manually at all, because `git drs remote add ...` now bootstraps that setup automatically when it is missing.

Run it when:

- you want to initialize repo-local `git-drs` state before adding any remote
- you want to repair hooks/config wiring explicitly

Do not run it every session:

- not at the start of normal daily work
- not after refreshing credentials
- not after `git pull`

What it changes:

- creates `.git/drs/` repository-local state
- sets up `git-drs` repository configuration and hooks
- prepares the repo for managed pointer/register/hydration behavior

### What if I run `git drs init` again?

Usually nothing catastrophic, but it is unnecessary.

If you did it accidentally:

1. inspect what changed

   ```bash
   git status
   git diff
   ```

2. if the changes are harmless, leave them alone or commit what you intended

3. if you want to discard the uncommitted changes, use normal Git restore/reset flow carefully

4. if hooks or repo-local state were repaired intentionally, keep the changes

The right default is: inspect first, then decide whether anything actually needs to be reverted.

### What does `git drs init` actually change?

It prepares repository-local `git-drs` state:

- `.git/drs/` metadata/state
- hook/config wiring for `git-drs` workflows
- the repo-local setup needed for pointer/register/hydration behavior

Those changes persist in the clone. They are not something you redo per session.

## When to Use Which Tool

### Use `git-drs` for

- repository-local `git-drs` setup
- remote configuration
- tracking rules
- object hydration
- DRS/Syfon metadata-oriented workflows

Examples:

- `git drs remote add [name] <endpoint-or-alias> ...`
- `git drs remote remove ...`
- `git drs init`
- `git drs track`
- `git drs ls-files`
- `git drs pull`
- `git drs add-url`
- `git drs copy-records`

### Use normal Git for

- branch and commit movement
- staging and committing
- ordinary ref push/pull operations

Examples:

- `git add`
- `git commit`
- `git push`
- `git pull`

## First Principles

Before debugging behavior, keep the command split straight:

- `git pull`
  - updates commits, branches, and checkout state
- `git drs pull`
  - hydrates tracked pointer files already present in the current checkout
- `git drs ls-files --all`
  - shows tracked pointers and localization state

If you blur those together, the failure modes get confusing.

## Common Error Patterns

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

### Failed push: upload, register, or auth

Check:

```bash
git drs remote list
git drs ls-files --drs
```

Then retry with higher Git/HTTP verbosity if needed:

```bash
GIT_TRACE=1 GIT_CURL_VERBOSE=1 git drs push
```

### Failed clone or fresh checkout still has pointer files

That usually just means hydration has not happened yet.

Run:

```bash
git drs remote list
git drs pull
```

If the repo has never had a `git-drs` remote configured, run `git drs remote add ...` first. That command will also install the repo-local hooks/config.

### Network timeout during push or download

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

## Common Problems

### `git drs pull` did not update my branch

That is expected.

`git drs pull` no longer runs `git pull`.

Use:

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

Refresh by re-adding the remote with a new credential file or token:

```bash
git drs remote add production calypr --scope HTAN_INT/BForePC \
  --credential file:/path/to/new-credentials.json
```

You do not need to run `git drs init` again.

What `git-drs` does automatically:

- if the stored access token is expired but the stored API key is still valid, `git-drs` will attempt to refresh the access token
- if the API key itself is expired, revoked, or replaced, re-run the unified
  `git drs remote add ... --credential <source>` command

How to think about recovery:

- token expired, key still valid:
  - often automatic
- key expired or replaced:
  - rerun `git drs remote add ... --credential file:<path>` or use an
    environment credential source such as `--credential env:GEN3_TOKEN`

How to check what is in use:

```bash
git drs remote list
```

And for the underlying Gen3 profile data:

- inspect `~/.gen3/gen3_client_config.ini`

If you want the least surprising fix, re-run the unified `git drs remote add`
command with the current `--credential file:<path>`. That updates the stored
profile and repo token plumbing in one step.

### `git drs push` fails with upload or register errors

Check:

```bash
git drs remote list
git drs ls-files --drs
```

Typical root causes:

- expired credentials
- wrong remote selected
- missing server-side bucket mapping
- object registration or upload permissions missing for the target scope

If the failure happened during managed data push behavior, make sure you actually ran:

```bash
git drs push
```

Plain `git push` does not run `git-drs` registration/upload behavior.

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

### Cloned repo only has pointer files

That is normal.

After cloning:

```bash
git drs pull
```

Or hydrate only what you need:

```bash
git drs pull -I "*.bam"
```

### `git clone` or `git checkout` downloads too much data

**`git checkout` is fully safe by default.** Git DRS automatically skips downloading file payloads during checkout/clone (to keep checkouts fast). Only the lightweight pointer files are written to the working tree initially.

1. **Hydrate file content explicitly (Standard Workflow)**:
   When you need the actual content of the files, run:
   ```bash
   git drs pull
   ```
   Or hydrate only what you need:
   ```bash
   git drs pull -I "*.bam"
   ```

2. **Force download during checkout (Optional)**:
   If you want Git DRS to always download and hydrate all file payloads automatically during checkouts (reverting to non-skip behavior), you can:
   - Configure it during remote setup:
     ```bash
     git drs remote add public calypr --scope HTAN_INT/BForePC \
       --credential file:~/.gen3/credentials.json --checkout hydrate
     ```
   - Or configure it directly in Git settings:
     ```bash
     git config drs.skipsmudge false
     ```
   - Or run individual commands with the environment variable:
     ```bash
     export GIT_LFS_SKIP_SMUDGE=false
     ```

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

## Removed Commands

If you see old notes mentioning these, ignore them:

- `git drs fetch`
- `git drs list`
- `git drs upload`
- `git drs download`

Those were removed from the cleaned CLI surface.
