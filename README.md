# OmniArchive

自託管多來源媒體歸檔系統（Telegram、Telegraph、MediaFire、yt-dlp、HTTP 直鏈、Aria2 等），以 Go 實現（Telegram 走 MTProto，非 Bot API），運行於 Linux VPS（Debian 12/13、Ubuntu Server），提供 SSH CLI 管理與 Web UI（`go:embed` 單二進位交付）。

**定位**：具備任務管理、斷點恢復、壓縮包解密解壓及雲端上傳能力的歸檔系統——不是 Telegram 客戶端，也不是單純的下載腳本。

> 本專案前身為 **telegram-archive / tg-archive**，自 v0.10.0 起更名為 **OmniArchive**。舊環境變數前綴 `TG_ARCHIVE_*`、舊設定路徑 `/etc/tg-archive`、舊資料庫檔名 `tg-archive.db` 均保留相容 fallback；完整對照與遷移步驟見文末「從 telegram-archive / tg-archive 改名」。

## 核心能力

| 能力 | 說明 |
|---|---|
| 媒體下載 | gotd/td 併發分塊下載（含 `eofAwareClient` 防 `OFFSET_INVALID`、動態分塊執行緒與全域 RPC 限流）；`.part` 斷點續傳；`media_key`（Document/Photo ID）身份去重 + SHA-256 內容去重雙保險；支援 **Helper Bots + 中轉頻道**單檔多路分塊加速（遇禁轉頻道自動回退） |
| 流式直傳 | 支援 `stream=true` 單檔邊下邊傳（`rclone rcat`），零磁碟落地，不佔本機空間 |
| 元資料歸檔 | 可選自動輸出 `.meta.json` Sidecar（含來源訊息、原帖連結、`#hashtag` 標籤與雜湊），並與媒體檔一併上傳至 Rclone，Web 詳情頁可直接檢視 |
| 檔名模板與衝突策略 | 自訂檔名模板（`{date}`/`{time}`/`{msg_id}`/`{name}`/`{ext}`/`{caption}`）與三種衝突策略（`rename` / `overwrite` / `skip`） |
| 連結下載 | 貼 `t.me/...` 連結即解析（公開 username 經 resolveUsername、私有 `c/<id>` 直查）；解析後由使用者**手動勾選**下載範圍：訊息媒體 / 評論區 / 訊息＋評論區（**單一任務**混合兩個 peer，產物落同一資料夾） / 壓縮文件（下載後解壓），程式不自行判斷；**轉發消息**顯示 fwd 溯源並可**反查原消息與原帖評論區**（原頻道可達時）；**相冊組**自動探測整組消息 ID 支援下載整組 |
| 外部下載源 | 內建 **yt-dlp**（含安全旗標黑名單與多代理自動輪換）、**安全 HTTP 直鏈**（SSRF 防護 + `.part` Range 續傳）與 **Aria2 JSON-RPC**（支援磁力連結與直鏈），並無縫銜接解壓與 Rclone 上傳 |
| 頻道歷史下載 | 從頻道**最新一則往舊掃描**，收集圖片與視頻（含 GIF／圓形影片），直到指定日期、指定訊息 ID 或頻道最早一則，再建立下載任務；終點必須明確指定（防誤觸全量），收集上限預設 10000；CLI `channel download` 與 Web「新增任務 → 頻道歷史」皆可，Web 端為背景掃描＋進度輪詢 |
| MediaFire 下載 | 貼 `mediafire.com` 單檔／資料夾連結（或 `download*.mediafire.com` 直鏈）即展開並下載；**遇 Cloudflare 人機驗證時以 Chrome 自動通過，Turnstile 核取方塊自動點擊**（chromedp，純 Go，有頭模式走 Xvfb），可由 Chrome 直接下載，或取直鏈＋Cookie／UA 後交 HTTP 續傳（被拒自動回退）；沿用外部代理清單與任務級代理模式，代理帳密經 CDP 回覆、不進命令列 |
| JS 解析器插件 | 內建純 Go 沙盒（`goja`，零 CGO），相容 ABI v1（`registerParser` / `ghttp` / `console`），15 秒執行逾時保護，內建 FxTwitter 範例，支援 Web 即時試跑與一鍵建任務 |
| Telegraph 圖片 | 貼 `telegra.ph/<頁面>` 連結，經官方 `api.telegra.ph/getPage` 解析頁面並下載**全部圖片**（jpg/png/gif/webp）；不需 Telegram 帳號，`.part` 續傳 + SHA-256 去重，可選下載後上傳 |
| 目標資料夾 | `config.dest_name` 將產物落入 `files/<名稱>/`；去重命中時複製既有檔案而非重新下載，確保檔案確實落在指定資料夾 |
| 壓縮包處理 | Magic Bytes 實際格式判定（ZIP/7Z/RAR5）；7zz 解壓；密碼庫（AES-GCM 落庫）；Zip Slip / Zip Bomb 兩層防護；保守失敗分類 |
| 雲端上傳與跨雲互傳 | rclone 雙模式（`user_config` / `isolated`）；Web 端內建**可視化 rclone 配置編輯器**、**遠端目錄瀏覽器**（`rclone lsjson`）與**跨 Remote 互傳**（`rclone copy` + 正則過濾）；NDJSON 結構化進度；內建 hash 校驗；上傳併發 1–16 |
| 自動分類規則引擎 | 支援 `filename_regex`、`message_regex`、`is_album`（含 `NEW-FOR-ALBUM` 相冊獨立子目錄）依優先級路由至指定 Rclone Remote／路徑，並支援一鍵匯入 5 大預設分類 |
| Telegram Bot 遙控 | 官方 Bot API 長輪詢入口（不干擾 UserBot MTProto）：管理員白名單、「轉發即歸檔」、傳連結彈出內聯按鈕、指令（`/status` `/tasks` `/rules` `/watch` `/transfer`）與任務終態主動推播 |
| 生命週期通知 | 支援 HTTP Webhook（HMAC-SHA256 簽章）與本機 Exec Hook，於任務完成／失敗／暫停／監聽觸發時異步派發 |
| 純上傳任務 | 對已完成 / 失敗任務的全部產物另建 upload 型任務，Claim 直接進 UPLOADING（**絕不重新下載**）；**預設保留本地產物**（`keep_local=true`），用於補傳或更換目標 |
| 本地檔案管理 | 列出本地產物與上傳狀態；**資料夾優先視圖**（先看資料夾、點入展開檔案清單）支援整資料夾補上傳與逐項刪除；解壓產物與失敗任務的孤兒檔案自動登記入庫；預設僅清理「已上傳成功」的檔案，亦可由使用者經**額外二次確認**強制刪除未上傳檔案。路徑白名單（含父目錄符號連結防逃逸）+ 進行中任務引用保護 + 預覽（dry-run）+ 顯式確認，程式絕不自動清理；清理後自動修剪空的上層目錄 |
| 頻道監聽 | 依自訂頻率輪詢追蹤指定頻道（支援 `@username`、`https://t.me/...`、`channel:<id>`），支援**正文正則過濾**（`message_regex`）與可選**即時 MTProto 推送模式**（5 秒防抖 + 定時輪詢雙保險），以水位線游標增量掃描並自動套用分類規則 |
| 分散式子節點 | 其他 VPS 可作為 Worker Agent 加入集群：中控（Web「子節點集群」頁）發一次性註冊權杖，子節點 `agent enroll` 後以 `agent run` 常駐，**無需開放任何公網埠**，主動經 HTTPS 領取**最小權限工單**（僅含該任務所需的 peers / 帳號 session / rclone 片段 / 密碼明文候選，不傳 master.key 與整庫）在本機完成下載／解壓／上傳並回報進度；支援節點標籤、任務級路由（auto / local / pin / tag）、租約逾時回收、draining 排空與遠端維運（一鍵升級、安裝 Chrome）；**本地解壓／上傳與補上傳任務的檔案位於中控磁碟，一律不派發遠端** |
| 可選依賴一鍵安裝 | rclone、7z、yt-dlp、Aria2 Next、Chrome（for Testing）皆可不預裝：Web「設定」頁各分區提供**下載安裝到資料目錄**的一鍵模組（含安裝進度、可取消、可移除），並自動寫入對應設定；Aria2 Next 可由程序**代管 RPC daemon**（自動啟動 / 停止） |
| 本地解壓／上傳任務 | 「本地檔案」頁對已登記的產物直接建立 `local_process` 任務：本地解壓（手動密碼 / 密碼庫 / 一鍵存回密碼庫、可選解壓後刪壓縮包）與補上傳，免下載、免 Telegram 憑證 |
| 統一錯誤碼 | 錯誤以 `TGA-<分類>-<編號>` 定義碼貫穿 API、資料庫與通知（含可重試性、續傳建議動作等元資料）；Web 任務詳情以錯誤碼徽章呈現，「系統」頁可查全部錯誤碼說明 |
| 線上自我更新 | Web「系統」頁一鍵檢查 GitHub Releases 最新版本，強制校驗 GitHub 原生 SHA-256 Digest 後原子替換二進位並優雅重啟；亦提供一鍵重啟服務（套用 `limits.*`／`extract.*` 等啟動引導項） |
| 任務系統 | SQLite 狀態機；階段獨立恢復（**上傳失敗絕不重新下載**）；任務指紋防重複；Pause/Cancel 即時中斷在途 Worker；跨磁碟原子搬移回退；磁碟空間不足暫停（非失敗）；Scheduler daemon |
| 多賬號分流 | 賬號卡片化管理（每卡獨立加密 session、可單獨 API 憑證、獨立 `account_chats` access_hash 映射）；下載任務在啟用賬號間**逐任務輪詢**，攤平單賬號 API 調用量避免封號；手機號 / QR / tdata（支援多賬號 tdata 一次匯入）皆建新卡 |
| Web UI | HttpOnly Cookie + CSRF + 登入限流；**純 OIDC SSO（Authorization Code + PKCE + nonce、owner_email 與 owner_sub 鎖定、email_verified 驗證）**，無本地密碼入口，SSO 損壞時以 CLI 一次性應急連結登入；手機號 / QR 掃碼 / tdata 匯入三種登入；淺 / 深主題；模態彈窗式任務操作；運行總覽 / Telegram / 頻道監聽 / 任務 / 壓縮包與密碼 / 遠端儲存 / 自動化與插件 / 本地檔案 / 子節點集群 / 設定 / 系統 / 日誌 共 12 頁（按頁懶載入切分） |

