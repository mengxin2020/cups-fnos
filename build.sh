#!/bin/bash
# 构建飞牛 fnOS 的 .fpk 安装包（x86 与 arm 两个版本）
# 需要 Go 1.24+ 与 GNU tar/md5sum
set -euo pipefail
ROOT="$(cd "$(dirname "$0")" && pwd)"
GO="${GO:-go}"
OUT="$ROOT/dist"
TMP="$ROOT/.build"

command -v "$GO" >/dev/null || { echo "未找到 Go，请设置 GO 环境变量或安装 Go。"; exit 1; }
command -v md5sum >/dev/null || { echo "未找到 md5sum。"; exit 1; }

GO_VERSION_LINE="$("$GO" version 2>/dev/null || true)"
GO_MAJOR="$(printf '%s' "$GO_VERSION_LINE" | sed -nE 's/.*go([0-9]+)\.([0-9]+).*/\1/p')"
GO_MINOR="$(printf '%s' "$GO_VERSION_LINE" | sed -nE 's/.*go([0-9]+)\.([0-9]+).*/\2/p')"
if [ -z "$GO_MAJOR" ] || [ -z "$GO_MINOR" ] ||
   [ "$GO_MAJOR" -lt 1 ] || { [ "$GO_MAJOR" -eq 1 ] && [ "$GO_MINOR" -lt 24 ]; }; then
  echo "Go 版本过低：${GO_VERSION_LINE:-未知}；需要 Go 1.24 或更高版本。"
  exit 1
fi

rm -rf "$OUT" "$TMP"
mkdir -p "$OUT" "$TMP"

build_one() {
  local arch="$1" goarch="$2"
  echo "==> 编译 $arch 版本 (GOARCH=$goarch)"
  (cd "$ROOT/src" && GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 GOTOOLCHAIN=local \
    "$GO" build -trimpath -ldflags="-s -w" -o "$TMP/cups-print-$arch" .)

  local stage="$TMP/stage-$arch"
  mkdir -p "$stage"
  cp -R "$ROOT/app" "$stage/app"
  cp -R "$ROOT/cmd" "$stage/cmd"
  cp -R "$ROOT/config" "$stage/config"
  cp -R "$ROOT/wizard" "$stage/wizard"
  cp "$ROOT/manifest" "$stage/manifest"
  cp "$ROOT/ICON.PNG" "$ROOT/ICON_256.PNG" "$stage/"
  cp "$TMP/cups-print-$arch" "$stage/app/bin/cups-print"
  chmod +x "$stage/app/bin/driver-helper"
  rm -f "$stage/app/bin/cups-print-x86" "$stage/app/bin/cups-print-arm"
  for f in "$stage"/cmd/*; do chmod +x "$f"; done

  echo "==> 打包 $arch 的 app.tgz"
  # app.tgz 解压后应直接落到 target 根目录，不能带一层 app/ 前缀
  (cd "$stage/app" && tar --owner=0 --group=0 --mtime='UTC 2020-01-01' -czf "$stage/app.tgz" bin ui)
  local sum
  sum=$(md5sum "$stage/app.tgz" | awk '{print $1}')
  sed "s/^platform=.*/platform=$arch/" "$ROOT/manifest" > "$stage/manifest"
  printf 'checksum=%s\n' "$sum" >> "$stage/manifest"

  echo "==> 生成 $arch 的 FPK"
  (cd "$stage" && tar --owner=0 --group=0 --mtime='UTC 2020-01-01' \
    -czf "$OUT/cups-print-$arch.fpk" manifest app.tgz cmd config wizard ICON.PNG ICON_256.PNG)
  sha256sum "$OUT/cups-print-$arch.fpk" | awk '{print $1"  "$2}'
}

build_one x86 amd64
build_one arm arm64

echo "完成："
ls -lh "$OUT"/*.fpk
