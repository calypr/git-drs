# Reference and pull Globus objects

Start with DRS records that advertise a Globus access method. Use their DRS
URIs in an `add-ref` manifest. Use `add-url` for S3 manifests.

```bash
git drs add-ref --manifest references.tsv --remote origin
git add .gitattributes data
git commit -m "Reference existing Globus data"
git drs pull origin --access-method globus -I 'data/**'
```

The reference manifest contains `drs_uri` and `path` columns. See
[Globus setup](globus.md) for destination collection and authentication settings,
or the [integration tutorial](https://github.com/calypr/git-drs/tree/main/tests/globus-user-integration-test)
for a mixed Globus and Syfon project.
