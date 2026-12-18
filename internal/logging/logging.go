// Package logging 提供 slog 結構化日誌裝配：JSON 格式，同時輸出 stdout 與日誌檔。
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Options 控制日誌輸出。
type Options struct {
	Level    string // debug|info|warn|error（空 = info）
	FilePath string // 空 = 僅輸出 stdout
}

// New 建立根 logger；回傳的 closer 需在程式結束時關閉（App.Close 統一處理）。
func New(opt Options) (*slog.Logger, io.Closer, error) {
	level, err := parseLevel(opt.Level)
	if err != nil {
		return nil, nil, err
	}

	writers := []io.Writer{os.Stdout}
	closer := io.NopCloser(nil)
	if opt.FilePath != "" {
		if err := os.MkdirAll(filepath.Dir(opt.FilePath), 0o750); err != nil {
			return nil, nil, fmt.Errorf("建立日誌目錄失敗: %w", err)
		}
		// 追加模式開啟日誌檔；0o600 適用 Linux 部署，Windows 忽略
		f, err := os.OpenFile(opt.FilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("開啟日誌檔失敗: %w", err)
		}
		writers = append(writers, f)
		closer = f
	}

	h := slog.NewJSONHandler(io.MultiWriter(writers...), &slog.HandlerOptions{Level: level})
	return slog.New(h), closer, nil
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("無效的日誌等級 %q（支援 debug|info|warn|error）", s)
	}
}
