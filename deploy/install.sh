#!/usr/bin/env bash
# tg-archive Debian/Ubuntu 部署腳本。
# 用法：以 root 於目標機執行；二進位需先以 make build-linux 構建。
set -euo pipefail

SERVICE_USER="tg-archive"
INSTALL_BIN="/usr/local/bin/tg-archive"
CONF_DIR="/etc/tg-archive"
DATA_DIR="/var/lib/tg-archive"
LOG_DIR="/var/log/tg-archive"
SRC_BIN="${1:-bin/tg-archive-linux-amd64}"

if [[ ! -f "$SRC_BIN" ]]; then
  echo "錯誤：找不到二進位 $SRC_BIN（先執行 make build-linux）" >&2
  exit 1
fi
if [[ $EUID -ne 0 ]]; then
  echo "錯誤：請以 root 執行" >&2
  exit 1
fi

echo "── 建立服務帳號與目錄 ──"
id -u "$SERVICE_USER" &>/dev/null || useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
mkdir -p "$CONF_DIR" "$DATA_DIR" "$LOG_DIR"
chown -R "$SERVICE_USER:$SERVICE_USER" "$DATA_DIR" "$LOG_DIR"
chown root:"$SERVICE_USER" "$CONF_DIR"
chmod 750 "$DATA_DIR" "$LOG_DIR" "$CONF_DIR"

echo "── 安裝二進位與配置 ──"
install -m 0755 "$SRC_BIN" "$INSTALL_BIN"
[[ -f "$CONF_DIR/config.yaml" ]] || {
  "$INSTALL_BIN" config example > "$CONF_DIR/config.yaml"
  sed -i "s|data_dir: /var/lib/tg-archive|data_dir: $DATA_DIR|" "$CONF_DIR/config.yaml"
  chown root:"$SERVICE_USER" "$CONF_DIR/config.yaml"
  chmod 640 "$CONF_DIR/config.yaml"
}

echo "── 憑證環境檔（若不存在則建立骨架）──"
if [[ ! -f "$CONF_DIR/env" ]]; then
  cat > "$CONF_DIR/env" <<'EOF'
# 敏感憑證（0600）。於 https://my.telegram.org/apps 申請：
TG_ARCHIVE_API_ID=
TG_ARCHIVE_API_HASH=
# Web 管理員密碼（留空則首次啟動自動生成至 /var/lib/tg-archive/admin_password.txt）
TG_ARCHIVE_ADMIN_PASSWORD=
EOF
  chown root:"$SERVICE_USER" "$CONF_DIR/env"
  chmod 600 "$CONF_DIR/env"
  echo "請編輯 $CONF_DIR/env 填入 Telegram API 憑證後重啟服務。"
fi

echo "── systemd ──"
cp deploy/tg-archive.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable tg-archive
# 硬化設定只在程序啟動時套用：沿用的舊程序仍受 MemoryDenyWriteExecute 限制，Chrome 無法啟動
if systemctl is-active --quiet tg-archive; then
  echo "注意：tg-archive 正在運行，請執行 systemctl restart tg-archive 套用新的 systemd 設定（MediaFire 的 Chrome 下載需要）。"
fi

echo "── 依賴檢查 ──"
command -v rclone >/dev/null || echo "提示：未安裝 rclone（上傳功能需要；apt install rclone）"
command -v 7zz >/dev/null || echo "提示：未安裝 7zz（解壓功能需要；apt install 7zip 或官方靜態二進位）"
# MediaFire 的預設下載引擎以無頭 Chrome 通過 Cloudflare 驗證；候選清單與執行期的自動偵測一致
# （含 snap 等不在服務預設 PATH 中的絕對路徑）
CHROME_BIN=""
for c in headless_shell headless-shell chromium chromium-browser google-chrome google-chrome-stable \
         google-chrome-beta /usr/bin/google-chrome /usr/local/bin/chrome /snap/bin/chromium chrome; do
  if command -v "$c" >/dev/null; then
    CHROME_BIN="$c"
    break
  fi
done
if [[ -z "$CHROME_BIN" ]]; then
  echo "提示：未安裝 Chrome／Chromium（MediaFire 下載預設需要；apt install chromium，"
  echo "      或安裝後於 Web「設定 → MediaFire」指定執行檔路徑，或將下載引擎改為 http）"
fi
# 有頭模式的虛擬顯示：未安裝 Xvfb 時 MediaFire 會退回無頭模式（通過率較差）
if ! command -v Xvfb >/dev/null; then
  echo "提示：未安裝 Xvfb（MediaFire 有頭模式需要；apt install xvfb，或於「設定 → MediaFire」勾選無頭模式）"
fi

echo ""
echo "部署完成。後續步驟："
echo "  1. 編輯 /etc/tg-archive/env 填入 API 憑證"
echo "  2. sudo systemctl start tg-archive"
echo "  3. sudo -u $SERVICE_USER $INSTALL_BIN login   # 互動登入（SSH 終端）"
echo "  4. Web UI: http://127.0.0.1:8080（經 SSH 隧道或 TLS 反代訪問）"
echo ""
echo "資料目錄 $DATA_DIR 含敏感檔案（master.key、session.enc、資料庫），請定期備份："
echo "  sudo tar czf /root/tg-archive-backup.tgz -C /var/lib tg-archive"