## 快速開始

### 1. 編譯

```bash
# 一鍵（前端 + 後端，適合全新 clone）
make build

# 本機（開發；僅後端邏輯時可直接使用）
go build -o bin/omniarchive ./cmd/omniarchive

# Linux VPS（CGO_ENABLED=0 交叉編譯，純 Go 無依賴）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o bin/omniarchive-linux-amd64 ./cmd/omniarchive
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o bin/omniarchive-linux-arm64 ./cmd/omniarchive

# 前端構建（Web UI；需 Node 18+；產物經 go:embed 打入二進位）
cd web && npm ci && npm run build && cd .. && go build -o bin/omniarchive ./cmd/omniarchive
```

> **構建前提**：`web/embed.go` 以 `//go:embed all:dist` 嵌入前端。倉庫保留
> `web/dist/.gitkeep` 讓全新 clone 的 `go build ./...` 也能通過，但此時二進位
> **不含 Web UI**（訪問時顯示「前端尚未構建」提示頁）。正式交付請執行
> `make build` / `make build-linux`：兩者會在前端產物缺失時自動先跑 `make web`。
> 純後端開發可直接 `go build ./...`（不需 Node）。`npm run build` 會在清空
> `dist/` 後補回 `.gitkeep`，因此構建前端不會讓工作區殘留刪除狀態。

### 2. Linux 部署（systemd）

```bash
# 於 VPS 以 root 執行
sudo bash deploy/install.sh bin/omniarchive-linux-amd64
# 全部外部依賴（rclone / 7zz / Aria2 Next / yt-dlp / Chrome）皆為可選，
# 啟動後在 Web「設定」頁各分區一鍵安裝；亦可自行 apt / 官方二進位安裝
```

或手動：

```bash
sudo useradd --system --home /var/lib/omniarchive --shell /usr/sbin/nologin omniarchive
sudo mkdir -p /etc/omniarchive /var/lib/omniarchive /var/log/omniarchive
sudo install -m 0755 bin/omniarchive-linux-amd64 /usr/local/bin/omniarchive
sudo ./omniarchive config example | sudo tee /etc/omniarchive/config.yaml
# 編輯配置（data_dir: /var/lib/omniarchive）
sudo cp deploy/omniarchive.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now omniarchive
```

### 3. 憑證與登入

```bash
# 於 https://my.telegram.org/apps 申請 API ID / API Hash
sudoedit /etc/omniarchive/env          # OMNIARCHIVE_API_ID / OMNIARCHIVE_API_HASH
sudo systemctl restart omniarchive

# 互動登入（手機號 → 驗證碼 → 2FA；session 加密落盤）
sudo -u omniarchive omniarchive login

# Session 加密存於 /var/lib/omniarchive/session.enc（0600），重啟無需重登
```

