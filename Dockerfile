# syntax=docker/dockerfile:1
# BBcast 中心服务端镜像（多阶段、纯静态、非 root）。
# 支持交叉构建：buildx --platform linux/amd64 / linux/arm64

# ---------- 构建阶段 ----------
FROM --platform=$BUILDPLATFORM golang:1.22 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
# 先拉依赖，利用缓存
COPY go.mod go.sum ./
RUN go env -w GOPROXY=https://proxy.golang.org,direct && go mod download
COPY . .
# 纯 Go 静态编译（CGO 关闭）
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/bbcast-server ./cmd/bbcast-server

# ---------- 运行阶段 ----------
FROM alpine:3.20
RUN apk add --no-cache ca-certificates \
 && addgroup -S bbcast && adduser -S -G bbcast bbcast \
 && mkdir -p /data && chown bbcast:bbcast /data
WORKDIR /app
COPY --from=build /out/bbcast-server /app/bbcast-server
COPY webassets /app/webassets
USER bbcast
# 数据目录（CA、JSON 存储、制品仓库）建议挂卷持久化
VOLUME ["/data"]
EXPOSE 8443
ENTRYPOINT ["/app/bbcast-server"]
# 单端口 :8443 同时提供网页控制台(HTTPS)与设备Agent(WSS)。数据落 /data，静态资源在 /app/webassets。
# 放在反向代理/沙箱预览后面时，可改用 -addr 0.0.0.0:PORT -tls false 走明文回源。
# 默认双栈监听（IPv4+IPv6）：:8443；仅 IPv4 用 0.0.0.0:8443，仅 IPv6 用 [::]:8443。
CMD ["-data","/data","-webassets","/app/webassets","-addr",":8443","-tls","true"]
