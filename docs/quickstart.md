# Quick start

Connect a Git repository to Calypr and run your first data transfer.

## 1. Install git-drs

Follow the [installation guide](installation.md). Check that Git can find the
executable with `git drs version`.

## 2. Choose a preset and credential source

See the non-secret server defaults included with your installed release:

```bash
git drs preset list
git drs preset show calypr
```

The built-in aliases are `calypr`, `terra`, `synapse`, and `cgc`. Only
Calypr/Gen3 and Terra currently have operational runtime adapters; Synapse and
CGC are catalog-only presets. Presets supply
the endpoint, provider adapter, and usual authentication method; they never
contain credentials.

For the Calypr/Gen3 workflow below, download your Gen3 API credentials JSON
from your commons profile page and save it somewhere stable, for example:

```bash
~/.gen3/credentials.json
```

Typical flow:

1. Sign in to the Gen3 portal.
2. Open your profile page.
3. Click `Create API Key`.
4. Download the JSON file.
5. Save it somewhere stable.

On the command line, refer to the file as `file:~/.gen3/credentials.json`.
See [remote configuration](commands.md#git-drs-remote-add-name-endpoint-or-alias-flags) for the credential sources available for each authentication method.

## 3. Connect an existing repository

For content SHA-256 pointers, check whether your service advertises digest
lookup. If discovery is silent, follow the [lookup setup](getting-started.md#resolve-file-digests)
after adding the remote and before pulling.

```bash
git clone 'https://git.example.org/team/data.git'
cd data
git drs remote add origin calypr --scope example-org/example-project \
  --credential file:~/.gen3/credentials.json
git drs pull
```

Replace the example URL and scope with the values for your repository.

## 4. Start a new repository

```bash
mkdir my-data-repo
cd my-data-repo
git init
git remote add origin 'https://git.example.org/team/my-data-repo.git'
git drs remote add origin calypr --scope example-org/example-project \
  --credential file:~/.gen3/credentials.json
git drs track "*.bam"
git add .gitattributes
git commit -m "Configure tracked files"
```

Use your Git repository URL and your Calypr organization and project.
The Git and DRS remotes both use the name `origin` so `git drs push` can
publish the Git branch after data synchronization.

## 5. Update, hydrate, and publish

Update Git history:

```bash
git pull
```

Hydrate tracked pointer files already present in the checkout:

```bash
git drs pull
```

Register/upload tracked objects and complete the managed push flow:

```bash
git drs push
```

Use plain `git push` only when you intentionally want Git-only ref updates without the managed `git-drs` upload/registration path.

## Read next

- [Getting Started](getting-started.md) for the workflow model
- [Commands Reference](commands.md) for exact command behavior