**憑證來源有兩條**：`env` / YAML 啟動配置，或 Web「設定 → Telegram 憑證」直接填寫
（API Hash 以 AES-GCM 加密存入 `settings` 表，優先於啟動配置）。後者適合不想重啟
服務的場景；`run` daemon 會從 `settings` 表解析憑證。

**Telegram 帳號登入也有三條路徑**（皆產生同一份加密 session）：

| 路徑 | 入口 | 適用情境 |
|---|---|---|
| 手機號 | CLI `omniarchive login`，或 Web「Telegram」頁 | 驗證碼 → 2FA |
| QR 掃碼 | Web「Telegram」頁 | 以手機 Telegram 掃碼授權 |
| tdata 匯入 | Web「Telegram」頁上傳 tdata 目錄 zip（可選 passcode） | 已登入的 Telegram Desktop，無需簡訊 |

> tdata 匯入只需 `key_datas` 與 `datas` 等授權檔案，壓縮時請排除媒體快取
> （上限 64 MiB）；上傳內容解壓至臨時目錄並於結束後清除。

### 4. 基本使用流程

```bash
omniarchive init                        # 初始化（冪等）
omniarchive login                       # 互動登入
omniarchive chats sync                  # 同步聊天列表
omniarchive chats list --search "關鍵字"
omniarchive status                      # 系統狀態

# 下載（--ids 為消息 ID 清單；Ctrl+C 暫停保留進度）
omniarchive download --peer channel:123 --ids 5120,5121,5155

# 下載 + 解壓（密碼取自密碼庫）+ 上傳
omniarchive passwords add --label "某頻道密碼" --password-file ./pw.txt
omniarchive download --peer channel:123 --ids 5200 --extract --password-ids 1 \
  --remote gdrive:archive/2026

# 任務管理
omniarchive tasks list
omniarchive tasks show 1
omniarchive tasks pause 1 / resume 1 --run / cancel 1 / retry 1 --run

# 頻道歷史下載：從最新媒體掃到指定日期（三選一：--since / --until-id / --all）
omniarchive channel download --peer @some_channel --since 2026-01-01   --dest-name "some-channel" --remote gdrive:archive --no-run

# Telegraph 頁面圖片（不需 Telegram 帳號；--folder 預設取頁面標題）
omniarchive telegraph info https://telegra.ph/some-page-11-16     # 只列出圖片
omniarchive telegraph get https://telegra.ph/some-page-11-16 \
  --folder "some-page" --remote gdrive:archive/telegraph

# 本地檔案管理（確認雲端上傳完成後才清理本地）
omniarchive files list                  # 列出檔案、上傳狀態、可否清理
omniarchive files cleanup               # 僅預覽，不刪除任何檔案
omniarchive files cleanup --folder "資料夾名"
omniarchive files cleanup --confirm     # 我確認上傳完成，真正刪除已上傳的檔案
omniarchive run --web                   # daemon：自動分派 + Web UI

# 分散式子節點（在其他 VPS 上；詳見「7. 分散式子節點」）
omniarchive agent enroll --master https://... --token enroll_...
omniarchive agent run                   # 常駐 Worker Agent
```

> **Web 端專屬流程**：於「任務」頁點「+ 新增任務」開啟彈窗，三個頁籤：
> **Telegram 連結**——貼 `t.me/...` 解析後**手動勾選下載內容**（訊息媒體 /
> 評論區 / 訊息＋評論區——單一任務混合兩個 peer、產物落同一資料夾 /
> 這是壓縮文件）；**Telegraph 圖片**——貼
> `telegra.ph/<頁面>` 解析出該頁全部圖片並建立任務；**外部下載**——
> MediaFire、yt-dlp、HTTP 直鏈、JS 插件與 Aria2 共用一個頁籤，依所選引擎
> 切換對應表單（可逐次選引擎與代理模式）。「保存資料夾名」（`config.dest_name`，產物落
> `files/<名稱>/`）由連結預填且可修改，**自動上傳時必填**。
> 上傳目標為單一下拉選單：**不上傳** / **預設位置**（直接使用「遠端儲存」頁保存的
> 預設目標，無需填路徑） / 具體 Remote（可選填遠端路徑）。點任務列開啟
> **詳情彈窗**查看進度、設定、項目明細，
> 並在彈窗底部暫停 / 繼續 / 取消 / 重試 / 補上傳。於「遠端儲存」頁設定
> **預設上傳目標**（Remote + 遠端路徑）後，新任務選「預設位置」即自動套用。

### 5. Web UI

```bash
omniarchive run --web                   # http://127.0.0.1:8080
```

- 預設僅監聽 `127.0.0.1`；遠端訪問請以 SSH 隧道（`ssh -L 8080:127.0.0.1:8080 vps`）或 **TLS 反向代理**（nginx/caddy，並設配置 `server.tls: true` 啟用 Cookie Secure）。
- **網頁純 SSO**：Web 登入頁只有「使用 SSO 登入」與錯誤碼提示，**沒有本地密碼表單**（`POST /api/auth/login` 已移除，回 404）。
- **首次初始化（OOBE）**：尚未完成設定且 OIDC 未啟用時，訪問 Web 顯示「首次設定」頁：填寫所有者信箱（`owner_email`）、`require_email_verified`（預設開）與 OIDC 設定（含測試連線按鈕）。後端驗證 owner_email、測試連線通過後，在**單一事務**內寫入所有設定並標記 `auth.setup_completed=true`（避免半套鎖死）；完成後不建立本地會話，導回登入頁以 SSO 登入。**OOBE 端點永久廢棄（404）**。**OIDC 已在設定檔或環境變數啟用時 OOBE 自動跳過**。
- **SSO 損壞時的應急登入**：於伺服器執行 `sudo -u omniarchive omniarchive admin emergency-login [--ttl 10m] [--base-url https://archive.example.com]`，輸出 `https://<host>/emergency#<raw_token>` 一次性連結（預設 TTL 10 分鐘、由 redirect_uri 推導站點）。開啟連結後需按「確認應急登入」才會消費 token，建立 2 小時 `auth_method=emergency` 的短效會話且不修改 `owner_sub`；介面頂部會顯示應急工作階段提示橫幅。`admin emergency-revoke` 可撤銷未使用的連結與所有應急會話。
- 登入失敗（IdP 回呼）只以固定錯誤碼導回登入頁：`owner_mismatch`、`email_unverified`、`sub_mismatch`、`oidc_failed`，不把內部錯誤原文放進 URL。
- 登入限流：公開登入端點（start/callback/emergency）每 IP 每分鐘 20 次；OIDC 回呼失敗一律 302 回登入頁。
- 所有狀態變更請求經 CSRF 雙重驗證；會話以 HttpOnly Cookie 承載，登出伺服器端撤銷。

