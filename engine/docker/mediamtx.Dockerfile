# Builds MediaMTX from this fork's source.
# Build context: repository root (..), because the MediaMTX source lives there.
FROM golang:1.27-alpine3.24 AS build
RUN apk add --no-cache git
WORKDIR /s
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Downloads hls.js and writes internal/core/VERSION from git tags (needs .git in the context).
RUN go generate ./...
RUN CGO_ENABLED=0 go build -trimpath -o /out/mediamtx .

FROM alpine:3.24
RUN apk add --no-cache ca-certificates
COPY --from=build /out/mediamtx /mediamtx
COPY engine/deploy/mediamtx.yml /mediamtx.yml
EXPOSE 1935 8890/udp
ENTRYPOINT ["/mediamtx", "/mediamtx.yml"]
