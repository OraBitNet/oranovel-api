# 单阶段构建：本仓库只有 Go 代码，不含任何前端产物。
# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26
FROM golang:${GO_VERSION}-alpine AS build
RUN apk add --no-cache ca-certificates tzdata git
WORKDIR /src
ARG BUILD_PROXY
ARG GOPROXY_URL=https://goproxy.cn,direct
ENV https_proxy=${BUILD_PROXY} http_proxy=${BUILD_PROXY} GOPROXY=${GOPROXY_URL}
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/oranovel ./cmd/oranovel

FROM alpine:3.20 AS runtime
RUN addgroup -S oranovel && adduser -S -G oranovel oranovel \
    && apk add --no-cache ca-certificates tzdata postgresql16-client
WORKDIR /app
COPY --from=build /out/oranovel /app/oranovel
RUN mkdir -p /data/uploads /data/private && chown -R oranovel:oranovel /data
USER oranovel
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=25s --retries=5 \
  CMD if [ "$1" = "worker" ]; then kill -0 1; else wget -qO- http://127.0.0.1:8080/healthz >/dev/null; fi
ENTRYPOINT ["/app/oranovel"]
CMD ["serve"]
