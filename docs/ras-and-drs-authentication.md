# How NIH RAS Fits into DRS Authentication Discovery

The **NIH Researcher Auth Service (RAS)** supplies identity and permission
evidence that a DRS service can accept. RAS implements GA4GH Passport and
authentication standards; it is an NIH service rather than a separate GA4GH
standard. It supports researcher login and provides Passports containing
authorization claims, called Visas.

Source: [NIH RAS documentation](https://auth.nih.gov/docs/RAS/serviceofferings.html).

## Role in the DRS Access Flow

| Step | Role of DRS and RAS |
| --- | --- |
| **Discover authentication** | DRS `OPTIONS /objects/{object_id}` advertises accepted authentication types and issuers for an object. If RAS is an accepted Passport issuer, that identifies a possible credential source. |
| **Obtain credentials** | A RAS-integrated application authenticates the researcher through RAS and obtains the applicable Passport through the supported integration. |
| **Query the DRS API** | The client presents the Passport using DRS's Passport-enabled POST operation. The receiving service validates the evidence and decides whether access is permitted. |
| **Retrieve the payload** | The client follows the selected access method, potentially obtaining a signed URL or authorization headers. Storage may still require separate credentials. |

This flow combines [DRS discovery and access mechanisms](https://ga4gh.github.io/data-repository-service-schemas/docs/)
with [RAS login and Passport services](https://auth.nih.gov/docs/RAS/serviceofferings.html).
Advertising RAS as an issuer does not itself configure the client's RAS
integration or grant the researcher access.

## Combining Data from One or More DRS Servers

A researcher wants to combine datasets referenced by DRS identifiers. The
client must determine authentication requirements for each object's DRS API
operations and payload access methods.

RAS can reduce repeated logins across participating repositories and let them
evaluate common identity and permission evidence. Each repository still makes
its own authorization decision; a shared login does not imply access to every
dataset.

Source: [NIH RAS overview](https://datascience.nih.gov/researcher-auth-service-initiative).

For this use case, the client should:

- Discover accepted authentication types and issuers for each object.
- Obtain an applicable RAS Passport when supported and needed.
- Reuse credentials only where their intended destination and scope permit.
- Determine payload authentication separately from DRS metadata authentication.
- Identify objects requiring additional authorization while allowing retrieval
  of accessible data.

## Example: NCBI dbGaP

NCBI's dbGaP portal lets users authenticate through RAS and download an
encrypted dbGaP Passport for access through systems such as NCBI DRS. That
particular Passport is restricted to NCBI controlled resources and differs
from the Passport issued directly by NIH CIT RAS.

This illustrates why a client must check credential applicability before
reusing a Passport across DRS servers.

Source: [NCBI dbGaP Power User Portal](https://www.ncbi.nlm.nih.gov/gap/power-user-portal/).
