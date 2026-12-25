# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod *.go ./
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /bridge .

FROM alpine:3.24
RUN apk add --no-cache ca-certificates ffmpeg
WORKDIR /app
ADD --chmod=0444 --checksum=sha256:5f07d4d2712c71468242eb831b0d3aa5da878a492c1934c12fb04eb258b28928 https://github.com/songloft-org/songloft-plugin-miot/releases/download/v2026.12.23.0/miot.jsplugin.zip ./miot.jsplugin.zip
COPY LICENSE ./LICENSE
COPY --from=builder /bridge /app/bridge
USER 65532:65532
EXPOSE 8090
ENTRYPOINT ["/app/bridge"]
