FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/yabot ./cmd/yabot

FROM scratch AS binary
COPY --from=build /out/yabot /yabot

# Refresh the index digest with docker buildx imagetools inspect gcr.io/distroless/static-debian12:nonroot.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/yabot /usr/local/bin/yabot
USER nonroot
ENTRYPOINT ["/usr/local/bin/yabot", "-config", "/etc/yabot/config.toml"]
