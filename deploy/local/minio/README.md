# Local S3 compatibility fixture

The Compose object store and isolated dependency test build this Dockerfile;
neither pulls an unofficial replacement image. The upstream registry image is
unavailable. MinIO's [official README](https://github.com/minio/minio/blob/master/README.md)
now describes a source-only distribution and an unmaintained repository. This
fixture is limited to synthetic local/CI S3 compatibility tests. Production
storage remains the configured managed S3 authority.

The [official security release](https://github.com/minio/minio/releases/tag/RELEASE.2025-10-15T17-29-55Z)
fixes the upstream session-policy bypass. Its exact source commit is
`9e49d5e7a648f00e26f2246f4dc28e6b07f8c84a`; the build verifies archive SHA256
`45521908307306e925c98d629e1c17d78c8b72b6ee242b1bfb1409f7d8ee5841`.
The build uses the upstream locked Go module graph with `-mod=readonly`,
digest-pinned Go 1.27.3, disabled automatic toolchain selection and the digest-pinned Alpine 3.23
runtime. It does not modify upstream source. No floating latest tag or third
party binary is used. First build requires network access and additional time
to compile the source; later builds reuse Docker's layer cache.

The image preserves upstream `LICENSE`, `NOTICE`, and the complete corresponding
source archive under `/usr/share/licenses/minio` and
`/usr/share/minio/source.tar.gz`. Upstream is licensed AGPL-3.0-or-later. The
fixture stays inside local validation; this does not authorize redistributing
it or changing production licensing/storage choices.

From the backend root, build and run only against synthetic loopback storage:

```sh
docker build -t planext4u-local/minio:release.2025-10-15t17-29-55z deploy/local/minio
docker run --rm --name p4u-s3-validation \
  -p 127.0.0.1:19000:9000 \
  -e MINIO_ROOT_USER=p4u-synthetic-validation \
  -e MINIO_ROOT_PASSWORD=p4u-synthetic-test-password \
  planext4u-local/minio:release.2025-10-15t17-29-55z
```

`make test-media-s3-integration` builds this same pinned image and starts a
disposable loopback-only store on a random port. It supplies all required S3 test
variables to the real adapter test, which checks signed upload overwrite denial,
bounded reads, immutable processed writes, conflicting conditional PUT denial,
original-source preservation and deletion. The script rejects a non-loopback
binding and always removes its own test container. It never uses inherited
provider credentials or an external endpoint. `make test-media-integration`
requires this gate before the PostgreSQL lifecycle tests, and the backend CI
media integration step runs that target. Missing Docker, an unavailable build
or a failing real S3 operation fails the gate rather than silently skipping it.

The default Compose API/console ports bind to loopback. The fixture runs as
UID 10001 and includes a live health check. Credentials above are synthetic test
values and must never be used for actual accounts or production data.
