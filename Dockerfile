# syntax=docker/dockerfile:1
# DataHub service: single static Go binary (chi HTTP API + golang-migrate).

FROM golang:1.27-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
COPY openapi/ openapi/
RUN go build -trimpath -ldflags="-s -w" -o /out/datahub ./cmd/datahub

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S app && adduser -S app -G app
COPY --from=build /out/datahub /usr/local/bin/datahub
COPY --chmod=755 docker/entrypoint.sh /usr/local/bin/docker-entrypoint.sh
USER app
EXPOSE 8000
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["serve"]
