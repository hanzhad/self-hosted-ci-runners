FROM --platform=$BUILDPLATFORM golang:1.25 AS builder

ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ci-runners ./cmd/ci-runners
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/ci-runners ./cmd/ci-runners

FROM alpine:3.24
RUN apk add --no-cache ca-certificates git docker-cli tini \
    && addgroup -g 65532 -S ci-api \
    && adduser -u 65532 -S -G ci-api -H -s /sbin/nologin ci-runners \
    && mkdir -p /run/ci-runners /var/lib/ci-runners \
    && chown 65532:65532 /run/ci-runners /var/lib/ci-runners
COPY --from=builder /out/ci-runners /usr/local/bin/ci-runners
USER 65532:65532
EXPOSE 47291
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/ci-runners"]
CMD ["daemon"]
