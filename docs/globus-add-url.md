# Reference and pull Globus objects

Register objects with their Globus access methods in the DRS service first.
In git-drs, use the DRS URIs to create references, then pull through Globus.

```bash
git drs add-ref --manifest references.tsv --remote origin
git add .gitattributes data
git commit -m "Reference existing Globus data"
git drs pull origin --access-method globus -I 'data/**'
```

The reference manifest contains `drs_uri` and `path` columns. See
[Globus setup](globus.md) for destination collection and authentication settings,
or the [integration tutorial](../tests/globus-user-integration-test/README.md)
for a mixed Globus and Syfon project.