#### OIDC SSO（單一登入）

支援任何標準 OIDC Provider（Authentik、Keycloak、Authelia、Google 等）。三種設定途徑，**優先級：Web 設定 > config.yaml > 環境變數**：

1. **OOBE 頁面**：首次啟動時在「首次設定」頁填寫所有者信箱與 OIDC 設定（含「測試 SSO 連線」按鈕）；完成後 OOBE 端點**永久停用**（404），不再開放。
2. **設定頁**：「設定 → 帳戶安全」可修改所有者信箱、`require_email_verified`、OIDC 設定與清除 `owner_sub` 鎖定；按「保存 SSO 設定」時**保存前後端會強制做連線測試**（discovery、issuer 相符、JWKS 可取得、client 憑證可用），失敗不寫入任何值。
3. **config.yaml / 環境變數**（適合自動化部署），可用 `omniarchive oidc test` 測試目前生效設定：

```yaml
auth:
  owner_email: owner@example.com  # 唯一允許登入的所有者信箱（OOBE/Web 保存值優先）
  require_email_verified: true    # 要求 IdP 明確宣告 email_verified=true（JSON 布林）
  oidc:
    enabled: true
    issuer: https://auth.example.com/application/o/omniarchive/
    client_id: omniarchive
    client_secret: ""          # 也可設於此（建議 0600 權限）；環境變數優先
    redirect_url: https://tg.example.com/api/auth/oidc/callback
    scopes: [openid, profile, email]
    username_claim: preferred_username
    allowed_emails: []         # 空 = 不限制；填入則僅白名單 email 可登入
```

`client_secret` 可設於 config.yaml、環境變數 `OMNIARCHIVE_OIDC_CLIENT_SECRET`，或在 Web 設定（AES-256-GCM 加密存 `settings`）。其他環境變數：`OMNIARCHIVE_OIDC_ENABLED/ISSUER/CLIENT_ID/REDIRECT_URL/SCOPES/USERNAME_CLAIM/ALLOWED_EMAILS`、`OMNIARCHIVE_OWNER_EMAIL`、`OMNIARCHIVE_OIDC_REQUIRE_EMAIL_VERIFIED`。舊的 `rescue_password` / `local_login_enabled` 設定鍵與環境變數會被安全忽略。

- **Issuer 寫法**：可填 issuer URL（如 `https://auth.nekomusume.uk/application/o/omniarchive/`），也可直接貼完整 discovery 網址（結尾 `/.well-known/openid-configuration`，例如 Authentik 應用程式頁顯示的設定網址）；程式會自動還原成 issuer base，並自動嘗試尾斜線的有無（不同 IdP 慣例不同）。
- **IdP 端必須先註冊 Redirect URL**（`https://<你的網域>/api/auth/oidc/callback`）。保存設定時無法驗證這一項，第一次登入才會發現。
- 登入流程：Authorization Code + PKCE(S256) + nonce + state（伺服器端單次使用、10 分鐘過期）；ID Token 驗簽、iss/aud/exp/nonce 全部比對。
- **IdP 卡片直連（Launch URL）**：將 IdP Application 的 Launch URL 設為 `https://<你的網域>/api/auth/oidc/start`。此端點採「方案 B」：不論是否已有本地 session，每次造訪都重新發起 OIDC 授權（不加 `prompt=none`）並 302 導向 authentik，讓在 authentik 切換帳號後點擊卡片能同步切換身分；直接開首頁 `/` 則仍沿用本地 session。支援可選 `?next=/path`（僅允許單一 `/` 開頭同源路徑，拒絕外部 URL、`//`、反斜線與登入路由自身），暫存於伺服器記憶體 `State.Next` 並隨 state 單次消費清除。callback 成功時會撤銷請求攜帶的舊本地 session、簽發全新 session ID（防 session fixation），失敗（含 `?error=access_denied`）只導回 `/?login_error=<固定碼>` 停在登入頁，不會轉址迴圈。Authentik 建議搭配 Authorization flow `default-provider-authorization-implicit-consent`（免停在授權確認頁）。
- **郵箱與身分比對**：所有 email 比對與 `sessions.email` 寫入前一律去空白轉小寫。ID Token 缺 email、或開啟 `require_email_verified` 但缺 `email_verified` 鍵時，呼叫 UserInfo 端點補抓（核對 sub 一致，且 `email_verified` 嚴格要求 JSON 布林 `true`）。`owner_email` 不符回 `owner_mismatch`、未驗證回 `email_unverified`。
- **`owner_sub` TOFU 鎖定**：首次 SSO 成功登入時在單一事務內鎖定 IdP 的 `sub`；之後必須同時符合 `owner_email` 與 `owner_sub`（不符回 `sub_mismatch`）。於 Web 修改 `owner_email`（正規化後實質變更）會自動清空鎖定並記錄 warn 事件；也可在設定頁按「清除鎖定」或執行 `omniarchive admin reset-sub`（只輸出舊值前 8 碼）。設定頁僅顯示「已鎖定（前 8 碼）」或「未鎖定」。
- **登出**只撤銷本地會話，不導向 IdP 登出端點。
- **應急登入**：SSO 損壞時執行 `omniarchive admin emergency-login`；token 以 32 bytes 隨機產生（base64url 無填充），資料庫僅存 `SHA-256(token)` 的單一 JSON 鍵 `auth.emergency_token`（含 `expires_at`/`created_at`），舊未使用 token 會被覆蓋。`POST /api/auth/emergency` 在單一事務內恆定時間比對、檢查效期、通過即刪除，建立 2 小時 `auth_method=emergency`、`subject=cli-emergency` 會話（email 取 `owner_email`），不修改 `owner_sub`，並寫 warn 事件。前端 `/emergency#<token>` 會立即清除網址 hash，需手動按「確認應急登入」避免預覽誤消費。
- 「設定 → 帳戶安全」會顯示所有者信箱、owner_sub 鎖定狀態與目前登入方式（SSO 或 CLI 應急登入）。

**頁面職責**（避免功能散落）：

