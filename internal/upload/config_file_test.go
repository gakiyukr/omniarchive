package upload

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndRenderPreservesCommentsAndRedactsSecrets(t *testing.T) {
	raw := `# 全局備註
[R2]
type = s3
provider = Cloudflare
access_key_id = AKIA_DEMO
secret_access_key = SUPER_SECRET_VALUE
endpoint = https://demo.r2.cloudflarestorage.com

[pikpak]
type = pikpak
user = alice@example.com
pass = OBSCURED_PASS_VALUE
`
	doc, err := ParseConfigINI(raw)
	if err != nil {
		t.Fatalf("ParseConfigINI 失敗: %v", err)
	}
	views := doc.ListViews()
	if len(views) != 2 {
		t.Fatalf("預期 2 個 Remote，得 %d", len(views))
	}
	if views[0].Name != "R2" || views[0].Type != "s3" {
		t.Fatalf("第 1 個 Remote 異常: %+v", views[0])
	}
	for _, f := range views[0].Fields {
		if f.Key == "secret_access_key" {
			if !f.Sensitive || !f.HasValue || f.Value != "" {
				t.Errorf("secret_access_key 應脫敏且標記 has_value: %+v", f)
			}
		}
		if f.Key == "provider" && f.Value != "Cloudflare" {
			t.Errorf("非敏感欄位 provider 應保留值，得 %+v", f)
		}
	}
	for _, f := range views[1].Fields {
		if f.Key == "pass" {
			if !f.Sensitive || !f.Obscure || !f.HasValue || f.Value != "" {
				t.Errorf("pass 應標記 sensitive+obscure 且脫敏: %+v", f)
			}
		}
	}

	rendered := doc.Render()
	if !strings.Contains(rendered, "# 全局備註") {
		t.Errorf("Render 應保留註解，得:\n%s", rendered)
	}
	if !strings.Contains(rendered, "secret_access_key = SUPER_SECRET_VALUE") {
		t.Errorf("Render 應保留既有密鑰，得:\n%s", rendered)
	}
}

func TestParseConfigINIRejectsEncryptedAndMalformed(t *testing.T) {
	if _, err := ParseConfigINI("# Encrypted rclone configuration File\nRCLONE_ENCRYPT_V0:\nabcdef"); !errors.Is(err, ErrEncryptedConfig) {
		t.Fatalf("加密配置應回傳 ErrEncryptedConfig，得 %v", err)
	}
	cases := []string{
		"orphan = 1\n",
		"[-flag]\ntype = s3\n",
		"[bad:name]\ntype = s3\n",
		"[dup]\ntype = s3\n[dup]\ntype = ftp\n",
		"[ok]\nno_equals_line\n",
	}
	for _, in := range cases {
		if _, err := ParseConfigINI(in); err == nil {
			t.Errorf("非法 INI 應被拒絕: %q", in)
		}
	}
}

func TestUpsertRenameKeepSecretsAndDelete(t *testing.T) {
	doc, err := ParseConfigINI("[R2]\ntype = s3\nprovider = Cloudflare\nsecret_access_key = KEEP_ME\n")
	if err != nil {
		t.Fatal(err)
	}

	// 防換行 INI 注入
	if err := doc.UpsertRemote("R2", "R2", "s3", []ConfigField{
		{Key: "endpoint", Value: "https://a\n[evil]\ntype = local"},
	}, nil); err == nil {
		t.Fatal("含換行的欄位值必須被拒絕")
	}

	// 更新並改名，同時保留未重填的敏感鍵
	if err := doc.UpsertRemote("R2", "R2-Prod", "s3", []ConfigField{
		{Key: "provider", Value: "Cloudflare"},
		{Key: "endpoint", Value: "https://new.example.com"},
		{Key: "secret_access_key", Value: ""},
	}, map[string]bool{"secret_access_key": true}); err != nil {
		t.Fatalf("UpsertRemote 更新失敗: %v", err)
	}

	rendered := doc.Render()
	if strings.Contains(rendered, "[R2]\n") || !strings.Contains(rendered, "[R2-Prod]\n") {
		t.Errorf("改名未生效:\n%s", rendered)
	}
	if !strings.Contains(rendered, "secret_access_key = KEEP_ME") {
		t.Errorf("keepSecrets 應保留原密鑰:\n%s", rendered)
	}
	if !strings.Contains(rendered, "endpoint = https://new.example.com") {
		t.Errorf("新 endpoint 未寫入:\n%s", rendered)
	}

	// 刪除
	if err := doc.DeleteRemote("R2-Prod"); err != nil {
		t.Fatalf("DeleteRemote 失敗: %v", err)
	}
	if err := doc.DeleteRemote("R2-Prod"); !errors.Is(err, ErrRemoteNotFound) {
		t.Errorf("重複刪除應回 ErrRemoteNotFound，得 %v", err)
	}
}

func TestSaveConfigFileCreatesBackupAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rclone.conf")

	v1 := "[one]\ntype = s3\n"
	if err := SaveConfigFile(path, v1); err != nil {
		t.Fatalf("首次寫入失敗: %v", err)
	}
	v2 := "[two]\ntype = webdav\nurl = https://dav.example.com\n"
	if err := SaveConfigFile(path, v2); err != nil {
		t.Fatalf("第二次寫入失敗: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil || string(got) != v2 {
		t.Fatalf("主配置內容不符: err=%v got=%q", err, string(got))
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil || string(bak) != v1 {
		t.Fatalf("備份檔應保留舊版本: err=%v bak=%q", err, string(bak))
	}
}
