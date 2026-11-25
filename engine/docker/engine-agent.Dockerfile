# Build context: engine/
FROM golang:1.27-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/engine-agent ./cmd/engine-agent

FROM alpine:3.24
# ffmpeg is here for the transcoding jobs this service will start later.
RUN apk add --no-cache ffmpeg ca-certificates \
    && adduser -D -u 10001 engine
COPY --from=build /out/engine-agent /usr/local/bin/engine-agent
USER engine
EXPOSE 7100
HEALTHCHECK --interval=10s --timeout=3s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:7100/healthz || exit 1
ENTRYPOINT ["engine-agent"]
