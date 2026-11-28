# ---- build ----
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=2.0.0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/hardlinkerr ./cmd/hardlinkerr

# ---- runtime: static binary, no shell ----
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=builder /out/hardlinkerr /app/hardlinkerr
ENV CONFIG_DIR=/app/config \
    LISTEN_ADDR=:5000
EXPOSE 5000
HEALTHCHECK --interval=60s --timeout=5s --start-period=10s CMD ["/app/hardlinkerr", "healthcheck"]
ENTRYPOINT ["/app/hardlinkerr"]
CMD ["serve"]
