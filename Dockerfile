FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build

ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-$(go env GOARCH)} \
    go build -trimpath -ldflags='-s -w' -o /out/relaybot .

FROM alpine:3.22

RUN apk add --no-cache ca-certificates \
    && mkdir -p /data/identity /run/ts6-relay /etc/ts6-relay \
    && chown -R 10001:10001 /data /run/ts6-relay \
    && chmod 0700 /data/identity

COPY --from=build /out/relaybot /usr/local/bin/relaybot
COPY THIRD_PARTY_NOTICES /usr/share/licenses/ts6-relay/THIRD_PARTY_NOTICES

WORKDIR /data
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/relaybot"]
CMD ["-config", "/etc/ts6-relay/config.yaml"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/usr/local/bin/relaybot", "healthcheck"]
