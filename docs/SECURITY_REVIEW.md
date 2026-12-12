# 安全审查记录（2026-12）

审查范围：`internal/httpserver`、`internal/agent`、`internal/auth`、`internal/media`、`internal/store`、`webassets/js`、Android 客户端清单与设备命令入口。

目标：检查未登录/登录后的接口探测、XSS、注入、设备入网、文件与媒体上传、WebSocket 鉴权、Android 本地数据保护。以下结论来自代码审计、`go vet ./...`、`go test ./...` 和浏览器/HTTP 回归，不等同于第三方渗透测试。

## 已修复

| 严重度 | 问题 | 修复 |
| --- | --- | --- |
| 高 | 已吊销设备可重新调用 `/api/enroll` 把 `Revoked` 改回 `false`，自己“复活” | 入网遇到已吊销公钥直接返回 403，不再重置吊销状态 |
| 高 | 未登录媒体上传在验签前就把请求体写入临时文件，且没有总量限制，可被伪造请求写满磁盘 | 单文件上限 2GB；同时最多 3 个整文件上传；超限返回 413/429；验签前先检查 `Content-Length` |
| 高 | 设备媒体分片上传可无限累计，临时上传表也可无限增长 | 单条轨迹媒体总量上限 2GB；同时最多 64 个分片任务；复用 upload id 时清理旧临时文件 |
| 高 | `/agent` 在鉴权前不限制帧大小，未登录连接可发超大 JSON 打满内存 | 升级后先限制 64KB，鉴权成功后才放宽到 16MB；challenge 随机数生成失败直接断开 |
| 中 | 浏览器 WebSocket 没有帧上限，登录会话可用超大帧打满内存 | `/ws` 限制 1MB |
| 中 | `/api/login`、`/api/setup`、`/api/enroll` 无请求体上限，入网字段长度无限制 | 登录/初始化 16KB、入网 64KB；设备名/型号按字符截断到 64 |
| 中 | 超长口令会拖慢 PBKDF2，可被用来做 CPU 消耗 | 用户名/当前密码/新密码分别限制 128/256/256 字节 |
| 中 | 设备入网无数量兜底，自动化脚本可无限注册设备 | 按产品要求取消 500 台上限；保留 64KB 请求体与字段长度限制 |
| 中 | CSP 允许 `'unsafe-inline' 'unsafe-eval' https:` 脚本，XSS 防线偏弱 | 收紧为 `script-src 'self' blob:`，仅放行高德/百度地图 SDK 的公开域名；页面无内联脚本/内联事件 |
| 中 | Android 允许系统备份，设备长期私钥和入网信息可能被备份带出 | `android:allowBackup="false"`、`fullBackupContent="false"` |
| 低 | 设备状态接口单独写响应，未明确禁止缓存 | 补 `Cache-Control: no-store`（其余 JSON 接口已统一 no-store） |

## 审计后未发现可利用问题

- **SQL 注入**：`internal/store`、`internal/media` 的查询均使用 `?` 占位符；动态表名只来自代码内固定清单（`schema.go`）。
- **XSS**：设备名、应用名、短信、联系人、文件、轨迹名称等均通过 `esc()` 或 `textContent` 输出；页面没有内联 `<script>`、`onclick=` 或 `javascript:`；CSP 收紧后仍能正常加载各页面。
- **路径穿越**：媒体落盘路径由服务端生成 ID/净化后的文件名决定，`pathFor` 有 `filepath.Rel` 越界校验；文件管理操作由 Android `File` API 在设备端执行，不接受服务端文件路径。
- **命令注入**：应用包名在 `Keys.safePackage`/`appClose` 用 `[A-Za-z0-9_.]+` 校验；文本输入对单引号做 shell 转义；虚拟屏端口只绑定 `127.0.0.1` 且带随机 token 握手。
- **跨租户访问**：设备重命名、删除、诊断、推送、选择设备等入口均校验 `TenantID`；中继按当前会话设备取 ID。
- **CSRF**：会话 Cookie 为 `HttpOnly + SameSite=Lax`，所有写接口要求 JSON 请求体，未配置 CORS；跨站表单无法直接构造这些 JSON 请求。
- **越权探测**：除登录、初始化、设备入网、设备媒体上传、`/agent`、`/dl` 外，`/api/*` 和 `/ws` 全部经过 `withAuth`。

## 仍存在的风险与部署建议

1. **设备入网仍是“直接入网”模型**：任何能访问服务端的人都可以注册一台新设备，且当前不设设备数量上限。公网部署建议在反向代理层限制 `/api/enroll` 来源并做速率限制，或后续启用一次性入网码。
2. **登录限流信任 `X-Forwarded-For`/`X-Real-IP`**：如果服务端端口可直接访问，攻击者可伪造来源 IP 绕过限流。部署时必须由 Nginx/Caddy 覆盖这两个头，并禁止绕过反代直连；否则应改为只信任 `RemoteAddr`。
3. **客户端没有证书 pinning**：当前依赖公共 CA 的域名证书 + 服务端对 nonce 的应用层签名。应用层签名不等同于 TLS 通道绑定，能控制 DNS/证书链的攻击者仍可做中继。高安全场景建议增加证书 SPKI pin 或把服务端签名与 TLS exporter 绑定。
4. **设备私钥保存在应用私有目录**：已关闭系统备份，但 root 设备仍可读取。若目标设备可控，建议迁移到 Android Keystore（需兼容 API 29+ 的 Ed25519 支持）。
5. **媒体上传已加内存租约门禁**：服务端只在命令下发时创建任务/租约，上传接口先验租约再读 body；签名已覆盖 `taskId/uploadId/action/offset/append/finish` 与 body 摘要，篡改 offset、finish 或 uploadId 会验签失败。仍有一项低风险残留：`name/kind/ext/source` 这些展示/归类参数尚未纳入签名，但 `Media.Save` 会做路径与类型收敛，影响限于同一设备自己的媒体元数据。

## 回归验证

- `go vet ./...`：通过。
- `go test ./...`：全部通过。
- `go build ./cmd/bbcast-server`：通过。
- 浏览器登录后访问 `/`、`/location`、`/devices`、`/apps`、`/install`、`/files`、`/recordings`：页面正常加载；OSM 使用本地 Leaflet 正常，高德/百度在无真实 Key 时只报 Key 无效，未出现 CSP 拦截。
- `/api/login` 200KB 请求体返回 422；`/api/enroll` 100KB 请求体返回 422；正常入网返回 deviceId。
- 响应头确认 `script-src 'self' blob:` 加高德/百度地图域名白名单，并含 `X-Frame-Options: DENY`、`nosniff`、`Referrer-Policy`、`Permissions-Policy`；HTTPS 额外下发 `upgrade-insecure-requests`。
