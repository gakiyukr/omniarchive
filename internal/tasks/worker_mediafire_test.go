package tasks

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/external"
)

// newMediaFireSettingWorker 建立僅含設定資料庫的 Worker，供設定讀取類的測試使用。
func newMediaFireSettingWorker(t *testing.T) (*Worker, *database.DB) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "mediafire-settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &Worker{svc: NewService(db), tempDir: t.TempDir()}, db
}

func setSetting(t *testing.T, db *database.DB, key, jsonValue string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		"INSERT OR REPLACE INTO settings (key, value, updated_at) VALUES (?, ?, 0)", key, jsonValue); err != nil {
		t.Fatal(err)
	}
}

// 回歸：MediaFire 的瀏覽器工作階段依設定頁的引擎設定決定是否建立，且建立後維持未啟動——
// 沒有安裝 Chrome 的環境執行本測試也不會去啟動瀏覽器。
func TestMediaFireBrowserFollowsEngineSettings(t *testing.T) {
	w, db := newMediaFireSettingWorker(t)
	ctx := context.Background()
	task := &Task{ID: 1, Type: TypeMediaFire}

	// 未設定時預設為 chrome：建立工作階段，但首次使用前不啟動
	if got := w.mediaFireSettings(ctx).Engine; got != external.MediaFireEngineChrome {
		t.Fatalf("未設定時引擎應預設為 chrome，得 %q", got)
	}
	sess := w.mediaFireBrowser(ctx, task)
	if sess == nil {
		t.Fatal("chrome 引擎應建立瀏覽器工作階段")
	}
	if sess.Version() != "" {
		t.Fatalf("工作階段應為惰性、尚未啟動瀏覽器，得版本 %q", sess.Version())
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("關閉未啟動的工作階段應成功，得: %v", err)
	}

	// engine=http：維持純 HTTP，不建立工作階段
	setSetting(t, db, settingMediaFireEngine, `"http"`)
	if got := w.mediaFireSettings(ctx).Engine; got != external.MediaFireEngineHTTP {
		t.Fatalf("設定 http 後引擎應為 http，得 %q", got)
	}
	if w.mediaFireBrowser(ctx, task) != nil {
		t.Fatal("http 引擎不應建立瀏覽器工作階段")
	}

	// 非 MediaFire 任務一律不建立
	setSetting(t, db, settingMediaFireEngine, `"chrome"`)
	if w.mediaFireBrowser(ctx, &Task{ID: 2, Type: TypeYtdlp}) != nil {
		t.Fatal("非 MediaFire 任務不應建立瀏覽器工作階段")
	}

	// 無法辨識的值視為預設
	for _, bad := range []string{`"bogus"`, `"Browser"`, `""`} {
		setSetting(t, db, settingMediaFireEngine, bad)
		if got := w.mediaFireSettings(ctx).Engine; got != external.MediaFireEngineChrome {
			t.Fatalf("設定 %s 應視為預設 chrome，得 %q", bad, got)
		}
	}
	setSetting(t, db, settingMediaFireEngine, `" AUTO "`)
	if got := w.mediaFireSettings(ctx).Engine; got != external.MediaFireEngineAuto {
		t.Fatalf("引擎名稱應去除大小寫與空白，得 %q", got)
	}
}

// 回歸：就緒逾時的設定值必須夾在允許範圍內，異常的值回退預設，避免設定錯誤變成無限等待。
func TestMediaFireSettingsClampReadyTimeout(t *testing.T) {
	w, db := newMediaFireSettingWorker(t)
	ctx := context.Background()

	if got := w.mediaFireSettings(ctx).ReadyTimeout; got != 90*time.Second {
		t.Fatalf("未設定時就緒逾時應為預設 90 秒，得 %v", got)
	}
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{`"120"`, 120 * time.Second},
		{`"5"`, 10 * time.Second},
		{`"99999"`, 600 * time.Second},
		{`"abc"`, 90 * time.Second},
		{`"-1"`, 90 * time.Second},
	}
	for _, c := range cases {
		setSetting(t, db, settingMediaFireReadyTimeout, c.raw)
		if got := w.mediaFireSettings(ctx).ReadyTimeout; got != c.want {
			t.Errorf("設定 %s 應得 %v，得 %v", c.raw, c.want, got)
		}
	}
}

// 回歸：引擎的階段切換須寫入 events 表供日誌檢視；自動編號的預留檔名不該當成檔名顯示。
func TestRecordMediaFireStageEvent(t *testing.T) {
	w, db := newMediaFireSettingWorker(t)
	ctx := context.Background()

	w.recordMediaFireStageEvent(ctx, 7, Item{ID: 3, FileName: "report.zip"}, "以瀏覽器直接下載")
	w.recordMediaFireStageEvent(ctx, 7, Item{ID: 4, FileName: "item_002"}, "HTTP 無法取得直鏈，改以瀏覽器下載")

	rows, err := db.QueryContext(ctx,
		`SELECT task_id, level, payload FROM events WHERE type = 'mediafire_stage' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []map[string]string
	for rows.Next() {
		var taskID int64
		var level, payload string
		if err := rows.Scan(&taskID, &level, &payload); err != nil {
			t.Fatal(err)
		}
		if taskID != 7 || level != "info" {
			t.Fatalf("事件應為任務 7 的 info 等級，得 task=%d level=%s", taskID, level)
		}
		m := map[string]string{}
		if err := json.Unmarshal([]byte(payload), &m); err != nil {
			t.Fatalf("事件 payload 應為 JSON 物件，得 %q", payload)
		}
		got = append(got, m)
	}
	if len(got) != 2 {
		t.Fatalf("應寫入 2 筆事件，得 %d", len(got))
	}
	if got[0]["file"] != "report.zip" || !strings.Contains(got[0]["stage"], "直接下載") {
		t.Fatalf("第一筆事件不符: %v", got[0])
	}
	if got[1]["file"] != "" || !strings.Contains(got[1]["stage"], "改以瀏覽器") {
		t.Fatalf("預留檔名 item_002 不應顯示為檔名: %v", got[1])
	}
}
