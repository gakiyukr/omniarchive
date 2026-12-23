package rules

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
)

func openTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("開啟測試資料庫失敗: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("執行資料庫遷移失敗: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestValidateAndEvaluateRules(t *testing.T) {
	if err := Validate(Rule{Name: "bad", RuleType: TypeFilenameRegex, Pattern: "[unclosed"}); err == nil {
		t.Fatal("無效正則表達式應被拒絕")
	}
	if err := Validate(Rule{Name: "bad", RuleType: TypeIsAlbum, Pattern: "yes"}); err == nil {
		t.Fatal("無效 is_album pattern 應被拒絕")
	}
	if err := Validate(Rule{Name: "bad", RuleType: TypeFilenameRegex, Pattern: ".*", TargetPath: "../escape"}); err == nil {
		t.Fatal("包含 .. 的目標路徑應被拒絕")
	}

	list := []Rule{
		{ID: 1, Name: "停用規則", Enabled: false, Priority: 1, RuleType: TypeFilenameRegex, Pattern: `\.mp4$`, TargetRemote: "cloud", TargetPath: "disabled"},
		{ID: 2, Name: "相冊分目錄", Enabled: true, Priority: 5, RuleType: TypeIsAlbum, Pattern: "true", TargetRemote: "cloud", TargetPath: NewForAlbumToken},
		{ID: 3, Name: "壓縮包", Enabled: true, Priority: 10, RuleType: TypeFilenameRegex, Pattern: `(?i)\.(zip|7z)$`, TargetRemote: "cloud", TargetPath: "archives", Extract: true},
		{ID: 4, Name: "標籤歸檔", Enabled: true, Priority: 20, RuleType: TypeMessageRegex, Pattern: `#動畫`, TargetRemote: "cloud", TargetPath: "anime"},
	}

	// 1. 相冊命中 NEW-FOR-ALBUM
	res, ok := Evaluate(list, MatchInput{FileName: "pic.jpg", IsAlbum: true, AlbumGroupName: "2026/春季寫真"})
	if !ok || res.Rule.ID != 2 || res.TargetPath != "2026_春季寫真" {
		t.Fatalf("相冊 NEW-FOR-ALBUM 結果不符: ok=%v res=%+v", ok, res)
	}

	// 2. 檔名正則命中壓縮包
	res, ok = Evaluate(list, MatchInput{FileName: "bundle.7z"})
	if !ok || res.Rule.ID != 3 || !res.Extract || res.TargetPath != "archives" {
		t.Fatalf("壓縮包規則結果不符: ok=%v res=%+v", ok, res)
	}

	// 3. 正文正則命中標籤
	res, ok = Evaluate(list, MatchInput{FileName: "ep01.mp4", MessageText: "本週新番 #動畫 1080p"})
	if !ok || res.Rule.ID != 4 || res.TargetPath != "anime" {
		t.Fatalf("正文正則規則結果不符: ok=%v res=%+v", ok, res)
	}
}

func TestRulesServiceCRUDAndSeedPresets(t *testing.T) {
	ctx := context.Background()
	svc := NewService(openTestDB(t))

	added, err := svc.ImportPresets(ctx, "cloud", "archive")
	if err != nil {
		t.Fatalf("匯入預設規則失敗: %v", err)
	}
	if len(added) < 4 {
		t.Fatalf("預期匯入至少 4 條預設規則，得 %d", len(added))
	}
	list, err := svc.List(ctx)
	if err != nil || len(list) != len(added) {
		t.Fatalf("列出規則數量不符: len=%d err=%v", len(list), err)
	}

	// 測試更新與刪除
	r := list[0]
	r.Name = "已更新規則"
	r.Enabled = false
	updated, err := svc.Update(ctx, r.ID, r)
	if err != nil || updated.Name != "已更新規則" || updated.Enabled {
		t.Fatalf("更新規則失敗: %+v err=%v", updated, err)
	}
	if err := svc.Delete(ctx, r.ID); err != nil {
		t.Fatalf("刪除規則失敗: %v", err)
	}
}

func TestRenderFileNameAndSanitize(t *testing.T) {
	ts := time.Date(2026, 5, 1, 14, 30, 5, 0, time.UTC)
	got := RenderFileName("{date}_{msg_id}_{caption}{ext}", NamingVars{
		Date:      ts,
		MessageID: 42,
		OrigName:  "clip.mp4",
		Caption:   "標題:第一行/測試\n第二行略過",
	})
	want := "20260501_42_標題_第一行_測試.mp4"
	if got != want {
		t.Fatalf("RenderFileName = %q, want %q", got, want)
	}

	// 模板未寫 {ext} 時應自動補回原副檔名（即使正文含點號如 v1.2）
	got2 := RenderFileName("{date}_{name}", NamingVars{Date: ts, OrigName: "archive.zip"})
	if got2 != "20260501_archive.zip" {
		t.Fatalf("自動補回副檔名失敗: %q", got2)
	}
	got3 := RenderFileName("{date}_{caption}", NamingVars{Date: ts, OrigName: "clip.mp4", Caption: "v1.2 更新說明"})
	if got3 != "20260501_v1.2 更新說明.mp4" {
		t.Fatalf("正文含點號時未補回原副檔名: %q", got3)
	}

	if !ValidConflictPolicy("rename") || !ValidConflictPolicy("overwrite") || !ValidConflictPolicy("skip") {
		t.Fatal("合法衝突策略應通過驗證")
	}
	if ValidConflictPolicy("delete_all") {
		t.Fatal("非法衝突策略應拒絕")
	}
}
