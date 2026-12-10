# syntax=docker/dockerfile:1
# DataHub service: two static Go binaries — datahub (operator CLI: migrations,
# import, split, bench) and datahub-api (HTTP API server).

FROM golang:1.27-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
COPY openapi/ openapi/
RUN go build -trimpath -ldflags="-s -w" -o /out/datahub ./cmd/datahub && \
    go build -trimpath -ldflags="-s -w" -o /out/datahub-api ./cmd/datahub-api

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S app && adduser -S app -G app
COPY --from=build /out/datahub /usr/local/bin/datahub
COPY --from=build /out/datahub-api /usr/local/bin/datahub-api
COPY --chmod=755 docker/entrypoint.sh /usr/local/bin/docker-entrypoint.sh
USER app
EXPOSE 8000
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
