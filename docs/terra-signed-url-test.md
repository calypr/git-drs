# Terra signed URL download integration test

> Note: dependencies
> ```TDR Snapshot: ANVIL_Test_RAS_DRS_RP_Datastorage_phs002409_c1_20261113_ANV6_202611131748
Exported workspace: anvil_drs_requester_pays_testing
```

`TestTerraDRSResolvesSignedURLAndDownloadsBytes` exercises a real object at
`data.terra.bio`. It is opt-in because it contacts Terra and Google Cloud,
requires authorization to the object, and downloads about 1.4 MB.

The test uses Google Application Default Credentials with the cloud-platform
scope to retrieve the DRS object. It checks the returned object ID, size, and
that it includes access methods. It resolves the `gs` access method's access ID,
requires Terra to return an HTTP(S) URL, then calls `DownloadToCache`. Finally,
it checks the downloaded size and verifies any returned MD5 and CRC32C checksums.

Run it with:

```sh
gcloud auth application-default login
export GOOGLE_PROJECT=your-authorized-billing-project
GIT_DRS_TERRA_DOWNLOAD_INTEGRATION=1 go test -v ./internal/resolver \
  -run '^TestTerraDRSResolvesSignedURLAndDownloadsBytes$'
```

`GOOGLE_PROJECT` is needed when Terra requires a requester billing project for
the access URL request. The test prints DRS requests and responses, including
headers and JSON bodies, to stdout to aid diagnosis. These may contain bearer
tokens and signed URLs: treat the output as sensitive and do not share it
without redacting credentials.

Terra may include a usable signed HTTPS access method in the object response
while rejecting the separate `/access/{access_id}` request unless the
`x-user-project` header is present. The test explicitly resolves the `gs`
access ID to check that path before it invokes the normal download flow, which
can use the inline HTTPS method. If the explicit resolution fails or returns
no HTTP(S) URL, the test stops and reports the live response.

GIT_DRS_DEBUG_NO_REDACT=1 can be set to print the full request and response bodies, including bearer tokens and signed URLs, to stdout. This is useful for debugging but should be used with care because it exposes sensitive information.