# Index existing S3 objects

Use `git drs add-url <manifest.tsv>` to register objects already in S3. The
manifest supplies each S3 URL or scoped key, destination path, SHA-256, and size.

```bash
git drs add-url files.tsv --remote origin --dry-run
git drs add-url files.tsv --remote origin --commit --branch main
git push
```

The first command checks the source objects. The second registers them in
Syfon and commits Git pointers for the existing bytes. See the
[manifest format and options](commands.md#git-drs-add-url-manifesttsv).
