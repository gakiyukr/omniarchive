package tasks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCreateTelegraph 驗證任務與項目落庫：圖片序號、source_url、media_key、
// 資料夾名必填、指紋去重。
func TestCreateTelegraph(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()

	task, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "demo-01-01",
		PageURL:  "https://telegra.ph/demo-01-01",
		Title:    "Demo Page",
		Images: []TelegraphImage{
			{URL: "https://telegra.ph/file/a.jpg", FileName: "a.jpg"},
			{URL: "https://telegra.ph/file/b.png"},
		},
		Config: Config{DestName: "demo"},
	})
	if err != nil {
		t.Fatalf("CreateTelegraph 失敗: %v", err)
	}
	if task.Type != TypeTelegraph {
		t.Errorf("任務類型應為 telegraph，得 %s", task.Type)
	}
	if task.PeerType != "telegraph" || task.PeerID != 0 {
		t.Errorf("peer 應為 telegraph:0，得 %s:%d", task.PeerType, task.PeerID)
	}
	if task.TotalItems != 2 {
		t.Errorf("total_items = %d，want 2", task.TotalItems)
	}
	if !strings.Contains(task.Title, "Demo Page") {
		t.Errorf("標題應含頁面標題，得 %q", task.Title)
	}

	items, err := svc.Items(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d，want 2", len(items))
	}
	if items[0].SourceURL != "https://telegra.ph/file/a.jpg" {
		t.Errorf("source_url 未落庫：%+v", items[0])
	}
	if items[0].FileName != "001-a.jpg" || items[1].FileName != "002-b.png" {
		t.Errorf("檔名應帶序號前綴，得 %q / %q", items[0].FileName, items[1].FileName)
	}
	if items[0].MediaKey == "" || items[0].MediaKey == items[1].MediaKey {
		t.Errorf("media_key 應存在且互不相同：%q / %q", items[0].MediaKey, items[1].MediaKey)
	}
	if items[0].Status != ItemPending {
		t.Errorf("新項目應為 pending，得 %s", items[0].Status)
	}

	// 相同頁面 + 相同資料夾 → 重複任務
	_, err = svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "demo-01-01",
		Images:   []TelegraphImage{{URL: "https://telegra.ph/file/a.jpg"}, {URL: "https://telegra.ph/file/b.png"}},
		Config:   Config{DestName: "demo"},
	})
	if !errors.Is(err, ErrDuplicate) {
		t.Errorf("重複頁面應回 ErrDuplicate，得 %v", err)
	}

	// 換資料夾名後可再建（指紋含資料夾名）
	if _, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "demo-01-01",
		Images:   []TelegraphImage{{URL: "https://telegra.ph/file/a.jpg"}},
		Config:   Config{DestName: "demo-2"},
	}); err != nil {
		t.Errorf("不同資料夾名應允許建立，得 %v", err)
	}

	// 缺資料夾名 → 拒絕（否則會落到 <downloads>/<task_id>/ 並在上傳時平鋪）
	if _, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "demo-01-01",
		Images:   []TelegraphImage{{URL: "https://telegra.ph/file/a.jpg"}},
	}); err == nil {
		t.Error("缺少資料夾名應報錯")
	}

	// 無圖片 → ErrNoItems
	if _, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "empty", Config: Config{DestName: "x"},
	}); !errors.Is(err, ErrNoItems) {
		t.Errorf("無圖片應回 ErrNoItems，得 %v", err)
	}
}

// TestTelegraphDownloadWritesFiles 驗證 HTTP 下載全流程：落檔、大小回填、
// files 登記、任務完成。
func TestTelegraphDownloadWritesFiles(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()

	payloads := map[string]string{
		"/file/a.jpg":  "content-a",
		"/file/b.jpg":  "content-bb",
		"/image/noext": "content-c", // URL 無副檔名：依 Content-Type 補 .png
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := payloads[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/image/noext" {
			w.Header().Set("Content-Type", "image/png")
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	filesDir := t.TempDir()
	task, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "demo",
		Images: []TelegraphImage{
			{URL: srv.URL + "/file/a.jpg"},
			{URL: srv.URL + "/file/b.jpg"},
			{URL: srv.URL + "/image/noext"},
		},
		Config: Config{DestName: "demo-folder"},
	})
	if err != nil {
		t.Fatalf("CreateTelegraph 失敗: %v", err)
	}

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           t.TempDir(),
		ExtractDir:        t.TempDir(),
		FilesDir:          filesDir,
		AllowedImageHosts: []string{"127.0.0.1"}, // httptest 本地伺服器
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	got, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusCompleted {
		t.Errorf("任務狀態 = %s，want completed（error=%s）", got.Status, got.Error)
	}
	wantBytes := int64(len("content-a") + len("content-bb") + len("content-c"))
	if got.TotalBytes != wantBytes {
		t.Errorf("total_bytes = %d，want %d", got.TotalBytes, wantBytes)
	}

	dir := filepath.Join(filesDir, "demo-folder")
	for name, want := range map[string]string{
		"001-a.jpg":     "content-a",
		"002-b.jpg":     "content-bb",
		"003-noext.png": "content-c",
	} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("讀取 %s 失敗: %v", name, err)
		}
		if string(b) != want {
			t.Errorf("%s 內容 = %q，want %q", name, b, want)
		}
	}

	var registered int
	if err := db.QueryRow("SELECT COUNT(*) FROM files WHERE media_key LIKE 'telegraph:%'").Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if registered != 3 {
		t.Errorf("files 應登記 3 筆，得 %d", registered)
	}

	items, _ := svc.Items(ctx, task.ID, "")
	for _, it := range items {
		if it.Status != ItemDone {
			t.Errorf("項目 #%d 狀態 = %s，want done", it.ID, it.Status)
		}
		if it.FileSize == 0 {
			t.Errorf("項目 #%d 未回填 file_size", it.ID)
		}
	}
	// 無副檔名 URL 補上 .png 後，item 的檔名也要同步（UI 顯示實際落地名）
	if items[2].FileName != "003-noext.png" {
		t.Errorf("item 檔名應為 003-noext.png，得 %q", items[2].FileName)
	}
}

