# ADR 0006: Resolve content SHA-256 digests to DRS identifiers

## Status

Proposed

## Context

A client may know the SHA-256 of a file but lack the identifier needed to retrieve its DRS record. In [`internal/lookup/lookup.go`](../internal/lookup/lookup.go), `GetObject` retrieves metadata by ID. `ObjectsByHashes` depends on Syfon's internal bulk hash API, which other DRS services need not implement.

### Current DRS behavior

The [DRS 1.5.0 OpenAPI paths][api] define how to retrieve objects and discover service information.

- [`GetObject`][get] takes an [`object_id`][id] at `GET /ga4gh/drs/v1/objects/{object_id}`. A 404 means the requested record was not found. Neither this operation nor bulk object retrieval defines reverse lookup by digest.
- [`DrsObject.checksums`][object] is required and contains at least one checksum. SHA-256 is optional. Blob checksums cover file bytes. Bundle checksums cover a concatenation of sorted member checksums.
- [`Checksum.checksum` and `Checksum.type`][checksum] pair a hex value with its algorithm. The type **SHOULD** use an [IANA Hash Name String][iana] such as `sha-256`. Other names are permitted. Returning a checksum says nothing about whether the server indexes it.
- [`GET /ga4gh/drs/v1/service-info`][info] [combines GA4GH Service Info with `DrsService`][response]. The [DRS fields][service] describe bulk limits and object statistics. None advertises checksum lookup.

## Goals

Resolve a content digest within the selected remote and project, prefer a known server lookup, and let users install a local TSV table when server support is absent or unknown. Preserve the normal DRS authorization and integrity checks.

## Non-goals