| 頁面 | 職責 |
|---|---|
| 運行總覽 | 統計、任務 / 上傳概況 |
| Telegram | 賬號卡片管理：每張卡對應一個賬號（啟用/停用、同步聊天、獨立 API 憑證、綁定執行節點、移除）；「+ 新增賬號」手機號 / QR / tdata 登入；聊天同步 |
| 頻道監聽 | 新增／編輯／啟停頻道監聽規則（自訂輪詢間隔、目標資料夾、解壓與上傳目標）、即時檢視游標與最近任務、手動觸發檢查 |
| 任務 | 概況卡片 + 任務隊列（all / active / completed / failed / paused 篩選）；「+ 新增任務」彈窗（Telegram 連結 / Telegraph 圖片 / 頻道歷史 / 外部下載四個頁籤，外部下載內含 MediaFire、yt-dlp、HTTP 直鏈、JS 插件與 Aria2，依所選引擎切換表單）、點列開啟詳情彈窗（進度 / 設定 / 項目明細 / 暫停 / 繼續 / 取消 / 重試 / 換密碼重試解壓 / 補上傳 / 下載賬號） |
| 壓縮包與密碼 | 解壓記錄（含刪除／清理）與密碼庫 |
| 遠端儲存 | **預設上傳目標**、**可視化 rclone 配置編輯器**（新增／編輯／複製／刪除 Remote、一鍵測試連線、原始 INI 編輯）、**跨 Remote 互傳** |
| 自動化與插件 | 分類規則引擎（含預設匯入）與 JS 解析器插件（試跑 / 建任務）；Webhook、Bot 與 Helper Bots 配置 |
| 本地檔案 | **資料夾優先視圖**：資料夾卡片 → 點入檔案清單；整資料夾補上傳、逐項刪除、解壓與上傳任務（`local_process`）；清理預覽與勾選確認 |
| 子節點集群 | 節點列表與狀態（心跳、租約、磁碟、併發、綁定賬號）、發註冊權杖、draining / 恢復 / 刪除、遠端升級與安裝 Chrome；中控本機 Worker 開關 |
| 設定 | 運行時設置熱更新（鍵白名單與數值範圍校驗）、憑證脫敏顯示、外部下載代理（含連通測試）、各依賴工具一鍵安裝模組、MediaFire 下載引擎（含 Chrome 一鍵安裝與測試）、**帳戶安全（修改管理員密碼、OIDC SSO 設定與連線測試、本地登入開關、目前登入方式）** |
| 系統 | 版本與自我更新、一鍵重啟、統一錯誤碼查詢 |
| 日誌 | 事件等級過濾 |

**本地檔案清理流程**：在「本地檔案」頁檢視每個檔案的上傳狀態 →
「預覽可清理檔案」（dry-run，不動任何檔案）→「確認上傳完成，刪除本地檔案」→
勾選確認框 → 才送出帶 `confirm: true` 的請求。可用資料夾下拉限定範圍；
清理結果會寫入事件流供「日誌」頁追蹤。

**預設上傳目標**：於「遠端儲存」頁選擇 Remote 並填遠端路徑後按「保存」，值寫入
`settings` 表的 `upload.default_remote` / `upload.default_remote_path`；`GET /api/settings`
會讀回該值（因此重新整理頁面仍可見）。建立任務未指定 `target_remote` 時自動套用，
並一律正規化為 rclone 的 `remote:path` 格式（無路徑時為 `remote:`），同時啟用
`auto_upload`；「補上傳」即使不帶 remote 也會回退到此預設值。

**雲端資料夾命名**：無論「下載後自動上傳」或「補上傳」，一律在目標目錄下建立
一個**與本機下載資料夾同名**的目錄，檔案直接平鋪放進去；不會自動加任務號、
日期等層級。資料夾名優先順序為 `remote_folder` > `dest_name` > 本機產物目錄名
（純數字的 `<downloads>/<task_id>/` 不算）。因此 `POST /api/tasks` 在會自動上傳
但 `dest_name` 為空時直接回 400，避免檔案散落在目標根目錄、同名檔案互相覆蓋。
若要用別的名字，可在「遠端儲存」頁的「資料夾名」欄位填寫（存 `settings` 表的
`upload.default_folder`），或於 `POST /api/tasks/{id}/upload` 帶 `folder` 指定。
目標路徑末段已是同名資料夾時不會重複建立。

**本地檔案保留**：新建任務的 `keep_local` 預設為 `true`（可顯式傳 `false`），
上傳成功也不自動刪除本機檔案；清理一律走上一節的顯式確認流程。

### 6. MediaFire 下載（Chrome 引擎）

