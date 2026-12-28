# The image has only the binary. Build it with `make docker-build`, which gives
# VERSION.

FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /fbvault ./cmd/fbvault

FROM gcr.io/distroless/static:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="fbvault" \
      org.opencontainers.image.description="Backs up and restores Firebird databases" \
      org.opencontainers.image.source="https://github.com/henryx/fbvault" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /fbvault /usr/bin/fbvault
# The user nonroot of distroless, as a number so that Kubernetes can check that
# it isn't root. Keep it in step with IMAGE_UID in the Makefile.
USER 65532:65532
ENTRYPOINT ["/usr/bin/fbvault"]
