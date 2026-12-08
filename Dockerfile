FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build go test -race ./... && go vet ./... && CGO_ENABLED=0 go build -trimpath -o /out/tiles .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/tiles /tiles
EXPOSE 8000
ENTRYPOINT ["/tiles"]
