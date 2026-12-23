#!/usr/bin/env bash
# omniarchive Debian/Ubuntu 部署腳本。
# 用法：以 root 於目標機執行；二進位需先以 make build-linux 構建。
set -euo pipefail

SERVICE_USER="omniarchive"
INSTALL_BIN="/usr/local/bin/omniarchive"
CONF_DIR="/etc/omniarchive"
DATA_DIR="/var/lib/omniarchive"
LOG_DIR="/var/log/omniarchive"
SRC_BIN="${1:-bin/omniarchive-linux-amd64}"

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
  sed -i "s|data_dir: /var/lib/omniarchive|data_dir: $DATA_DIR|" "$CONF_DIR/config.yaml"
  chown root:"$SERVICE_USER" "$CONF_DIR/config.yaml"
  chmod 640 "$CONF_DIR/config.yaml"
}

echo "── 憑證環境檔（若不存在則建立骨架）──"
if [[ ! -f "$CONF_DIR/env" ]]; then
  cat > "$CONF_DIR/env" <<'EOF'
# 敏感憑證（0600）。於 https://my.telegram.org/apps 申請：
OMNIARCHIVE_API_ID=
OMNIARCHIVE_API_HASH=
# OIDC SSO：client secret 可經此注入、config.yaml 或 Web「設定 → 帳戶安全」保存
# OMNIARCHIVE_OIDC_CLIENT_SECRET=
# 所有者信箱 fallback 預設（Web 保存值優先）與是否要求 email_verified
# OMNIARCHIVE_OWNER_EMAIL=
# OMNIARCHIVE_OIDC_REQUIRE_EMAIL_VERIFIED=true
# 網頁僅接受 OIDC SSO，首次設定於 Web（OOBE）完成；SSO 損壞時執行：
#   sudo -u omniarchive omniarchive admin emergency-login
EOF
  chown root:"$SERVICE_USER" "$CONF_DIR/env"
  chmod 600 "$CONF_DIR/env"
  echo "請編輯 $CONF_DIR/env 填入 Telegram API 憑證後重啟服務。"
fi

echo "── systemd ──"
cp deploy/omniarchive.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable omniarchive
# 硬化設定只在程序啟動時套用：沿用的舊程序仍受 MemoryDenyWriteExecute 限制，Chrome 無法啟動
if systemctl is-active --quiet omniarchive; then
  echo "注意：omniarchive 正在運行，請執行 systemctl restart omniarchive 套用新的 systemd 設定（MediaFire 的 Chrome 下載需要）。"
fi

echo "── 可選依賴模組檢查 ──"
echo "rclone / 7zz / aria2 / yt-dlp / Chrome 預設不隨安裝腳本自動安裝，皆可於啟動後在 Web「設定」頁一鍵安裝。"
command -v rclone >/dev/null || echo "  · rclone：未預裝（可於 Web「設定 → rclone 上傳」一鍵安裝）"
command -v 7zz >/dev/null || command -v 7z >/dev/null || echo "  · 7z：未預裝（可於 Web「設定 → 壓縮包解壓」一鍵安裝）"
command -v aria2-next >/dev/null || command -v aria2c >/dev/null || echo "  · Aria2 Next：未預裝（可於 Web「設定 → Aria2 Next」一鍵安裝並自動啟動）"
command -v yt-dlp >/dev/null || echo "  · yt-dlp：未預裝（可於 Web「設定 → yt-dlp」一鍵安裝）"

echo ""
echo "部署完成。後續步驟："
echo "  1. 編輯 /etc/omniarchive/env 填入 API 憑證"
echo "  2. sudo systemctl start omniarchive"
echo "  3. sudo -u $SERVICE_USER $INSTALL_BIN login   # 互動登入（SSH 終端）"
echo "  4. Web UI: http://127.0.0.1:8080（經 SSH 隧道或 TLS 反代訪問）"
echo "  5. 首次訪問會顯示首次設定頁（OOBE），填寫 owner_email 與 OIDC 設定"
echo "     SSO 損壞時執行 sudo -u $SERVICE_USER $INSTALL_BIN admin emergency-login 取得一次性應急連結"
echo ""
echo "資料目錄 $DATA_DIR 含敏感檔案（master.key、session.enc、資料庫），請定期備份："
echo "  sudo tar czf /root/omniarchive-backup.tgz -C /var/lib omniarchive"
