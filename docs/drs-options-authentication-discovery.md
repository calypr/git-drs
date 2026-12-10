# DRS OPTIONS Authentication Discovery

DRS `OPTIONS` provides object-specific authentication discovery. Introduced in
DRS 1.3, it lets a client discover accepted authentication types and issuers
before requesting an object's metadata.

Source: [GA4GH DRS release notes](https://github.com/ga4gh/data-repository-service-schemas/blob/master/README.md).

## Discovering Authentication for Object Metadata

The client sends an unauthenticated request:

```http
OPTIONS /ga4gh/drs/v1/objects/{object_id}
```

An illustrative response is:

```json
{
  "drs_object_id": "example-object",
  "supported_types": ["BearerAuth"],
  "bearer_auth_issuers": ["https://identity.example.org"]
}
```

The response advertises accepted authentication types—`None`, `BasicAuth`,
`BearerAuth`, or `PassportAuth`—and bearer or Passport issuers. The client
chooses a supported option and obtains suitable credentials. `OPTIONS` itself
does not perform login or issue tokens.

Source: [DRS specification](https://ga4gh.github.io/data-repository-service-schemas/docs/#tag/Objects).

## Three Stages of Authentication

| Stage | Where the client discovers authentication |
| --- | --- |
| **Read object metadata** | `OPTIONS /objects/{object_id}` |
| **Obtain an access URL** | `access_methods[].authorizations` in the returned `DrsObject`; requirements can differ from metadata access |
| **Retrieve payload bytes** | The returned access URL and headers, plus any separately required storage credentials |

Discovery is per object, so one server need not have a single authentication
policy. The specification defines `204` and `405` discovery responses as
defaulting to `None`; that does not guarantee subsequent access succeeds.

Source: [DRS specification](https://ga4gh.github.io/data-repository-service-schemas/docs/).

## Remaining Gap: Payload Authentication

DRS supports signed URLs, supplied authorization headers, and storage
credentials acquired outside DRS. A URL without headers can represent either
public data or private data requiring those external credentials.

Consequently, `OPTIONS` helps discover DRS API authentication but does not
fully resolve every payload's login workflow.

Source: [DRS authentication and content-access guidance](https://ga4gh.github.io/data-repository-service-schemas/preview/release/drs-1.3.0/docs/#section/Authorization-and-Authentication).

