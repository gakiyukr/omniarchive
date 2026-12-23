package agent

import (
	"fmt"
	"strings"
)

// RenderInstallScript 產出供 Debian / Ubuntu（amd64 / arm64）一鍵安裝並啟動子節點的 Bash 腳本。
// 腳本會自動：
//  1. 偵測架構並從 GitHub Releases 下載裸二進位（驗證 GitHub 原生 SHA-256 Digest）；
//  2. 檢查並盡力安裝 rclone、p7zip-full 與 xvfb（支援有頭 Chrome）；
//  3. 建立低權限系統帳號 omniarchive-agent 與 /opt/tg-agent/{bin,data,files}；
//  4. 以一次性註冊權杖呼叫 `omniarchive agent enroll` 寫入 0600 設定檔；
//  5. 建立並啟用 systemd 服務 omniarchive-agent.service（含 AF_NETLINK、開箱支援 Chrome）。
func RenderInstallScript(masterURL, enrollToken, repo, versionTag string, allowInsecureHTTP bool) string {
	masterURL = strings.TrimRight(strings.TrimSpace(masterURL), "/")
	enrollToken = strings.TrimSpace(enrollToken)
	if strings.TrimSpace(repo) == "" {
		repo = "gakiyukr/telegram-archive"
	}
	insecureFlag := ""
	if allowInsecureHTTP {
		insecureFlag = " --allow-insecure-http"
	}

	// 以單引號安全包裝動態值，避免任何殼層變數展開或命令注入。
	qMaster := shellSingleQuote(masterURL)
	qToken := shellSingleQuote(enrollToken)
	qRepo := shellSingleQuote(repo)
	qTag := shellSingleQuote(strings.TrimSpace(versionTag))

	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "錯誤：請以 root 或 sudo 權限執行安裝腳本。" >&2
  exit 1
fi

MASTER_URL=%s
ENROLL_TOKEN=%s
GITHUB_REPO=%s
PREFERRED_TAG=%s
INSTALL_DIR="/opt/tg-agent"
SERVICE_USER="omniarchive-agent"
SERVICE_NAME="omniarchive-agent"

echo "==> [1/6] 偵測系統架構..."
ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  x86_64|amd64)   ARCH="amd64" ;;
  aarch64|arm64)  ARCH="arm64" ;;
  *)
    echo "錯誤：不支援的 CPU 架構：$ARCH_RAW（僅支援 amd64 / arm64）" >&2
    exit 1
    ;;
esac
ASSET_NAME="omniarchive-linux-${ARCH}"
echo "    偵測到架構：linux/${ARCH}（目標產物：${ASSET_NAME}）"

echo "==> [2/6] 檢查最基礎網路工具（ca-certificates / curl；rclone、7z、aria2、Chrome 預設不安裝，按需啟用）..."
if command -v apt-get >/dev/null 2>&1; then
  if ! command -v curl >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq || true
    apt-get install -y -qq ca-certificates curl >/dev/null 2>&1 || true
  fi
fi

echo "==> [3/6] 查詢 GitHub Releases 並下載裸二進位..."
API_URL="https://api.github.com/repos/${GITHUB_REPO}/releases/latest"
if [ -n "$PREFERRED_TAG" ] && [ "$PREFERRED_TAG" != "dev" ]; then
  if curl -fsSL "https://api.github.com/repos/${GITHUB_REPO}/releases/tags/${PREFERRED_TAG}" >/dev/null 2>&1; then
    API_URL="https://api.github.com/repos/${GITHUB_REPO}/releases/tags/${PREFERRED_TAG}"
  fi
fi

REL_JSON="$(curl -fsSL "$API_URL")"
DOWNLOAD_URL="$(echo "$REL_JSON" | grep -oE '"browser_download_url":[[:space:]]*"[^"]*/'"${ASSET_NAME}"'"' | head -n1 | sed -E 's/.*"([^"]+)"$/\1/')"
EXPECTED_SHA="$(echo "$REL_JSON" | awk -v asset="\"name\": \"${ASSET_NAME}\"" '
  $0 ~ asset { found=1 }
  found && /"digest":/ {
    gsub(/.*"sha256:/, "")
    gsub(/".*/, "")
    print
    exit
  }
')"

if [ -z "$DOWNLOAD_URL" ]; then
  echo "錯誤：無法從 GitHub Releases 解析 ${ASSET_NAME} 下載網址。" >&2
  exit 1
fi

echo "==> [4/6] 建立系統帳號與目錄 ${INSTALL_DIR}..."
if ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$INSTALL_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi
mkdir -p "${INSTALL_DIR}/bin" "${INSTALL_DIR}/data" "${INSTALL_DIR}/files"

TMP_BIN="${INSTALL_DIR}/bin/omniarchive.new.$$"
curl -fL --retry 3 -o "$TMP_BIN" "$DOWNLOAD_URL"
if [ -z "$EXPECTED_SHA" ]; then
  rm -f "$TMP_BIN"
  echo "錯誤：GitHub Releases 回應缺少 SHA-256 Digest，為確保安全已中止安裝。" >&2
  exit 1
fi
ACTUAL_SHA="$(sha256sum "$TMP_BIN" | awk '{print $1}')"
if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
  rm -f "$TMP_BIN"
  echo "錯誤：SHA-256 校驗不符（預期 ${EXPECTED_SHA}，實際 ${ACTUAL_SHA}）" >&2
  exit 1
fi
echo "    SHA-256 校驗通過：${ACTUAL_SHA}"
chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "${INSTALL_DIR}/bin/omniarchive"
chown -R "${SERVICE_USER}:${SERVICE_USER}" "$INSTALL_DIR"

echo "==> [5/6] 向中控註冊子節點並寫入憑證設定..."
# util-linux 的 su 會吃掉 '--'，並把 -c 之後的第一個參數當成 shell 的 $0；
# 因此以 $0 承接執行檔路徑、其餘參數依序為 $1..$5，避免整體錯位。
su -s /bin/bash "$SERVICE_USER" -c 'exec "$0" agent enroll --master "$1" --token "$2" --config "$3" --data-dir "$4" --files-dir "$5"%s' \
  "${INSTALL_DIR}/bin/omniarchive" "$MASTER_URL" "$ENROLL_TOKEN" "${INSTALL_DIR}/agent.yaml" "${INSTALL_DIR}/data" "${INSTALL_DIR}/files"

echo "==> [6/6] 配置並啟動 systemd 服務 ${SERVICE_NAME}..."
cat > "/etc/systemd/system/${SERVICE_NAME}.service" <<EOF
[Unit]
Description=omniarchive Distributed Worker Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_USER}
WorkingDirectory=${INSTALL_DIR}
ExecStart=${INSTALL_DIR}/bin/omniarchive agent run --config ${INSTALL_DIR}/agent.yaml
Restart=on-failure
RestartSec=5
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=${INSTALL_DIR}
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now "${SERVICE_NAME}.service"
sleep 2
systemctl is-active "${SERVICE_NAME}.service"
echo ""
echo "✅ omniarchive 子節點已成功安裝並上線！請回到中控 Web「節點管理」頁面檢視狀態。"
`, qMaster, qToken, qRepo, qTag, insecureFlag)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
