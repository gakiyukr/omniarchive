package upload

import (
	"io/fs"
	"os"
	"path/filepath"
)

const (
	miB = 1 << 20

	// 門檻常數：依實際下載／解壓後的檔案數量與大小自動切換最佳傳輸策略。
	manySmallMinCount      = 16
	manySmallMaxAvgBytes   = 10 * miB
	largeMaxFileThreshold  = 100 * miB
	largeFewMaxCount       = 5
	largeFewMinAvgBytes    = 50 * miB
	mediumBatchMinCount    = 6
	inspectDirMaxFileCount = 20000
)

// UploadSource 描述單筆待上傳產物來源（單檔或解壓目錄）。
type UploadSource struct {
	Path         string
	IsDir        bool
	FallbackSize int64
}

// UploadWorkload 為進入上傳階段前，盤點磁碟實際產物得到的任務規模畫像。
type UploadWorkload struct {
	FileCount    int   `json:"file_count"`
	TotalBytes   int64 `json:"total_bytes"`
	MaxFileBytes int64 `json:"max_file_bytes"`
	AvgFileBytes int64 `json:"avg_file_bytes"`
	HasDirectory bool  `json:"has_directory"`
}

// AdaptiveProfile 描述本次任務自動選定的 rclone 上傳檔位與核心參數。
type AdaptiveProfile struct {
	Name        string         `json:"profile"`
	Label       string         `json:"label"`
	Concurrency int            `json:"concurrency"`
	Workload    UploadWorkload `json:"workload"`
}

// InspectUploadWorkload 掃描待上傳來源在磁碟上的實際檔案數與大小，供自動適配使用。
func InspectUploadWorkload(sources []UploadSource) UploadWorkload {
	var w UploadWorkload
	for _, src := range sources {
		if src.Path == "" {
			continue
		}
		if src.IsDir {
			w.HasDirectory = true
			dirFiles := 0
			_ = filepath.WalkDir(src.Path, func(_ string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				if dirFiles >= inspectDirMaxFileCount {
					return fs.SkipAll
				}
				info, ierr := d.Info()
				if ierr != nil || !info.Mode().IsRegular() {
					return nil
				}
				sz := info.Size()
				w.FileCount++
				dirFiles++
				w.TotalBytes += sz
				if sz > w.MaxFileBytes {
					w.MaxFileBytes = sz
				}
				return nil
			})
			if dirFiles == 0 && src.FallbackSize > 0 {
				w.FileCount++
				w.TotalBytes += src.FallbackSize
				if src.FallbackSize > w.MaxFileBytes {
					w.MaxFileBytes = src.FallbackSize
				}
			}
			continue
		}

		sz := src.FallbackSize
		if info, err := os.Stat(src.Path); err == nil && info.Mode().IsRegular() {
			sz = info.Size()
		}
		w.FileCount++
		if sz > 0 {
			w.TotalBytes += sz
			if sz > w.MaxFileBytes {
				w.MaxFileBytes = sz
			}
		}
	}
	if w.FileCount > 0 {
		w.AvgFileBytes = w.TotalBytes / int64(w.FileCount)
	}
	return w
}

