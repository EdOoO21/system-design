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

FROM alpine:3.22 AS app
COPY --from=build /out/ /usr/local/bin/
USER 10001

FROM build AS audit-build
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/load-audit ./cmd/load-audit

FROM grafana/k6:1.0.0 AS k6

FROM app AS load-test
COPY --from=k6 /usr/bin/k6 /usr/local/bin/k6
COPY --from=audit-build /out/load-audit /usr/local/bin/load-audit
COPY deploy/run-load.sh /usr/local/lib/run-load.sh
ENTRYPOINT ["/bin/sh", "-ec", "tr -d '\\r' < /usr/local/lib/run-load.sh | /bin/sh"]