貼 `mediafire.com` 的單檔（`/file/...`）、資料夾（`/folder/...`）連結，或瀏覽器取得的
`download*.mediafire.com` 直鏈，即可展開並下載（Web「新增任務 → MediaFire」，或於 Telegram Bot
直接傳連結），並無縫銜接解壓與上傳。解析優先走 MediaFire API；**遇到 Cloudflare 人機驗證時，
改以 Chrome 開啟頁面自動通過**（[chromedp](https://github.com/chromedp/chromedp)，純 Go 實作）。

**部署需求**：Chrome／Chromium 與 Xvfb 皆可經設定頁「一鍵安裝 Chrome 模組」取得
（Chrome for Testing 官方發行站，裝於資料目錄內），或手動安裝。每個 Chrome 實例約需數百 MB
記憶體，全系統同時最多執行一個實例（多個任務需要時依序排隊）；有頭模式還需要 Xvfb。

```bash
apt install chromium xvfb    # 手動安裝（Debian／Ubuntu）；亦支援 google-chrome、headless-shell
```

> **升級注意**：既有安裝升級後，MediaFire 下載**預設改走 Chrome**。未安裝 Chrome 時任務會得到
> 含安裝提示的明確錯誤——可先安裝，或於「設定 → MediaFire」把下載引擎改為 `http`。
> systemd unit 已移除 `MemoryDenyWriteExecute=yes`（它會讓 Chrome 無法啟動）並開放
> `AF_NETLINK`；自行維護 unit 者請比照調整。硬化設定只在程序啟動時套用，**必須重啟服務**才生效。

**設定（設定 → MediaFire，保存後即時生效）**：

| 設定 | 預設 | 說明 |
|---|---|---|
| 下載引擎 `mediafire.engine` | `chrome` | 全域預設；建任務時可逐次覆寫。`chrome`：一律以瀏覽器；`auto`：先以 HTTP，遇人機驗證或取不到直鏈才改用瀏覽器；`http`：僅 HTTP（遇驗證會失敗） |
| Chrome 路徑 `mediafire.chrome_path` | 自動偵測 | 留空時依序尋找 `headless_shell`、`chromium`、`google-chrome` 等；偵測不到再填完整路徑，或用上方「一鍵安裝 Chrome 模組」 |
| 頁面就緒逾時 `mediafire.browser_timeout_sec` | `90` | 等待頁面（含自動通過的人機驗證）出現下載按鈕的上限，10–600 秒 |
| 無頭模式 `mediafire.chrome_headless` | 關閉（有頭） | 關閉時程式自動拉起 Xvfb 虛擬顯示走有頭模式，Cloudflare 的風險評估對有頭環境明顯寬鬆；開啟為無頭（省記憶體、不需 Xvfb，但通過率較差） |

> **下載方式（`browser`／`hybrid`）已移至建立任務時選擇**，設定頁不再提供全域欄位：
> `browser` 由 Chrome 直接下載整個檔案；`hybrid` 由 Chrome 取得直鏈、Cookie 與 UA 後交
> HTTP 下載（保留斷點續傳、省代理流量），直鏈被拒時自動回退 `browser`。
> 任務的代理模式為「僅解析走代理」時後端自動採用 `hybrid`，使省流量的意圖直接生效。

**代理**：沿用「外部下載代理」清單與每次建任務時選擇的代理模式。有代理時 Chrome 以該代理連線；
代理的帳號密碼**不進命令列**，改經 CDP 回覆。Chrome 不支援帶帳密的 SOCKS 代理，請改用 HTTP 代理。
`browser` 方式無法只讓解析走代理——選「僅解析走代理」等同全程走代理；要省代理流量請用 `hybrid`。

**測試 Chrome**：設定頁的「測試 Chrome」會以目前的路徑與所選代理實際啟動瀏覽器並查詢出口 IP，
一次確認執行檔、代理與代理帳密認證都能運作（Chrome 能啟動不代表能連外）。Ubuntu 的
`apt install chromium` 取得的是 snap 版本；若它在「測試 Chrome」中啟動失敗，可改裝 Google Chrome
的 `.deb` 套件（會被自動偵測）。

**人機驗證的自動點擊**：頁面就緒等待期間若出現 Cloudflare Turnstile 核取方塊，程式會以
CDP 輸入管道派發帶隨機偏移與中繼軌跡的「真實」滑鼠事件（`isTrusted=true`，無需 X11 實體滑鼠）
點擊核取方塊，最多重試 3 次，每次嘗試都會寫入任務事件（日誌頁可見「偵測到人機驗證，自動點擊
核取方塊（第 N 次）」）。點擊仍無法通過時靜待挑戰自行完成至逾時。

**限制**：自動點擊能處理的是「核取方塊」級別的挑戰；需要圈選圖片等進階互動的挑戰無法完成，
會以逾時收場。**代理出口的 IP 質量仍是第一決定因素**——風控高的機房 IP 連真人手動瀏覽都過不去，
這種情況換優質代理比任何自動化都有效。`hybrid` 帶了 Cookie 與 UA 仍可能因 TLS 指紋被拒，
這種情況會自動回退 `browser`。

### 7. 分散式子節點（Worker Agent）

單機吞吐或帳號量不足時，可在其他 VPS 上部署 Worker Agent 分攤下載／解壓／上傳：

```bash
# 1. 中控端（Web「子節點集群」頁）建立一次性註冊權杖，取得安裝命令
# 2. 子節點 VPS 上執行（同一個二進位，無需另行構建）：
omniarchive agent enroll --master https://<中控位址> --token enroll_... --name node-2
omniarchive agent run                    # 常駐；建議以 systemd 託管（/opt/tg-agent/agent.yaml）
```

- **零入站埠**：子節點主動經 HTTPS 向中控註冊、心跳續租、領取工單；防火牆無需開任何洞。
- **最小權限工單**：中控只把該任務所需的 peers、帳號加密 session、rclone 配置片段與
  解壓密碼明文候選下發；master.key 與整庫資料絕不離開中控。
- **路由策略**（建任務時可選）：`auto`（調度器自動挑選）、`local`（限中控本機）、
  `pin`（指定節點）、`tag`（按節點標籤）；亦可為任務綁定特定 Telegram 帳號。
  可關閉中控本機 Worker 轉為純調度模式。
- **租約與恢復**：任務以租約派發，節點心跳逾時即回收重派；`draining` 排空模式下
  不再領新單、手上任務跑完為止。
- **遠端維運**：中控可對節點下發升級與安裝 Chrome 指令，於節點下一次領單時套用。
- **不派發遠端的任務**：`local_process`（本地解壓／上傳）與 `upload`（補上傳）的
  實體檔案位於中控磁碟，一律由中控本機執行。

## 配置補充

YAML 僅為**啟動引導**，運行時設置存於 SQLite `settings` 表。即時生效的項目：
API 憑證、預設上傳目標、rclone 傳輸參數（`config_mode` / `transfers` / `bwlimit` /
`retries`，Worker 每次上傳前讀取）、MediaFire 下載引擎（`mediafire.*`，每次解析與下載前讀取）。
`limits.*` 與 `extract.*` 仍屬啟動引導項：程式啟動時會把 settings 表的值套用回運行配置
（`applySettingsOverrides`），因此修改後經 Web「系統 → 重啟」或 `systemctl restart`
即可生效，無需手改 YAML。`rclone_config_path` 為啟動引導項，可由
`OMNIARCHIVE_RCLONE_CONFIG_PATH` 環境變數注入，並由所有 rclone 呼叫一致套用。

| 配置項 | 說明 |
|---|---|
| `storage.data_dir` | 資料庫 / master.key / session / 下載與解壓暫存的根目錄 |
| `storage.files_dir` | 使用者檔案根目錄；空值 = `<data_dir>/files`（`dest_name` 任務產物落此） |
| `upload.rclone_config_path` | rclone 配置檔明確路徑（服務帳號讀不到 `~/.config/rclone` 時，如 `/etc/omniarchive/rclone.conf`）；`user_config` 模式下所有 rclone 呼叫一致套用 |
| `upload.config_mode` | `user_config`（預設，只讀既有配置）/ `isolated`（`--config ""` + 環境變數注入） |
| `server.tls` | 位於 TLS 反向代理之後設 `true`，啟用 Cookie Secure |

## 任務恢復語意（重要）

任務項目（task_items）以「管道位置」記錄進度：

```
pending → downloading → downloaded → extracting → extracted → uploading → done
              ↓                ↓              ↓                           ↓
          failed_dl        （有後續階段）   failed_ex                  failed_up
```

- **retry 僅重執行失敗階段**：`failed_dl` 從 `.part` 已驗證偏移續傳；`failed_ex` 用已下載壓縮包重解壓；`failed_up` 用既有產物重新上傳。
- **已到達 `downloaded`/`extracted`/`done`/`skipped` 的項目一律保留**——上傳失敗絕不重新下載。
- 程序強制退出後，`run` 啟動時自動恢復：crash 殘留項目轉為對應 `failed_*`，任務回 PENDING 重新分派。
- 磁碟空間不足 → 任務**暫停**（非失敗）；騰出空間後 `resume` 續跑。

## 多賬號分流語意（重要）

- **逐任務輪詢**：每個下載任務被領取時從啟用賬號卡片中輪詢選定一張，整個任務的下載階段固定用該賬號（任務詳情顯示「下載賬號 #ID」）；連續任務自動輪換。
- **賬號必須能訪問目標頻道**：分流賬號對公開頻道可直接解析；私有頻道 / 討論群要求該賬號已加入，否則該 item 標 `failed_dl`（錯誤訊息含賬號），retry 重新輪詢到有權限的賬號即可完成。
- **每賬號獨立 API 憑證**（可選）：卡片上單獨填 API ID/Hash（加密落庫），避免多賬號共用同一組憑證的連坐封禁風險；未填則共用全局憑證。
- **連結解析 / 評論區掃描 / 聊天同步**使用第一張啟用卡片（主卡）；舊版單賬號的 `session.enc` 在服務啟動時自動遷移為第一張卡片（冪等，原檔保留）。
- **帳號可綁定執行節點**：每張卡片可指定只在某台子節點上登入使用（分散式模式下避免 session 在多機併發使用）；未綁定的帳號由調度器自由調配。

## 安全要點

| 項目 | 措施 |
|---|---|
| Telegram session | AES-256-GCM 加密落盤（0600）；可冒用帳號，**絕不入 Git** |
| master.key | session 與密碼庫的加密根金鑰（0600）；遺失 = session/密碼庫不可解密 |
| API Hash / 密碼 | 環境變數注入，不入配置檔與日誌 |
| Web 認證 | HttpOnly Cookie + SameSite=Strict + CSRF 雙重驗證 + 登入限流（反代採 XFF 最右 IP、鎖定不刷新視窗、定期清理過期嘗試）；`PUT /api/settings` 鍵白名單與型別校驗；預設僅 127.0.0.1 |
| OIDC SSO | 授權碼 + PKCE(S256) + nonce + state（伺服器端單次使用、10 分鐘過期）；ID Token 驗簽與 iss/aud/exp/nonce 全比對；email 一律正規化為小寫去空白；必要時以 UserInfo 補抓並核對 sub、嚴格要求 `email_verified` 為 JSON 布林 true；`owner_email` + `owner_sub`（TOFU 單一事務鎖定）雙重比對；失敗只回固定錯誤碼（`owner_mismatch`/`email_unverified`/`sub_mismatch`/`oidc_failed`）；client secret 可設於 config.yaml（建議 0600）、環境變數或 Web 設定（AES-256-GCM 加密存 `settings`），不回傳前端；OOBE、設定頁與 `omniarchive oidc test` 皆提供連線測試（discovery/JWKS/client 認證），保存失敗不寫入 |
| 網頁認證 | **純 SSO**：無本地密碼表單與本地密碼端點（`POST /api/auth/login` 回 404）；OOBE（首次設定）完成後端點永久廢棄（404，含 `auth.setup_completed` 旗標），所有設定與旗標在單一事務寫入。SSO 損壞時以 `omniarchive admin emergency-login` 產生一次性連結（只存 SHA-256 雜湊、單一事務消費、2 小時短效會話、不修改 owner_sub、寫 warn 事件），`admin emergency-revoke` 可撤銷；`admin reset-sub` 清除 owner_sub 鎖定並只輸出舊值前 8 碼。登出僅撤銷本地會話，不導向 IdP |
| 壓縮包 | Magic Bytes 驗證 + Zip Slip 預檢 + 解壓限額 + symlink 拒絕 + 獨立目錄 |
| rclone | `user_config` 寫入採 0600 原子替換 + `.bak` 自動備份 + INI 注入與加密檔防護；敏感鍵列表脫敏且不入審計事件；密碼經 `rclone obscure -` stdin 混淆 |
| 本地檔案清理 | 預設只刪 `upload_status=uploaded` 檔案（未上傳需顯式雙重確認）；路徑須落於允許目錄且驗證父目錄非符號連結逃逸；進行中任務引用中檔案禁止刪除；支援 dry-run 預覽 |
| 分散式節點 | 註冊採一次性權杖（明文僅回傳一次）；子節點 API（`/api/agent/*`）以節點專屬密鑰經 `Authorization` 標頭認證，可吊銷；工單僅含該任務所需的最小資料，master.key 與整庫不出中控；子節點零入站埠 |

## 從 telegram-archive / tg-archive 改名（v0.10.0）

專案更名為 **OmniArchive**：GitHub repo `gakiyukr/omniarchive`、Go module `github.com/gakiyukr/omniarchive`。

| 舊 | 新 |
|---|---|
| `tg-archive` 二進位 | `omniarchive` |
| `TG_ARCHIVE_*` 環境變數 | `OMNIARCHIVE_*`（舊前綴仍可讀，作為 fallback；新舊並存時以新為準） |
| `/etc/tg-archive`、`/var/lib/tg-archive`、`/var/log/tg-archive` | `/etc/omniarchive`、`/var/lib/omniarchive`、`/var/log/omniarchive`（設定檔搜尋會 fallback 到舊 `/etc/tg-archive/config.yaml`） |
| 資料庫 `tg-archive.db` | `omniarchive.db`（若資料目錄只有舊檔，會自動沿用舊檔避免資料遺失） |
| systemd `tg-archive.service`、服務帳號 `tg-archive` | `omniarchive.service`、服務帳號 `omniarchive` |

刻意保留不變（對外契約／避免破壞既有資料）：統一錯誤碼前綴 `TGA-`、Webhook 簽章標頭 `X-TG-Archive-*`、Hook 環境變數 `TG_ARCHIVE_EVENT` / `TG_ARCHIVE_TASK_ID`、Cookie 名 `tgarch_session` / `tgarch_csrf`、localStorage 鍵 `tgarch_*`。

既有部署遷移（最小步驟，完整搬到新路徑）：

```bash
sudo systemctl stop tg-archive
sudo install -m 0755 bin/omniarchive-linux-amd64 /usr/local/bin/omniarchive
# 建立新服務帳號（已存在則略過）
sudo id -u omniarchive &>/dev/null || sudo useradd --system --home /var/lib/omniarchive --shell /usr/sbin/nologin omniarchive
sudo cp deploy/omniarchive.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl disable tg-archive
# 搬遷設定與資料目錄（若想保留舊路徑可略過，fallback 會沿用）
sudo mv /etc/tg-archive /etc/omniarchive
sudo mv /var/lib/tg-archive /var/lib/omniarchive
sudo mv /var/log/tg-archive /var/log/omniarchive
sudo chown -R omniarchive:omniarchive /var/lib/omniarchive /var/log/omniarchive
# 編輯 /etc/omniarchive/config.yaml：data_dir 改為 /var/lib/omniarchive（files_dir 同理）
sudo systemctl enable --now omniarchive
```

## 備份與升級

> **純 SSO 認證變更**：Web 已移除本地密碼登入、`rescue_password` 與 `local_login_enabled`。
> 升級後若尚未完成 SSO 設定（OIDC 未啟用且無 `auth.setup_completed`），首次訪問 Web
> 會進入 OOBE 首次設定頁；若服務對外開放，請先完成設定再開放存取。
> 舊的 `admin_password.txt`、`auth.admin_password_hash` 等鍵全部忽略；SSO 損壞時
> 使用 `omniarchive admin emergency-login` 取得一次性應急登入連結。

```bash
# 備份（含資料庫、master.key、session、密碼——全部敏感資產）
sudo tar czf /root/omniarchive-backup.tgz -C /var/lib omniarchive

# 升級二進位（資料相容；遷移自動執行）
sudo systemctl stop omniarchive
sudo install -m 0755 bin/omniarchive-linux-amd64 /usr/local/bin/omniarchive
sudo systemctl start omniarchive

# 還原
sudo systemctl stop omniarchive
sudo rm -rf /var/lib/omniarchive && sudo tar xzf /root/omniarchive-backup.tgz -C /var/lib
sudo chown -R omniarchive:omniarchive /var/lib/omniarchive
sudo systemctl start omniarchive
```

## 開發

```bash
make web               # 構建前端（npm ci + vite build）
make build             # 前端 + 本機二進位（含版本資訊注入）
make test              # 執行全部 Go 單元測試
make vet               # 靜態檢查
make fmt               # 格式化
make build-linux       # Linux amd64 交叉編譯（需先 make web）
make build-linux-arm64 # Linux arm64 交叉編譯（需先 make web）
make build-linux-all   # 同時編譯 Linux amd64 與 arm64
```

### 自動化 CI 與版本發布

- **CI（`.github/workflows/ci.yml`）**：每次推送至 `main` 或建立 Pull Request 時，自動建置前端並執行 `go vet`、`go test` 與 Linux `amd64` / `arm64` 交叉編譯驗證。
- **Release（`.github/workflows/release.yml`）**：推送 `v*` 語意化版本標籤（例如 `git tag -s v0.1.0 -m "Release v0.1.0" && git push origin v0.1.0`）或於 GitHub Actions 手動觸發時，自動建置內嵌 Web UI 的純 Go 靜態裸二進位（`omniarchive-linux-amd64` 與 `omniarchive-linux-arm64`）並建立 GitHub Release。

依賴以 `go.mod` 為準：gotd/td v0.166.0、gotd/contrib v0.26.0、modernc.org/sqlite v1.62.0（純 Go 無 CGO）、chromedp v0.24.8（MediaFire Chrome 引擎）、goja（JS 插件沙盒）、cobra v1.10.2、yaml.v3 v3.0.1。

### 項目結構

```
cmd/omniarchive/        進入點（含 agent enroll / agent run 子命令）
internal/config/       YAML + 環境變數覆蓋 + 預設值
internal/database/     SQLite（modernc，WAL）+ 版本遷移
internal/logging/      slog 結構化日誌
internal/crypt/        AES-256-GCM（session、密碼庫）
internal/telegram/     gotd/td 封裝（唯一 import gotd 的包；含 tdata 匯入、QR、連結解析、頻道增量掃描）
internal/archive/      Magic Bytes 識別 + 7zz 解壓（唯一 exec 7zz 的包；多卷壓縮包裝訂）
internal/upload/       rclone 封裝（唯一 exec rclone 的包）
internal/tasks/        狀態機 / Claim / Worker / Scheduler（含 local_process 任務）
internal/service/      Service Layer（CLI 與 Web 共用：認證、聊天、掃描、頻道監聽、本地檔案等）
internal/server/       HTTP API（HttpOnly Cookie + CSRF + SSE；含節點與工具安裝端點）
internal/nodes/        分散式中控：註冊權杖、租約調度、最小權限工單組裝
internal/agent/        分散式子節點執行期：註冊、心跳、領單、複用原生 Worker
internal/errcode/      統一錯誤碼體系（TGA-<分類>-<編號> + 可重試／續傳元資料）
internal/external/     外部下載源（yt-dlp / HTTP 直鏈 / Aria2 / MediaFire+chromedp）與工具託管安裝
internal/cli/          Cobra 命令
web/                   React 19 + HeroUI 3 + Radix/shadcn + TS + Vite + Tailwind v4（go:embed）
web/dist/              vite 構建產物（不入庫，僅保留 .gitkeep 供 embed）
deploy/                systemd unit / 安裝腳本 / 配置示例
docs/                  架構設計與開發進度記錄
```

### 已知限制

頻道歷史下載受 Telegram 限流（FloodWait）約束：掃描每頁間隔 200ms，數萬則的大頻道建議用日期或訊息 ID 縮小範圍；收集上限預設 10000 則（硬上限 200000），超過即停止並提示。Web 端背景掃描狀態存於記憶體，服務重啟後需重新掃描（已落庫的訊息資料不受影響）；只掃頻道主體，不含評論區。

目前仍可持續增強的項目包括：SQLite 單連線在高併發下的效能調優、失敗任務自動指數退避重試、SSE 逐塊（per-chunk）即時進度推送（現為 1 秒輪詢 events 表 + 15 秒心跳）。`limits.*` 與 `extract.*` 為啟動引導項，修改後需重啟（Web「系統」頁可一鍵重啟）。MediaFire 的 Chrome 下載引擎受限於瀏覽器本身的資源需求：每個 Chrome 實例約需數百 MB 記憶體，且全系統同時只執行一個實例。分散式子節點目前每個任務綁定單一 Telegram 帳號執行，且 `local_process`／`upload` 任務不參與遠端派發（檔案在中控磁碟）。

## License

項目代碼授權待定。依賴均為寬鬆授權（MIT / Apache-2.0 / BSD-3）；rclone 與 7zz 為外部調用的系統二進位，不隨本程序發布。
