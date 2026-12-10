#!/usr/bin/env bash
# BB Cast 客户端打包脚本：注入隧道域名 + CA 公钥（BuildConfig.SERVER_DOMAIN / SERVER_PUBKEY）并构建 Debug APK。
# 需要：JDK 17+、Android SDK（platforms;android-36、build-tools）、NDK 28.2、cmake（见 app/build.gradle.kts）。
# 设置 ANDROID_HOME / ANDROID_SDK_ROOT 后运行： ./build-apk.sh
# 可用环境变量覆盖： SERVER_DOMAIN、SERVER_PUBKEY
set -euo pipefail
cd "$(dirname "$0")"
DOMAIN="${SERVER_DOMAIN:-$(cat inject/server_domain.txt)}"
PUBKEY="${SERVER_PUBKEY:-$(cat inject/ca_pub.b64)}"
echo "注入域名: $DOMAIN"
echo "公钥: $( [ -n "$PUBKEY" ] && echo 已配置 || echo 空 )"
./gradlew --no-daemon assembleDebug \
  -Pbbcast.serverDomain="$DOMAIN" \
  -Pbbcast.serverPubKey="$PUBKEY" --stacktrace
mkdir -p out
find app/build/outputs/apk -name '*.apk' -exec cp {} out/ \;
echo "产物:"; ls -lh out/ 2>/dev/null || true
