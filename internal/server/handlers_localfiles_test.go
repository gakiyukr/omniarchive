package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/service"
)

func newLocalFilesServer(t *testing.T) (*Server, *database.DB, string) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "localfiles-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	root := t.TempDir()
	cfg.Paths.Files = root
	cfg.Paths.Downloads = filepath.Join(root, "downloads")
	cfg.Paths.Extract = filepath.Join(root, "extract")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var key [32]byte
	return &Server{
		cfg:        cfg,
		log:        log,
		db:         db,
		credStore:  service.NewCredentialStore(db, key, cfg.Telegram),
		localFiles: service.NewLocalFileService(db, log, cfg.Paths.Files, cfg.Paths.Downloads, cfg.Paths.Extract),
	}, db, root
}

func seedLocalFile(t *testing.T, db *database.DB, path, status string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, upload_status, remote_name, remote_path, ref_count, created_at, updated_at)
		VALUES (?, 'hash', ?, 7, ?, ?, 'cloud', 'cloud:archive/media/a', 1, 1, 1)`,
		filepath.Base(path), filepath.Base(path), path, status); err != nil {
		t.Fatal(err)
	}
}

func postCleanup(t *testing.T, s *Server, body map[string]any) (int, service.CleanupResult) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/local-files/cleanup", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	s.handleLocalFilesCleanup(rec, req)
	var res service.CleanupResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, res
}

// 未帶 confirm 的清理請求必須被拒絕，且不能動到任何檔案。
func TestLocalFilesAPIRejectsUnconfirmedCleanup(t *testing.T) {
	s, db, root := newLocalFilesServer(t)
	p := filepath.Join(root, "a.mp4")
	if err := os.WriteFile(p, []byte("1234567"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedLocalFile(t, db, p, "uploaded")

	code, _ := postCleanup(t, s, map[string]any{})
	if code != http.StatusBadRequest {
		t.Errorf("未確認應回 400，得 %d", code)
	}
	if _, err := os.Stat(p); err != nil {
		t.Error("未確認時檔案不應被刪除")
	}

	// dry-run 不需要 confirm，但仍不刪除
	code, res := postCleanup(t, s, map[string]any{"dry_run": true})
	if code != http.StatusOK || res.Deleted != 0 || len(res.Candidates) != 1 {
		t.Errorf("預覽應回 200 且不刪除，得 %d / %+v", code, res)
	}
	if _, err := os.Stat(p); err != nil {
		t.Error("預覽不應刪除檔案")
	}
}

// 明確確認後只刪除已上傳檔案，未上傳的保留。
func TestLocalFilesAPIConfirmDeletesOnlyUploaded(t *testing.T) {
	s, db, root := newLocalFilesServer(t)
	uploaded := filepath.Join(root, "a.mp4")
	notUploaded := filepath.Join(root, "b.mp4")
	for _, p := range []string{uploaded, notUploaded} {
		if err := os.WriteFile(p, []byte("1234567"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seedLocalFile(t, db, uploaded, "uploaded")
	seedLocalFile(t, db, notUploaded, "none")

	req := httptest.NewRequest(http.MethodGet, "/api/local-files", nil)
	rec := httptest.NewRecorder()
	s.handleLocalFilesList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("列表應回 200，得 %d", rec.Code)
	}
	var list service.LocalFileList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 2 || list.DeletableCount != 1 {
		t.Errorf("列表統計錯誤，得 %+v", list)
	}

	code, res := postCleanup(t, s, map[string]any{"confirm": true})
	if code != http.StatusOK || res.Deleted != 1 {
		t.Errorf("確認後應刪除 1 個，得 %d / %+v", code, res)
	}
	if _, err := os.Stat(uploaded); !os.IsNotExist(err) {
		t.Error("已上傳檔案應被刪除")
	}
	if _, err := os.Stat(notUploaded); err != nil {
		t.Error("未上傳檔案必須保留")
	}
}
