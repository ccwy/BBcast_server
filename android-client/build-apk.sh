#!/usr/bin/env bash
# BB Cast 客户端打包脚本：注入服务端域名 + 服务端证书公钥，并构建单个 universal Release APK。
# 需要：JDK 17+、Android SDK（platforms;android-36、build-tools）；已无 C/C++ 代码，不需要 NDK/cmake。
# 设置 ANDROID_HOME / ANDROID_SDK_ROOT 后运行： ./build-apk.sh
# 可用环境变量覆盖：SERVER_DOMAIN（服务端地址）、SERVER_PUBKEY（证书下载 URL，或直接给 base64/PEM 内容）
set -euo pipefail
cd "$(dirname "$0")"
DOMAIN="${SERVER_DOMAIN:-$(cat inject/server_domain.txt)}"
PUBKEY="${SERVER_PUBKEY:-}"

ARGS=(-Pbbcast.serverDomain="$DOMAIN")

case "$PUBKEY" in
  http://*|https://*)
    # 与 GitHub Actions 保持一致：下载证书打包进 assets/server_pubkey.crt
    mkdir -p app/src/main/assets
    echo "下载证书: $PUBKEY"
    curl -fsSL --retry 3 --max-time 60 "$PUBKEY" -o app/src/main/assets/server_pubkey.crt
    echo "证书大小: $(wc -c < app/src/main/assets/server_pubkey.crt) 字节"
    ;;
  "")
    # 未提供时回退到 inject/ca_pub.b64（历史方式：base64 证书直接注入 BuildConfig）
    if [ -f inject/ca_pub.b64 ]; then
      PUBKEY="$(cat inject/ca_pub.b64)"
      ARGS+=(-Pbbcast.serverPubKey="$PUBKEY")
    fi
    ;;
  *)
    ARGS+=(-Pbbcast.serverPubKey="$PUBKEY")
    ;;
esac

echo "注入域名: $DOMAIN"
echo "证书: $( [ -n "${PUBKEY:-}" ] || [ -f app/src/main/assets/server_pubkey.crt ] && echo 已配置 || echo 空 )"

# FLAVOR=full(默认，保留 WebRTC) / wsonly(仅 WS 中继，安装包更小)
case "${FLAVOR:-full}" in
  wsonly) GRADLE_TASK="assembleWsonlyRelease" ;;
  *)      GRADLE_TASK="assembleFullRelease" ;;
esac
echo "构建变体: ${GRADLE_TASK}"
./gradlew --no-daemon "${GRADLE_TASK}" "${ARGS[@]}" --stacktrace
mkdir -p out
find app/build/outputs/apk -name '*.apk' -exec cp {} out/ \;
echo "产物:"; ls -lh out/ 2>/dev/null || true