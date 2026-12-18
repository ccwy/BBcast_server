# syntax=docker/dockerfile:1
# BBcast 中心服务端镜像（多阶段、纯静态、非 root）。可用于群晖/群晖 Container Manager。
#
# 端口：容器内服务端监听 23676（-tls=false 明文回源），由你自己的反向代理（另一端口）转发到 host:23676。
# TURN：默认监听 49200 UDP/TCP。设置 TURN_PUBLIC_IP 为公网 IPv4、IPv6 或 DDNS 域名后才会下发 turn: 地址并启用中转。
# IPv6/双栈：TURN 会按 TURN_PUBLIC_IP 的 A/AAAA 自动监听；Docker 默认 bridge 只发布 IPv4，
# IPv6 建议用 host 网络（见 docker-compose.ipv6.yml），或在 daemon 开启 ipv6/ip6tables 后发布 [::] 端口。
# 数据持久化（挂载 /data 卷即可整体持久化）：
#   - SQLite 数据库：/data/bbcast.db（+ -wal/-shm）—— 仅存必要基础数据（用户、设备指纹/登录时间、入网码）
#   - 制品(APK)：/data/artifacts/   - 媒体：/data/media/
#   - 应用层身份证书/私钥：/data/server.crt（或 server.cer）+ /data/server.key —— 必须由使用者放入且两者配对，
#     服务端不再生成、也不会覆盖；缺失或不配对时拒绝启动并在日志里说明原因
#   - 审计：/data/audit.jsonl
#
# SQLite 采用纯 Go 驱动 modernc.org/sqlite，无需 CGO/gcc，仍可用 CGO_ENABLED=0 静态编译。
# 支持交叉构建：buildx --platform linux/amd64 / linux/arm64

# ---------- 构建阶段 ----------
FROM --platform=$BUILDPLATFORM golang:1.22 AS build
ARG TARGETOS
ARG TARGETARCH
# 发布版本号由 GitHub Actions 通过 --build-arg VERSION=v1.4.16 注入；
# 直接 docker build 未传时保留 dev，避免把开发版误认为正式版。
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go env -w GOPROXY=https://proxy.golang.org,direct && go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X bbcast/server/internal/version.Version=${VERSION}" \
    -o /out/bbcast-server ./cmd/bbcast-server

# ---------- 运行阶段 ----------
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S bbcast && adduser -S -G bbcast bbcast \
 && mkdir -p /data && chown bbcast:bbcast /data
WORKDIR /app
# Go 默认 MADV_FREE 归还闲置堆，页被内核回收前仍计入 RSS，面板上像常驻不回落；
# madvdontneed=1 让归还真正降 RSS，代价是堆再增长时多几次缺页，中转负载可忽略。
# compose 里自设 GODEBUG 时须保留 madvdontneed=1，否则覆盖此默认。
ENV GODEBUG=madvdontneed=1
COPY --from=build /out/bbcast-server /app/bbcast-server
COPY webassets /app/webassets
USER bbcast
VOLUME ["/data"]
# EXPOSE 仅作文档说明，不会自动放行；IPv4/IPv6 都要在 docker run/compose 或宿主机防火墙放行。
EXPOSE 23676
EXPOSE 49200/udp
EXPOSE 49200/tcp
EXPOSE 49160-49199/udp
EXPOSE 49160-49199/tcp
ENTRYPOINT ["/app/bbcast-server"]
# 内部端口固定 23676、明文(-tls false)：由你的反向代理(另一个端口+你的域名证书)转发到 host:23676。
CMD ["-data","/data","-webassets","/app/webassets","-addr",":23676","-tls=false"]