Leave DRS endpoints, pointer formats and identifier-based retrieval unchanged. Exclude cross-service searches, bundle checksums and [derived cache OIDs](./multi-drs-reference-identity-adr.md#context). A 64-digit hex string alone cannot establish that an OID represents file bytes.

## Decision

### Determine capability before looking up a digest

Check the selected remote's `/service-info` for a recognized provider declaration. Prefer a versioned declaration that either identifies a SHA-256 lookup protocol with defined no-match semantics or explicitly denies support. This is a recommendation for providers, outside the current standard.

When no declaration exists, use trusted per-remote configuration identifying the deployed protocol or explicitly declaring no support. Only an explicit negative establishes **unsupported**. Missing evidence (including a missing `/service-info` endpoint), conflicting declarations and unfamiliar protocols leave support **unknown**. Reassess when the remote or authorization scope changes.

| Capability | Client behavior |
| --- | --- |
| Supported | Use the documented server operation. A definitive empty result means no visible match in this scope. Return that result without consulting the table. |
| Unsupported | Use the installed table for this scope. If absent, explain that local installation is required. |
| Unknown | Avoid speculative requests containing the digest. Use an explicitly installed, matching table and disclose that discovery was inconclusive. Otherwise report unknown capability and offer configuration or table installation. |

Stop and surface authorization failures, timeouts, rate limits and server errors during discovery or lookup. These failures do not change capability or trigger fallback. Treat a lookup 404 as a digest miss only when the established protocol unambiguously defines it that way. Otherwise report an indeterminate result.

### Local mapping

The installed mapping format is deliberately small and stable. It requires
`sha256` and `drs_uri` columns, one pair per row. Extra columns are ignored.
The Go command owns validation, scope checking and installation of this
canonical format.

Inventory conversion belongs in input-specific tooling. For example, the
Terra inventory workflow and other producer-specific transforms should remain
separate Python scripts while they are tied to a particular TSV producer. Do
not add producer-specific header guessing or data transformation to the
general Go CLI. If the Go CLI later gains a general import command, it should
normalize source columns to the canonical mapping format before calling the
same installer.

Import tools that support arbitrary inventory TSVs should offer semantic
column selection with a small set of documented aliases and explicit column
overrides. Aliases cover common names for the DRS URI, content path, size,
MD5 and SHA-256. Normalize header case and surrounding whitespace, detect
ambiguous aliases, and require an override when multiple columns match one
role. An override selects a source header explicitly. When a source contains
SHA-256, use its values after normalization and validation; calculate hashes
from payload bytes only when the values are absent and a payload source is
available. Path and URI matching in a separate checksum TSV must be selected
explicitly so duplicate identities cannot silently join to the wrong row.

Apply the same normalization to queries and mappings. Trim surrounding whitespace, remove an optional `sha256:` prefix, require exactly 64 hexadecimal digits and compare in lowercase. Require a valid `drs://` URI bound to the configured authority or trusted compact prefix. Preserve the [opaque ID's case and encoding][principles]. Reject empty IDs, access URLs and references outside the selected scope.

Collapse identical pairs after normalization. Reject an import that assigns different digests to the same identifier. [DRS permits multiple IDs for the same data][principles], so retain distinct IDs for a digest. For either source, report ambiguity if multiple distinct IDs remain in scope and require an explicit identifier. Report a missing table entry as a local miss only.

### Installation and validation

Install explicitly as a private, clone-local snapshot bound to the service and project. Validate the entire input offline with bounded resource use. Reject empty, malformed or conflicting tables and identify affected rows where possible. Replace the previous snapshot atomically on success, without merging. Keep the previous version on failure. Record source and installation time so users can identify stale data. Report unreadable or corrupt tables separately from missing entries.

Treat a unique result as a candidate. Resolve it through the normal authorized DRS metadata path and check the returned identity, scope and blob checksum before accepting it. Accept `sha256` as a compatibility spelling of `sha-256`, consistent with [`downloadResolvedToCache`](../internal/resolver/resolver.go). Reject mismatches and report a missing SHA-256 as unverifiable. Report a missing mapped object as a possibly stale reference. Verify downloaded bytes against the requested digest before use.

Tables can reveal dataset membership. Keep them out of Git and logs, restrict local access, and never let an import supply credentials, select a new server or grant access.

## Alternatives considered

- **Probe with a digest or known object.** A successful ID lookup could simply match an ID that looks like a digest. A miss could reflect missing data, visibility or an absent route. Even a control object requires stable permissions. [Object `OPTIONS`][get] only describes authorization.
- **Infer support from version or brand.** This avoids configuration, but optional extensions vary by deployment.
- **Always consult the table first.** This saves discovery requests but lets stale data override a live index.

## Consequences

Existing ID-only servers can participate without changes. Operators must keep remote configuration and snapshots current. Validation on use avoids a server scan at installation, but adds metadata requests and excludes objects without verifiable SHA-256 from digest resolution.

Keeping producer-specific conversion in Python avoids coupling the core Go
CLI to each repository or platform's inventory schema. It creates a small
maintenance cost for those scripts. A reusable importer may move into Go if
multiple workflows converge on the same import contract.

### Contract impact

This decision requires no DRS schema or `/service-info` change. Standardizing automatic discovery would require a separate agreement. [GA4GH PR #419][proposal] proposes matching across checksum types and does not define a capability signal. It is outside DRS 1.5.0.

## Open questions

Which lookup protocol and capability declaration should providers standardize, including distinct unsupported and no-match responses?

## Future tool integrations

A future tool could import [Gen3 PFB][pfb] exports and produce the same TSV table. PFB fields vary by producer. For example, the [BioData Catalyst schema][bdc] includes `object_id` and `md5sum`, which alone cannot supply a SHA-256 mapping. No repository convention identifies the relevant fields. This integration would need a documented producer schema and sample export linking each file's SHA-256 to its DRS URI.

[api]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/data_repository_service.openapi.yaml#L113-L123
[get]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/paths/objects@%7Bobject_id%7D.yaml#L1-L52
[id]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/components/parameters/ObjectId.yaml
[object]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/components/schemas/DrsObject.yaml#L54-L67
[checksum]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/components/schemas/Checksum.yaml#L1-L20
[iana]: https://www.iana.org/assignments/named-information/named-information.xhtml#hash-alg
[info]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/paths/service-info.yaml#L1-L43
[response]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/components/responses/200ServiceInfo.yaml
[service]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/components/schemas/DrsService.yaml#L1-L31
[principles]: https://github.com/ga4gh/data-repository-service-schemas/blob/drs-1.5.0/openapi/tags/DrsApiPrinciples.md#drs-ids
[pfb]: https://uc-cdis.github.io/pypfb/detailed_pfb_doc.html#schema
[bdc]: https://bdcatalyst.gitbook.io/biodata-catalyst-documentation/written-documentation/explore-available-data/gen3-discovering-data/pfb-files#schema
[proposal]: https://github.com/ga4gh/data-repository-service-schemas/pull/419