// TestTelegraphDownloadResumesPart 驗證 .part 續傳：既有前綴 + Range 206 →
// 檔案內容完整，且伺服器確實收到 Range 標頭。
func TestTelegraphDownloadResumesPart(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()

	const full = "0123456789"
	var sawRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRange = r.Header.Get("Range")
		if sawRange == "bytes=4-" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 4-%d/%d", len(full)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(full[4:]))
			return
		}
		_, _ = w.Write([]byte(full))
	}))
	defer srv.Close()

	tempDir := t.TempDir()
	filesDir := t.TempDir()
	task, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "resume",
		Images:   []TelegraphImage{{URL: srv.URL + "/file/r.jpg"}},
		Config:   Config{DestName: "resume"},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items 取得失敗: %v / %d", err, len(items))
	}

	// 模擬上次中斷留下的 .part（前 4 位元組）
	partDir := filepath.Join(tempDir, fmt.Sprintf("%d", task.ID))
	if err := os.MkdirAll(partDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partDir, fmt.Sprintf("%d.part", items[0].ID)), []byte(full[:4]), 0o640); err != nil {
		t.Fatal(err)
	}

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           tempDir,
		ExtractDir:        t.TempDir(),
		FilesDir:          filesDir,
		AllowedImageHosts: []string{"127.0.0.1"}, // httptest 本地伺服器
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	if sawRange != "bytes=4-" {
		t.Errorf("續傳應帶 Range: bytes=4-，得 %q", sawRange)
	}
	b, err := os.ReadFile(filepath.Join(filesDir, "resume", "001-r.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != full {
		t.Errorf("續傳後內容 = %q，want %q", b, full)
	}
}

// TestTelegraphDownloadHTTPErrorMarksFailed 驗證單項 404 → failed_dl，任務失敗，
// 其他項目不受影響（逐項容錯）。
func TestTelegraphDownloadHTTPErrorMarksFailed(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/file/ok.jpg" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	task, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "err",
		Images: []TelegraphImage{
			{URL: srv.URL + "/file/ok.jpg"},
			{URL: srv.URL + "/file/missing.jpg"},
		},
		Config: Config{DestName: "err"},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           t.TempDir(),
		ExtractDir:        t.TempDir(),
		FilesDir:          t.TempDir(),
		AllowedImageHosts: []string{"127.0.0.1"}, // httptest 本地伺服器
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusFailed {
		t.Errorf("有失敗項目時任務應 failed，得 %s", got.Status)
	}
	items, _ := svc.Items(ctx, task.ID, "")
	if items[0].Status != ItemDone {
		t.Errorf("成功的項目應 done，得 %s", items[0].Status)
	}
	if items[1].Status != ItemFailedDL {
		t.Errorf("404 項目應 failed_dl，得 %s", items[1].Status)
	}
	if !strings.Contains(items[1].Error, "404") {
		t.Errorf("錯誤訊息應含 404，得 %q", items[1].Error)
	}
}

func TestTelegraphHTTPClientRejectsDisallowedRedirect(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           t.TempDir(),
		ExtractDir:        t.TempDir(),
		FilesDir:          t.TempDir(),
		AllowedImageHosts: []string{"127.0.0.1"},
	})
	resp, err := w.httpc.Get(srv.URL + "/redirect.jpg")
	if err == nil {
		resp.Body.Close()
		t.Fatal("應拒絕重新導向至未允許的內網位址")
	}
	if !strings.Contains(err.Error(), "拒絕重新導向") {
		t.Errorf("錯誤訊息應說明拒絕重新導向，得 %v", err)
	}
}

func TestFetchToPartCumulativeResumeLimit(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789")) // 10 bytes，加上既有 part 將超過 32 MiB
	}))
	defer srv.Close()

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           t.TempDir(),
		ExtractDir:        t.TempDir(),
		FilesDir:          t.TempDir(),
		AllowedImageHosts: []string{"127.0.0.1"},
	})
	partPath := filepath.Join(t.TempDir(), "resume.part")
	// 先寫入 maxTelegraphImageBytes - 5 bytes
	f, err := os.Create(partPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxTelegraphImageBytes - 5); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	_, _, err = w.fetchToPart(ctx, Config{}, Item{ID: 1, SourceURL: srv.URL + "/big.jpg"}, partPath, maxTelegraphImageBytes-5)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Errorf("多次續傳總大小超過 32 MiB 時應報上限錯誤，得 %v", err)
	}
}
