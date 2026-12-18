package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeFakeRclone 產出一個「忽略所有參數、以指定退出碼結束」的假 rclone
// （Windows 用 .bat、其餘用 shell 腳本），用於真實執行 upload() 的退出碼分支。
func writeFakeRclone(t *testing.T, dir, code string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, "fake-rclone.bat")
		if err := os.WriteFile(p, []byte("@echo off\r\nexit "+code+"\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := filepath.Join(dir, "fake-rclone.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit " + code + "\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// exit 9（--error-on-no-transfer 觸發：目標已存在全部檔案、零傳輸）應視為
// 冪等成功——「上傳實際成功但結算失敗後的重試」正是靠這條路徑完成。
func TestUploadExit9IsIdempotentSuccess(t *testing.T) {
	fake := writeFakeRclone(t, t.TempDir(), "9")
	client, err := NewClient(Config{Path: fake})
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.CopyTo(context.Background(), "src", "r:dst", nil)
	if err != nil {
		t.Fatalf("exit 9 應視為冪等成功，得 %v", err)
	}
	if res == nil {
		t.Fatal("應返回 UploadResult")
	}
}

// 其餘退出碼（如 2 = 一般錯誤）仍為失敗，且 ExitError.Exit 保留退出碼。
func TestUploadOtherExitStillFails(t *testing.T) {
	fake := writeFakeRclone(t, t.TempDir(), "2")
	client, err := NewClient(Config{Path: fake})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CopyTo(context.Background(), "src", "r:dst", nil)
	if err == nil {
		t.Fatal("exit 2 應為失敗")
	}
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("應為 ExitError，得 %T: %v", err, err)
	}
	if ee.Exit != 2 {
		t.Errorf("ExitError.Exit 應為 2，得 %d", ee.Exit)
	}
}
