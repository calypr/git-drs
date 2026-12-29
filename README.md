# git-drs

Version large datasets with Git and a Data Repository Service (DRS). Git stores
small pointer files, while payloads stay in provider storage. `git drs push`
uploads required payloads, registers their DRS records, and publishes Git refs.
`git drs pull` hydrates pointer files in your checkout.

Track local files with Git LFS-compatible pointers, reference existing DRS
objects, or index objects already stored in S3. The client supports multiple
remotes and Globus-backed downloads.

> Built for Syfon/Gen3 deployments. Managed uploads and record registration use extensions to GA4GH DRS.

[![Tests](https://github.com/calypr/git-drs/actions/workflows/test.yaml/badge.svg)](https://github.com/calypr/git-drs/actions/workflows/test.yaml)

## Quick start

[Install git-drs](docs/installation.md), then run these commands from a
checkout with a Git remote named `origin`.

```bash
git drs install
git drs remote add origin https://example-gen3.org --provider gen3 \
  --scope example-org/example-project --auth provider-helper:gen3-profile \
  --credential file:/path/to/credentials.json
git drs track "*.bam"
git add .gitattributes
git add sample.bam
git commit -m "Add sample"
git drs push
git drs ls-files --all
git drs pull -I "*.bam"
```

## Git and DRS commands

- `git pull` updates Git history. Run `git drs pull` to hydrate the current checkout.
- `git drs push` synchronizes payloads and records before publishing Git refs.
- `git drs add-ref` references existing DRS records, including Globus-backed objects.
- `git drs add-url` indexes existing S3 objects from a TSV manifest.
- `git drs rm` removes tracked paths from the index and worktree. Remote records and payloads remain available to older commits.

## Bucket Mapping Model

End users should not need to know the bucket name.

Push and pull depend on server-side bucket mapping for the requested scope. That mapping is normally provisioned once by a steward/admin using the bucket commands.

## Common Commands

| Command | Description |
| --- | --- |
| `git drs install` | Install global `git-drs` filter config |
| `git drs init` | Explicitly initialize or repair repository-local `git-drs` state |
| `git drs remote add <endpoint-or-alias>` | Add a DRS remote (operational: Calypr/Gen3 and Terra; catalog-only: Synapse and CGC) |
| `git drs preset list` | List the non-secret presets embedded in this release |
| `git drs remote list` | List configured remotes |
| `git drs remote remove <name>` | Remove a configured DRS remote |
| `git drs remote set <name>` | Set the default remote |
| `git drs track <pattern>` | Track files or globs |
| `git drs untrack <pattern>` | Stop tracking files or globs |
| `git drs rm <path>...` | Remove tracked DRS/LFS files from Git |
| `git drs ls-files` | List visible files and directories |
| `git drs pull` | Hydrate pointer files in the current checkout |
| `git drs push` | Register/upload objects and push refs |
| `git drs add-url` | Index existing S3 objects from a TSV manifest |
| `git drs add-ref` | Add a local reference to an existing DRS object |
| `git drs query` | Query a DRS object by ID |
| `git drs copy-records` | Copy Syfon records between remotes for one scope |

## Documentation

- [Documentation Home](docs/index.md)
- [Installation](docs/installation.md)
- [Getting Started](docs/getting-started.md)
- [Commands Reference](docs/commands.md)
- [Access-Method Selection](docs/access-method-selection-and-authentication.md)
- [Globus workflow](docs/globus-add-url.md)
- [AnVIL workflow](docs/anvil.md)
- [Logging](docs/logging.md)
- [Troubleshooting](docs/troubleshooting.md)
- [Developer Guide](docs/developer-guide.md)
- [Publishing documentation with GitHub Pages](docs/github-pages.md)
- [GA4GH DRS Scalability Gaps](docs/ga4gh-drs-scalability-gaps.md)

## Requirements

- Git
- access credentials for the target Gen3/Syfon deployment
- Go 1.26.6+ for local builds

## Support

- [GitHub Issues](https://github.com/calypr/git-drs/issues)
- [GitHub Releases](https://github.com/calypr/git-drs/releases)
