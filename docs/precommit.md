# Pre-commit hook

`git drs init` installs a local hook that runs `git drs precommit`. The hook
checks staged Git blobs and asks for confirmation before committing oversized
files directly to Git. Files staged as Git LFS or DRS pointers are exempt.
The hook works without a DRS connection.

Older releases wrote path mappings and tombstones under `.git/drs/pre-commit`.
The current hook does not use those files. Existing directories are left on
disk. The separate DRS object metadata under `.git/drs/lfs/objects` still
supports transfer and lookup.