// AdaptConfig 依據本次任務實際檔案數量與大小，全自動調整 rclone 傳輸參數與併發度。
// 永遠保留使用者設定的限速（BWLimit）、配置模式與衝突策略，且僅使用全後端通用的安全旗標。
func AdaptConfig(base Config, w UploadWorkload) (Config, AdaptiveProfile) {
	cfg := base
	baseTransfers := cfg.Transfers
	if baseTransfers <= 0 {
		baseTransfers = 4
	}
	if baseTransfers > 16 {
		baseTransfers = 16
	}
	if w.FileCount > 0 && w.AvgFileBytes == 0 && w.TotalBytes > 0 {
		w.AvgFileBytes = w.TotalBytes / int64(w.FileCount)
	}

	profile := AdaptiveProfile{Workload: w}

	switch {
	case w.MaxFileBytes >= largeMaxFileThreshold || (w.FileCount > 0 && w.FileCount <= largeFewMaxCount && w.AvgFileBytes >= largeFewMinAvgBytes):
		// 少數大檔／超大單檔：壓低多檔併發避免互搶頻寬與撐爆記憶體，開啟單檔多線程與大緩衝並提高底層重試
		conc := baseTransfers
		if conc > 2 {
			conc = 2
		}
		if conc < 1 {
			conc = 1
		}
		cfg.Transfers = conc
		cfg.Checkers = 4
		cfg.BufferSize = "32M"
		cfg.DisableMultiThread = false
		cfg.MultiThreadStreams = 4
		cfg.MultiThreadCutoff = "64M"
		cfg.LowLevelRetries = 15
		cfg.NoTraverse = w.FileCount <= 10
		profile.Name = "large_files"
		profile.Label = "少數大檔"
		profile.Concurrency = conc

	case w.FileCount >= manySmallMinCount && w.AvgFileBytes < manySmallMaxAvgBytes:
		// 大量小檔（相冊／圖集／解壓小圖包）：適度拉高併發與檢查數、關閉無意義多線程、縮小單連線緩衝防 OOM
		conc := baseTransfers
		if conc < 8 {
			conc = 8
		}
		if conc > 12 {
			conc = 12
		}
		cfg.Transfers = conc
		cfg.Checkers = 12
		cfg.BufferSize = "4M"
		cfg.DisableMultiThread = true
		cfg.MultiThreadStreams = 0
		cfg.MultiThreadCutoff = ""
		cfg.LowLevelRetries = 10
		cfg.NoTraverse = !w.HasDirectory
		profile.Name = "many_small"
		profile.Label = "大量小檔"
		profile.Concurrency = conc

	case w.FileCount >= mediumBatchMinCount && w.AvgFileBytes >= manySmallMaxAvgBytes:
		// 中等批量（多部中型影片／檔案）：平衡併發與緩衝，適度啟用 2 線程大檔分流
		conc := baseTransfers
		if conc < 4 {
			conc = 4
		}
		if conc > 6 {
			conc = 6
		}
		cfg.Transfers = conc
		cfg.Checkers = 8
		cfg.BufferSize = "16M"
		cfg.DisableMultiThread = false
		cfg.MultiThreadStreams = 2
		cfg.MultiThreadCutoff = "64M"
		cfg.LowLevelRetries = 10
		cfg.NoTraverse = false
		profile.Name = "medium_batch"
		profile.Label = "中等批量"
		profile.Concurrency = conc

	default:
		// 常規傳輸（少量一般檔案）
		cfg.Transfers = baseTransfers
		cfg.Checkers = 4
		cfg.BufferSize = "8M"
		if w.MaxFileBytes < 64*miB {
			cfg.DisableMultiThread = true
			cfg.MultiThreadStreams = 0
			cfg.MultiThreadCutoff = ""
		} else {
			cfg.DisableMultiThread = false
			cfg.MultiThreadStreams = 2
			cfg.MultiThreadCutoff = "64M"
		}
		cfg.LowLevelRetries = 10
		cfg.NoTraverse = !w.HasDirectory && w.FileCount <= 10
		profile.Name = "standard"
		profile.Label = "常規傳輸"
		profile.Concurrency = baseTransfers
	}

	// 併發不超過實際項目數（無目錄時避免開多餘空閒上限）
	if !w.HasDirectory && w.FileCount > 0 && profile.Concurrency > w.FileCount {
		profile.Concurrency = w.FileCount
	}
	if profile.Concurrency < 1 {
		profile.Concurrency = 1
	}
	return cfg, profile
}

// TuneForSingleFile 在任務級自適應基礎上，對個別單檔 copyto 做精細調整
// （例如大檔任務中夾帶的數 KB 縮圖／小檔不需開多線程與 32M 緩衝）。
func TuneForSingleFile(taskCfg Config, fileSize int64) Config {
	cfg := taskCfg
	cfg.Transfers = 1
	cfg.NoTraverse = true
	if fileSize > 0 && fileSize < 16*miB {
		cfg.DisableMultiThread = true
		cfg.MultiThreadStreams = 0
		cfg.MultiThreadCutoff = ""
		cfg.BufferSize = "4M"
	}
	return cfg
}
