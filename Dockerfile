# syntax=docker/dockerfile:1
ARG WOL_BINARY_SOURCE=compiled

FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine AS compiled
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/ ./
RUN CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -buildvcs=false -trimpath -ldflags="-s -w" -o /out/wol-relay .

FROM scratch AS prebuilt
ARG TARGETOS
ARG TARGETARCH
COPY --chmod=0755 dist/${TARGETOS}-${TARGETARCH}/wol-relay /out/wol-relay

FROM ${WOL_BINARY_SOURCE} AS executable

FROM --platform=$BUILDPLATFORM alpine:3.23 AS data-dir
RUN install -d -m 0700 /out/data && touch /out/data/.volume

FROM scratch
COPY --from=executable /out/wol-relay /wol-relay
COPY --from=data-dir --chown=65532:65532 /out/data /data
USER 65532:65532
ENV WOL_LISTEN=:8080 WOL_DATA_DIR=/data
EXPOSE 8080
ENTRYPOINT ["/wol-relay"]
