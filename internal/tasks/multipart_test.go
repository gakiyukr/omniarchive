package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/tg-archive/internal/errcode"
)

func TestMultipartGroupIndexBlocksMissingVolumes(t *testing.T) {
	items := []Item{
		{ID: 1, FileName: "Pack.part1.rar", Status: ItemDownloaded},
		{ID: 2, FileName: "Pack.part2.rar", Status: ItemDownloaded},
		{ID: 3, FileName: "Pack.part3.rar", Status: ItemFailedDL},
		{ID: 4, FileName: "Solo.rar", Status: ItemDownloaded},
	}
	groups := buildMultipartGroupIndex(items)

	if blocked, missing := isBlockedByMissingVolume(items[0], groups); !blocked || len(missing) != 1 || missing[0] != "Pack.part3.rar" {
		t.Fatalf("缺卷首卷應被暫緩：blocked=%v missing=%v", blocked, missing)
	}
	if blocked, _ := isBlockedByMissingVolume(items[1], groups); !blocked {
		t.Fatalf("缺卷續卷亦應被暫緩")
	}
	if blocked, _ := isBlockedByMissingVolume(items[3], groups); blocked {
		t.Fatalf("同任務獨立單卷不應受缺卷組影響")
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
	groups := buildMultipartGroupIndex([]Item{item})

	err := w.extractItem(context.Background(), task, item, groups)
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
