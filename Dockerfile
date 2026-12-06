# Static Go binary on distroless: no shell, runs as uid 65532, ~20 MB.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go vet ./... && go test ./... && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mc-controller .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/mc-controller /mc-controller
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mc-controller"]
