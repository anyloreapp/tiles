# syntax=docker/dockerfile:1.7

FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/tiles .

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=builder /out/tiles /tiles
EXPOSE 8000
HEALTHCHECK --interval=15s --timeout=4s --start-period=25s --retries=3 \
  CMD ["/tiles", "-healthcheck"]
ENTRYPOINT ["/tiles"]
