# syntax=docker/dockerfile:1.18
ARG SERVICE_COMMAND=platform
FROM golang:1.27.3-alpine3.23 AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=unknown
ARG SERVICE_COMMAND=platform
WORKDIR /src
RUN apk add --no-cache ca-certificates
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    case "${SERVICE_COMMAND}" in platform|staging-slice|gateway|identity|configuration|catalog|transaction|admin|customer-web|audit|media|messaging|notification|carrier-callback|carrier-consignment-verifier|media-bound-photo-erasure|media-bound-signature-erasure|media-erasure-restore|media-erasure-checkpoint) ;; *) exit 2 ;; esac && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o /out/planext4u ./cmd/${SERVICE_COMMAND}
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/secret-bootstrap ./cmd/secret-bootstrap
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/migrate ./cmd/migrate

FROM scratch AS minimal-runtime
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=65532:65532 /out/planext4u /planext4u
COPY --from=build --chown=65532:65532 /out/secret-bootstrap /secret-bootstrap
COPY --from=build --chown=65532:65532 /out/migrate /migrate
COPY --from=build --chown=65532:65532 /src/migrations /migrations
USER 0:0
EXPOSE 8080
ENTRYPOINT ["/secret-bootstrap"]
CMD ["/planext4u"]

# Only media requires native codecs. Other service runtimes retain scratch.
FROM alpine:3.23@sha256:ff7f0c727dd796aa36787bfcd9a64bf35a6ce72a73451b3359fde849b6703d63 AS media-runtime
RUN apk add --no-cache ca-certificates ffmpeg
COPY --from=build --chown=65532:65532 /out/planext4u /planext4u
COPY --from=build --chown=65532:65532 /out/secret-bootstrap /secret-bootstrap
COPY --from=build --chown=65532:65532 /out/migrate /migrate
COPY --from=build --chown=65532:65532 /src/migrations /migrations
ENV MEDIA_FFMPEG_PATH=/usr/bin/ffmpeg MEDIA_FFPROBE_PATH=/usr/bin/ffprobe TMPDIR=/var/planext4u-media-work
USER 0:0
EXPOSE 8080
ENTRYPOINT ["/secret-bootstrap"]
CMD ["/planext4u"]

FROM minimal-runtime AS platform-runtime
FROM minimal-runtime AS staging-slice-runtime
FROM minimal-runtime AS gateway-runtime
FROM minimal-runtime AS identity-runtime
FROM minimal-runtime AS configuration-runtime
FROM minimal-runtime AS catalog-runtime
FROM minimal-runtime AS transaction-runtime
FROM minimal-runtime AS admin-runtime
FROM minimal-runtime AS customer-web-runtime
FROM minimal-runtime AS audit-runtime
FROM minimal-runtime AS messaging-runtime
FROM minimal-runtime AS notification-runtime

# Carrier ingress processes use dedicated files and an unprivileged process.
FROM scratch AS carrier-ingress-runtime
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=65532:65532 /out/planext4u /planext4u
USER 65532:65532
ENTRYPOINT ["/planext4u"]

FROM carrier-ingress-runtime AS carrier-callback-runtime
FROM carrier-ingress-runtime AS carrier-consignment-verifier-runtime

# Privacy operators receive only their separately mounted authority files.
# They do not use the ordinary service credential bootstrap or HTTP surface.
FROM carrier-ingress-runtime AS media-bound-photo-erasure-runtime
FROM carrier-ingress-runtime AS media-bound-signature-erasure-runtime
FROM carrier-ingress-runtime AS media-erasure-restore-runtime
FROM carrier-ingress-runtime AS media-erasure-checkpoint-runtime

FROM ${SERVICE_COMMAND}-runtime AS runtime
