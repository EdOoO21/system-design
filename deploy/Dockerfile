FROM golang:1.25 AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY stubs ./stubs
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/rental-api ./cmd/api \
 && CGO_ENABLED=0 go build -trimpath -o /out/rental-worker ./cmd/worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/external-stubs ./stubs/cmd/external-stubs

FROM alpine:3.22
COPY --from=build /out/ /usr/local/bin/
USER 10001
