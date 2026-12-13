#!/bin/bash
# build-spk.sh <version> <arch x64|arm64> <server_binary>
set -euo pipefail
VERSION="${1:?version}"; ARCH="${2:?x64|arm64}"; BINARY="${3:?binary}"
cd "$(dirname "$0")"
case "$ARCH" in
  x64) DSM_ARCH="apollolake avoton braswell broadwell broadwellnk broadwellnkv2 broadwellntbap bromolow cedarview denverton dockerx64 epyc7002 geminilake grantley kvmx64 purley r1000 v1000 x86 x86_64";;
  arm64) DSM_ARCH="armada37xx armada7040 armada8080 rtd1296 rtd1619 rtd1619b";;
  *) echo "arch must be x64 or arm64"; exit 1;;
esac
WORK="$(mktemp -d)"; STAGE="$(mktemp -d)"; trap 'rm -rf "$WORK" "$STAGE"' EXIT
mkdir -p "$STAGE/bin" "$STAGE/ui/images" "$WORK/scripts" "$WORK/conf" "$WORK/WIZARD_UIFILES"
cp "$BINARY" "$STAGE/bin/bbcast-server"; chmod 755 "$STAGE/bin/bbcast-server"
cp -r ../webassets "$STAGE/webassets"
cp ui/config "$STAGE/ui/config"; cp ui/images/*.png "$STAGE/ui/images/"
(cd "$STAGE" && tar cpf - --sort=name --owner=root --group=root bin ui webassets | gzip -n > "$WORK/package.tgz")
CHECKSUM=$(md5sum "$WORK/package.tgz" | cut -d' ' -f1)
cat > "$WORK/INFO" <<INFO
package="bbcast"
version="${VERSION}"
description="BBcast 中心服务端：设备入网、实时画面/看屏/虚拟屏、内录音频、文件/相册/通讯录/短信/通话/定位管理，WebRTC+TURN 跨网中转。访问 https://<NAS-IP>:23676，安装向导设置证书目录与 TURN 公网地址，数据保存在套件 var 目录"
displayname="BBcast"
maintainer="BBcast"
maintainer_url="https://github.com/ccwy/BBcast_server"
distributor="BBcast"
distributor_url="https://github.com/ccwy/BBcast_server"
helpurl="https://github.com/ccwy/BBcast_server"
arch="${DSM_ARCH}"
os_min_ver="7.0-40000"
dsmappname="SYNO.SDS.BBcast.Application"
dsmuidir="ui"
checksum="${CHECKSUM}"
checkport="no"
INFO
cp scripts/* "$WORK/scripts/"; cp conf/* "$WORK/conf/"; cp WIZARD_UIFILES/* "$WORK/WIZARD_UIFILES/"
cp icons/PACKAGE_ICON.PNG icons/PACKAGE_ICON_256.PNG "$WORK/"
chmod 755 "$WORK/scripts/"* "$WORK/conf/"* "$WORK/WIZARD_UIFILES/"* "$WORK/INFO"
case "$ARCH" in x64) ARCH_NAME="x86-64";; arm64) ARCH_NAME="arm64";; esac
SPK="bbcast-server_dsm7_${ARCH_NAME}_${VERSION}.spk"
(cd "$WORK" && tar cpf "$OLDPWD/$SPK" --sort=name --owner=root --group=root package.tgz INFO scripts WIZARD_UIFILES conf PACKAGE_ICON.PNG PACKAGE_ICON_256.PNG)
echo "Done: synology/$SPK"
