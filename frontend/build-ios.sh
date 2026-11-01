#!/usr/bin/env bash
#
# 在 macOS + Xcode 上建置 iOS 版。
#
# 用法：
#   ./build-ios.sh                  # Debug，模擬器
#   ./build-ios.sh release          # Release，模擬器（不簽章）
#   ./build-ios.sh debug device     # Debug，實機（需在 Xcode 設定 Team）
#   ./build-ios.sh release device   # Release，實機
#
# 環境變數：
#   CAPACITOR_SERVER_URL  遠端站台（預設 https://forum.isme.ccwu.cc）
#   IOS_TEAM_ID           Apple Developer Team ID；設定後會傳給 xcodebuild
#
# Windows 只能執行 `npx cap sync ios` 驗證設定，無法編譯或簽章。

set -euo pipefail

VARIANT="${1:-debug}"
TARGET="${2:-simulator}"

if [[ "$VARIANT" != "debug" && "$VARIANT" != "release" ]]; then
  echo "用法: $0 [debug|release] [simulator|device]" >&2
  exit 2
fi
if [[ "$TARGET" != "simulator" && "$TARGET" != "device" ]]; then
  echo "用法: $0 [debug|release] [simulator|device]" >&2
  exit 2
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "iOS 只能在 macOS 上編譯；請在 Mac 上執行這支腳本。" >&2
  exit 1
fi
if ! command -v xcodebuild >/dev/null 2>&1; then
  echo "找不到 xcodebuild；請先安裝 Xcode 並執行 xcode-select --install。" >&2
  exit 1
fi

export CAPACITOR_SERVER_URL="${CAPACITOR_SERVER_URL:-https://forum.isme.ccwu.cc}"

cd "$ROOT"
npm run build:ios
npx cap sync ios

CONFIG="Debug"
SDK="iphonesimulator"
if [[ "$VARIANT" == "release" ]]; then
  CONFIG="Release"
fi
if [[ "$TARGET" == "device" ]]; then
  SDK="iphoneos"
fi

BUILD_ARGS=(
  -project App.xcodeproj
  -target App
  -configuration "$CONFIG"
  -sdk "$SDK"
  -allowProvisioningUpdates
)
if [[ -n "${IOS_TEAM_ID:-}" ]]; then
  BUILD_ARGS+=("DEVELOPMENT_TEAM=$IOS_TEAM_ID")
fi
BUILD_ARGS+=(build)

cd ios/App
xcodebuild "${BUILD_ARGS[@]}"
