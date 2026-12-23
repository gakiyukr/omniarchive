package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/errcode"
)

func TestMultipartPlanWaitsForAllDownloadsAndBlocksRawUpload(t *testing.T) {
	items := []Item{
		{ID: 1, FileName: "Pack.part1.rar", Status: ItemDownloaded},
		{ID: 2, FileName: "Pack.part2.rar", Status: ItemDownloaded},
		// 模擬未預覽連結下載失敗：檔名仍為 item_003，尚未取得真實檔名
		{ID: 3, FileName: "item_003", SourceURL: "https://www.mediafire.com/file/abc/Pack.part3.rar/file", Status: ItemFailedDL},
		{ID: 4, FileName: "Solo.rar", Status: ItemDownloaded},
	}
	plan := buildMultipartPlan(items)

	if waiting, missing := plan.isWaitingForAllDownloads(items[0]); !waiting || len(missing) != 1 {
		t.Fatalf("任務尚有未完成下載項目時，分卷主卷必須等待全部下載完成：waiting=%v missing=%v", waiting, missing)
	}
	if waiting, _ := plan.isWaitingForAllDownloads(items[1]); !waiting {
		t.Fatalf("分卷續卷亦必須等待全部下載完成")
	}
	if waiting, _ := plan.isWaitingForAllDownloads(items[3]); waiting {
		t.Fatalf("非分卷獨立壓縮包不應被分卷等待條件卡住")
	}

	// 啟用解壓的任務中：無論缺卷還是主卷密碼錯，分卷原檔（主卷與續卷）都絕不可直接當單檔上傳
	extractTask := &Task{ID: 1, Type: TypeMediaFire, Config: Config{Extract: true, AutoUpload: true}}
	if !plan.shouldDeferRawMultipartUpload(extractTask, items[0]) || !plan.shouldDeferRawMultipartUpload(extractTask, items[1]) {
		t.Fatalf("解壓任務中的分卷原檔不可偷跑上傳")
	}
	// 純下載不上傳解壓（Extract=false）時：允許正常上傳原檔
	rawBackupTask := &Task{ID: 2, Type: TypeMediaFire, Config: Config{Extract: false, AutoUpload: true}}
	if plan.shouldDeferRawMultipartUpload(rawBackupTask, items[0]) {
		t.Fatalf("未啟用解壓的純備份任務應允許直接上傳分卷原檔")
	}
}

func TestExtractItemSecondaryWithoutPrimaryReturnsTGAARC7002(t *testing.T) {
	dir := t.TempDir()
	secPath := filepath.Join(dir, "OnlyPart2.part2.rar")
	if err := os.WriteFile(secPath, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &Worker{extractDir: filepath.Join(dir, "ex")}
	task := &Task{ID: 1, Type: TypeMediaFire, Config: Config{Extract: true}}
	item := Item{ID: 10, TaskID: 1, FileName: "OnlyPart2.part2.rar", LocalPath: secPath, Status: ItemDownloaded}
	plan := buildMultipartPlan([]Item{item})

	err := w.extractItem(context.Background(), task, item, plan)
	if err == nil {
		t.Fatalf("缺少首卷時不應靜默略過，應回傳錯誤")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "missing volume") {
		t.Fatalf("錯誤訊息應含 missing volume 以便分類為 TGA-ARC-7002，得 %v", err)
	}
	if got := errcode.ClassifyMessage(err.Error(), "extract"); got != errcode.ArcCorrupted {
		t.Fatalf("錯誤碼應歸類為 %s，得 %s", errcode.ArcCorrupted, got)
	}
}

func TestRemoveArchiveAndSecondaryVolumesCleansSiblings(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "Set.part1.rar")
	p2 := filepath.Join(dir, "Set.part2.rar")
	p3 := filepath.Join(dir, "Set.part3.rar")
	other := filepath.Join(dir, "Keep.jpg")
	for _, p := range []string{p1, p2, p3, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	w := &Worker{}
	primary := Item{ID: 1, FileName: "Set.part1.rar", LocalPath: p1}
	items := []Item{
		primary,
		{ID: 2, FileName: "Set.part2.rar", LocalPath: p2, Status: ItemSkipped, SkipReason: SkipReasonMultipartSecondary},
	}
	// p3 刻意不在 task_items 中，驗證磁碟同目錄補掃也能清理
	w.removeArchiveAndSecondaryVolumes(context.Background(), 1, primary, items)

	for _, removed := range []string{p1, p2, p3} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Errorf("分卷檔案 %s 應已刪除，stat err=%v", removed, err)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("無關檔案 %s 不應被誤刪", other)
	}
}

func TestWorkerPruneEmptyParentDirsRemovesEmptyAlbumButKeepsRoot(t *testing.T) {
	filesRoot := filepath.Join(t.TempDir(), "files")
	albumDir := filepath.Join(filesRoot, "AlbumDone", "nested")
	if err := os.MkdirAll(albumDir, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(albumDir, "done.jpg")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	w := &Worker{filesDir: filesRoot}
	w.removeLocalIfUnshared(context.Background(), target)

	if _, err := os.Stat(filepath.Join(filesRoot, "AlbumDone")); !os.IsNotExist(err) {
		t.Errorf("刪除最後一個檔案後，空資料夾 AlbumDone 應已移除，stat err=%v", err)
	}
	if _, err := os.Stat(filesRoot); err != nil {
		t.Errorf("files 根目錄不可被移除: %v", err)
	}
}

func TestItemVolumeCheckNameUnescapesMediaFirePlus(t *testing.T) {
	it1 := Item{FileName: "item_001", SourceURL: "https://www.mediafire.com/file/k1/Cool+Mint.part1.rar/file"}
	it2 := Item{FileName: "Cool Mint.part2.rar", SourceURL: "https://www.mediafire.com/file/k2/Cool%20Mint.part2.rar/file"}
	if got := itemVolumeCheckName(it1); got != "Cool Mint.part1.rar" {
		t.Fatalf("MediaFire URL '+' 應還原為空白，得 %q", got)
	}
	plan := buildMultipartPlan([]Item{it1, it2})
	if len(plan.groups) != 1 {
		t.Fatalf("it1 與 it2 應歸為同一分卷組，得 %d 組: %+v", len(plan.groups), plan.groups)
	}
}
