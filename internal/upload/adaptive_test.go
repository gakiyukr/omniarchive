package upload

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestAdaptConfigProfiles(t *testing.T) {
	base := Config{Path: "rclone", Transfers: 4, BWLimit: "50M"}

	// 1. 大量小檔（如 158 張相冊圖，平均 2 MB）
	cfgSmall, profSmall := AdaptConfig(base, UploadWorkload{
		FileCount:    158,
		TotalBytes:   158 * 2 * miB,
		MaxFileBytes: 5 * miB,
	})
	if profSmall.Name != "many_small" || profSmall.Concurrency != 8 {
		t.Fatalf("應命中 many_small 併發 8，得 %+v", profSmall)
	}
	if !cfgSmall.DisableMultiThread || cfgSmall.BufferSize != "4M" || cfgSmall.Checkers != 12 || !cfgSmall.NoTraverse {
		t.Fatalf("大量小檔參數不符：%+v", cfgSmall)
	}
	if cfgSmall.BWLimit != "50M" {
		t.Errorf("不可覆蓋使用者既有限速，得 %q", cfgSmall.BWLimit)
	}

	// 2. 少數超大檔（如 2 部 600 MB 影片）
	cfgLarge, profLarge := AdaptConfig(base, UploadWorkload{
		FileCount:    2,
		TotalBytes:   1200 * miB,
		MaxFileBytes: 600 * miB,
	})
	if profLarge.Name != "large_files" || profLarge.Concurrency != 2 {
		t.Fatalf("應命中 large_files 併發 2，得 %+v", profLarge)
	}
	if cfgLarge.DisableMultiThread || cfgLarge.MultiThreadStreams != 4 || cfgLarge.BufferSize != "32M" || cfgLarge.LowLevelRetries != 15 {
		t.Fatalf("大檔參數不符：%+v", cfgLarge)
	}

	// 3. 中等批量（10 部 30 MB 影片）
	cfgMed, profMed := AdaptConfig(base, UploadWorkload{
		FileCount:    10,
		TotalBytes:   300 * miB,
		MaxFileBytes: 40 * miB,
	})
	if profMed.Name != "medium_batch" || profMed.Concurrency != 4 || cfgMed.BufferSize != "16M" || cfgMed.MultiThreadStreams != 2 {
		t.Fatalf("中等批量參數不符：prof=%+v cfg=%+v", profMed, cfgMed)
	}

	// 4. 常規少量檔案（3 個 5 MB 檔案）
	cfgStd, profStd := AdaptConfig(base, UploadWorkload{
		FileCount:    3,
		TotalBytes:   15 * miB,
		MaxFileBytes: 6 * miB,
	})
	if profStd.Name != "standard" || profStd.Concurrency != 3 || !cfgStd.DisableMultiThread || !cfgStd.NoTraverse {
		t.Fatalf("常規檔案參數不符：prof=%+v cfg=%+v", profStd, cfgStd)
	}

	// 5. 確認產出的 rclone argv 包含預期旗標
	c, err := NewClient(cfgLarge)
	if err != nil {
		t.Fatal(err)
	}
	args := c.transportArgs()
	for _, want := range []string{"--checkers", "4", "--buffer-size", "32M", "--multi-thread-streams", "4", "--multi-thread-cutoff", "64M", "--low-level-retries", "15", "--no-traverse"} {
		if !slices.Contains(args, want) {
			t.Errorf("transportArgs 缺少預期參數 %q：%v", want, args)
		}
	}

	// 6. 單檔精調：混合任務中的小檔應降回 4M 緩衝並關閉多線程
	tuned := TuneForSingleFile(cfgLarge, 2*miB)
	if !tuned.DisableMultiThread || tuned.BufferSize != "4M" || tuned.Transfers != 1 || !tuned.NoTraverse {
		t.Fatalf("小檔 TuneForSingleFile 不符：%+v", tuned)
	}
}

func TestInspectUploadWorkloadScansFilesAndDirs(t *testing.T) {
	root := t.TempDir()
	single := filepath.Join(root, "video.mp4")
	if err := os.WriteFile(single, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "extracted")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.jpg"), make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}

	w := InspectUploadWorkload([]UploadSource{
		{Path: single, IsDir: false},
		{Path: dir, IsDir: true},
	})
	if !w.HasDirectory || w.FileCount != 3 || w.TotalBytes != 1524 || w.MaxFileBytes != 1024 {
		t.Fatalf("盤點結果不符：%+v", w)
	}
}
