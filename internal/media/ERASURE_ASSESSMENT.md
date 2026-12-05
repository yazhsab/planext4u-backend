# Private media erasure assessment

The media service offers a read-only country assessment at `POST /internal/v1/media-erasure-assessment`. It uses a dedicated HMAC key and purpose-specific request and response proofs. Keep the endpoint on the private service network and configure HTTPS between admin and media outside development.

Enable it on media with these settings.

- `MEDIA_ERASURE_ASSESSMENT_ENABLED=true`
- `MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE` points to a protected regular file containing 32–64 raw bytes. Mount the same dedicated key on the admin consumer.
- `MEDIA_ERASURE_ASSESSMENT_SCOPES_JSON` lists exact tenant and country pairs, for example `[{"tenant_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","country":"IN"}]`. Use canonical UUIDs and uppercase country codes. Global assessment and unlisted scopes are rejected.

The endpoint defaults to disabled. Enable it only with the key and scope list configured together. The assessment uses the existing media owner runtime database permissions. Readiness verifies the required database query without sending provider requests. The normal media service still checks its bucket readiness for upload and serving operations.

## Observed facts

- Database counts come from one statement snapshot for the exact tenant, country and owner. They cover media rows whose recorded classification is `INTERNAL`, `CONFIDENTIAL` or `RESTRICTED`. The inventory includes lifecycle counts, the number of rows with a recorded resource reference, and tombstones with an unfinished scoped cleanup job. A resource reference is evidence of a media row binding. Its current validity in another domain requires that domain’s assessment.
- The database inventory contains at most 1,000 rows. A truncated inventory counts only those rows and signals that more exist. For up to eight of the counted rows, media checks the exact stored current object key after verifying its canonical tenant, owner and asset path. Noncanonical keys are counted as unverified without contacting the provider.
- Current-object checks use HEAD. All provider checks share a 750 ms budget with retries disabled. Provider-reported missing current objects and explicit delete markers are counted separately from unavailable or denied checks. A provider outage can leave all sampled rows unverified while the database inventory remains available.
- The object result counts explicit Object Lock legal hold and timed retention headers on present objects. A missing header is unverified. Timed retention is classified as active or elapsed at the provider check. The response exposes neither the headers nor individual object data.

On AWS S3, a denied HEAD may also mean a missing object when the role cannot list the bucket. The assessment treats that response as unverified. Retention and legal-hold metadata also require the relevant read permission and may be omitted. See [Amazon S3 HeadObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html) for the provider’s exact behavior.

The result contains aggregate counts and a database observation time. Object checks follow the database snapshot, so intervening storage changes can affect the observations. Empty inventory and missing current objects describe this read scope only. Derived or orphan objects outside sampled keys, backups, bucket lifecycle, account or legal policy, and cross-service disputes require separate evidence. The assessment grants review access only.

The PostgreSQL gate `MEDIA_ERASURE_ASSESSMENT` uses the actual media runtime role, signed HTTP requests and synthetic HEAD outcomes in a disposable database.

Set `MEDIA_ERASURE_ASSESSMENT_VERSIONS_ENABLED=true` to include historical-version observations for up to two canonical keys from the current-object sample. The option defaults off and requires the signed assessment to be enabled. Deploy an admin consumer that accepts `version_storage` before enabling it on media. The media identity needs `s3:GetBucketVersioning` and `s3:ListBucketVersions` scoped to the assessment tenant prefixes. The listing ignores prefix neighbors and stops after eight pages per key. The response groups keys with observed data versions, markers only, complete empty listings, truncated listings, unversioned storage or unavailable evidence. It contains counts of sampled keys only. A complete listing describes the provider observations during that request. Legal holds, retention and authorization for erasure require separate evidence.

`MEDIA_ERASURE_ASSESSMENT_OBSERVE_VERSION_NAMESPACE=true` separately samples up to two canonical asset namespaces. Deploy an Admin consumer that accepts `version_namespace` before setting the flag. The same scoped read permissions apply. The result counts complete, truncated, unversioned or unavailable asset listings and, for complete listings, the assets with original data, saved derivatives, additional generated derivatives, delete markers or unexpected paths. These findings can overlap. The endpoint returns counts without keys or version IDs. An S3-compatible provider can omit descendants while the original key or its marker exists. The assessment marks that scope unavailable when it cannot verify the descendant listing. All namespace reads share the existing provider time budget. These observations support review of processed media and carry no retention, legal-hold or erasure authority.
