# Install git-drs

The release installer supports macOS and Linux on Intel or ARM. It downloads
the release archive, verifies its SHA-256 checksum, and installs the binary
in `$HOME/.local/bin`.

Run the installer from a temporary directory. It keeps the downloads there.

```bash
work_dir="$(mktemp -d)"
cd "$work_dir"
curl --fail --location --output install.sh \
  https://raw.githubusercontent.com/calypr/git-drs/main/install.sh
bash install.sh
export PATH="$HOME/.local/bin:$PATH"
git drs version
```

To pin a version, pass its tag to `bash install.sh`. Choose a tag from
[GitHub Releases](https://github.com/calypr/git-drs/releases).

## Build from source

Use Go 1.26.6 or later for the current branch.

```bash
git clone https://github.com/calypr/git-drs.git
cd git-drs
make install
```

Add the Go binary directory to your `PATH`. By default, it is the `bin`
directory under `go env GOPATH`. Verify with `git drs version`.

Continue with the [quick start](quickstart.md) to configure a repository.
