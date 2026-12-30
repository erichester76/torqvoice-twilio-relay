FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/relay ./cmd/relay \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/relayctl ./cmd/relayctl

FROM alpine:3.21
RUN apk add --no-cache ca-certificates wget \
 && adduser -D -H -u 10001 relay
WORKDIR /app
COPY --from=build /out/relay /out/relayctl /usr/local/bin/
COPY testdata/voice-voicemail.xml /etc/relay/voice-voicemail.xml
RUN mkdir -p /data && chown relay:relay /data
USER relay
ENV DATA_DIR=/data \
    LISTEN_ADDR=0.0.0.0:8080 \
    VOICE_TWIML_FILE=/etc/relay/voice-voicemail.xml
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=15s --timeout=3s --retries=3 CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/relay"]
