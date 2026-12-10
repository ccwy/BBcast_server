# syntax=docker/dockerfile:1
# BBcast 中心服务端镜像（多阶段、纯静态、非 root）。
#
# 数据持久化（挂载 /data 卷即可整体持久化）：
#   - SQLite 数据库：/data/bbcast.db（+ -wal/-shm）—— 仅存必要基础数据（用户、设备指纹/登录时间、入网码）
#   - 制品(APK)本体：/data/artifacts/     - 媒体文件：/data/media/
#   - 公私钥/证书：  /data/*.crt /data/*.key   - 审计：/data/audit.jsonl
#
# SQLite 采用纯 Go 驱动 modernc.org/sqlite，无需 CGO/gcc，仍可用 CGO_ENABLED=0 静态编译。
# 支持交叉构建：buildx --platform linux/amd64 / linux/arm64

# ---------- 构建阶段 ----------
FROM --platform=$BUILDPLATFORM golang:1.22 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
# 先拉依赖，利用缓存（含 SQLite 纯 Go 依赖）
COPY go.mod go.sum ./
RUN go env -w GOPROXY=https://proxy.golang.org,direct && go mod download
COPY . .
# 纯 Go 静态编译（CGO 关闭；modernc.org/sqlite 为纯 Go 实现）
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/bbcast-server ./cmd/bbcast-server

# ---------- 运行阶段 ----------
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S bbcast && adduser -S -G bbcast bbcast \
 && mkdir -p /data && chown bbcast:bbcast /data
WORKDIR /app
COPY --from=build /out/bbcast-server /app/bbcast-server
COPY webassets /app/webassets
USER bbcast
# 数据目录（SQLite 库 + 制品 + 媒体 + 证书 + 审计）务必挂载此卷持久化
VOLUME ["/data"]
EXPOSE 8443
ENTRYPOINT ["/app/bbcast-server"]
# 单端口 :8443 同时提供网页控制台(HTTPS)与设备Agent(WSS)。数据落 /data，静态资源在 /app/webassets。
# 放在反向代理/沙箱预览后面时，可改用 -addr 0.0.0.0:PORT -tls false 走明文回源。
# 默认双栈监听（IPv4+IPv6）：:8443；仅 IPv4 用 0.0.0.0:8443，仅 IPv6 用 [::]:8443。
CMD ["-data","/data","-webassets","/app/webassets","-addr",":8443","-tls","true"]
