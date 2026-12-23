package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newTestService 建立測試資料庫任務服務，並預置一個聊天與若干消息。
func newTestService(t *testing.T) (*Service, *database.DB) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 預置聊天（channel 型含 access_hash）與 3 條媒體消息
	now := int64(1700000000000)
	for _, c := range []struct {
		typ  string
		id   int64
		hash *int64
	}{{"channel", 100, ptr64(42)}} {
		if _, err := db.Exec(`INSERT INTO chats
			(peer_type, peer_id, title, access_hash, created_at, updated_at)
			VALUES (?, ?, '測試聊天', ?, ?, ?)`, c.typ, c.id, c.hash, now, now); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []int64{1001, 1002, 1003} {
		if _, err := db.Exec(`INSERT INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, mime_type, media_key, created_at)
			VALUES ('channel', 100, ?, ?, '說明', 'photo', ?, ?, 'image/jpeg', ?, ?)`,
			id, now+int64(i), "img"+string(rune('A'+i))+".jpg", 1024*(i+1),
			"photo:9000"+string(rune('0'+i)), now); err != nil {
			t.Fatal(err)
		}
	}
	return NewService(db), db
}

func ptr64(v int64) *int64 { return &v }

func TestCreateAndFingerprint(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type:       TypeMediaDownload,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1003, 1001}, // 故意亂序：fingerprint 應規範化
	})
	if err != nil {
		t.Fatalf("建立任務失敗: %v", err)
	}
	if task.Status != StatusPending {
		t.Errorf("新任務應為 pending，得 %s", task.Status)
	}
	if task.TotalItems != 2 {
		t.Errorf("應有 2 個項目，得 %d", task.TotalItems)
	}

	// 相同內容（順序無關）→ ErrDuplicate
	_, err = svc.Create(ctx, CreateParams{
		Type:       TypeMediaDownload,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1001, 1003},
	})
	if err != ErrDuplicate {
		t.Fatalf("重複任務應回 ErrDuplicate，得 %v", err)
	}

	// 不同內容 → 允許
	if _, err := svc.Create(ctx, CreateParams{
		Type:       TypeMediaDownload,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1002},
	}); err != nil {
		t.Fatalf("不同內容應允許建立: %v", err)
	}
}

func TestCreateMediaKeyDedup(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	// 預置 files：media_key photo:90000（消息 1001 的 key）已登記且磁碟檔案實際存在
	existingPath := filepath.Join(t.TempDir(), "exists.jpg")
	if err := os.WriteFile(existingPath, []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('photo:90000', 'deadbeef', 'imgA.jpg', 1024, ?, 0, 1, 1)`, existingPath); err != nil {
		t.Fatal(err)
	}

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002},
	})
	if err != nil {
		t.Fatal(err)
	}

	items, err := svc.Items(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	byMsg := map[int64]Item{}
	for _, it := range items {
		byMsg[it.MessageID] = it
	}

	// 1001 的 media_key 已登記 → skipped(duplicate)；1002 正常 pending
	if got := byMsg[1001]; got.Status != ItemSkipped || got.SkipReason != "duplicate" {
		t.Errorf("1001 應 skipped(duplicate)，得 %s/%s", got.Status, got.SkipReason)
	}
	if got := byMsg[1002]; got.Status != ItemPending {
		t.Errorf("1002 應 pending，得 %s", got.Status)
	}

	// ref_count 應 +1
	var refCount int
	if err := db.QueryRow("SELECT ref_count FROM files WHERE media_key='photo:90000'").Scan(&refCount); err != nil {
		t.Fatal(err)
	}
	if refCount != 1 {
		t.Errorf("去重引用後 ref_count 應為 1，得 %d", refCount)
	}
}

func TestRetryRuleR1(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002, 1003},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}

	// 模擬執行結果：1001 done、1002 failed_dl、1003 downloaded（等上傳語意）
	set := map[int64]ItemStatus{1001: ItemDone, 1002: ItemFailedDL, 1003: ItemDownloaded}
	items, _ := svc.Items(ctx, task.ID, "")
	for _, it := range items {
		if _, err := svc.db.Exec(`UPDATE task_items SET status = ? WHERE id = ?`,
			string(set[it.MessageID]), it.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.Transition(ctx, task.ID, StatusFailed, "1 個項目失敗"); err != nil {
		t.Fatal(err)
	}

	// retry：僅 failed_dl → pending；done / downloaded 一律保留
	if err := svc.Retry(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	items, _ = svc.Items(ctx, task.ID, "")
	for _, it := range items {
		switch it.MessageID {
		case 1001:
			if it.Status != ItemDone {
				t.Errorf("R1：done 項目不可重排，得 %s", it.Status)
			}
		case 1002:
			if it.Status != ItemPending {
				t.Errorf("R1：failed_dl 應回 pending，得 %s", it.Status)
			}
		case 1003:
			if it.Status != ItemDownloaded {
				t.Errorf("R1：downloaded 項目必須保留（上傳失敗不重下載），得 %s", it.Status)
			}
		}
	}

	t2, _ := svc.Get(ctx, task.ID)
	if t2.Status != StatusPending {
		t.Errorf("retry 後任務應為 pending，得 %s", t2.Status)
	}
	if t2.Attempts != 1 {
		t.Errorf("retry 應累加 attempts，得 %d", t2.Attempts)
	}
}

// 項目 attempts 是「重試次數」，不可被每次進度更新灌水。
// 單筆上傳重試只重排指定項目，不應把任務內其他失敗項一起重跑。
func TestRetryUploadItemOnlyRequeuesOne(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002},
		Config: Config{TargetRemote: "r:path", AutoUpload: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, _ := svc.Items(ctx, task.ID, "")
	if len(items) != 2 {
		t.Fatalf("應有 2 個項目，得 %d", len(items))
	}
	for _, it := range items {
		if _, err := svc.db.Exec(`UPDATE task_items SET status='failed_up' WHERE id=?`, it.ID); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	var uploadID int64
	res, err := db.Exec(`INSERT INTO uploads
		(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
		VALUES (?, ?, 'r', 'r:path', 'failed', 10, 1, ?, ?)`, task.ID, items[0].ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	uploadID, _ = res.LastInsertId()

	if err := svc.Transition(ctx, task.ID, StatusUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusFailed, "upload failed"); err != nil {
		t.Fatal(err)
	}
	if err := svc.RetryUploadItem(ctx, uploadID); err != nil {
		t.Fatalf("RetryUploadItem 失敗: %v", err)
	}

	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusPending || got.Config.RetryItemID != items[0].ID {
		t.Errorf("任務應 pending 且標記 retry_item_id=%d，得 %s / %d",
			items[0].ID, got.Status, got.Config.RetryItemID)
	}
	after, _ := svc.Items(ctx, task.ID, "")
	for _, it := range after {
		want := ItemStatus("failed_up")
		if it.ID == items[0].ID {
			want = ItemUploading
		}
		if it.Status != want {
			t.Errorf("項目 %d 狀態 = %s，want %s", it.ID, it.Status, want)
		}
	}

	// 任務整體重試應清除標記，讓兩個失敗項都能重跑
	if err := svc.Transition(ctx, task.ID, StatusUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusFailed, "still failed"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Retry(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.Get(ctx, task.ID)
	if got.Config.RetryItemID != 0 {
		t.Errorf("Retry 應清除 retry_item_id，得 %d", got.Config.RetryItemID)
	}
	after, _ = svc.Items(ctx, task.ID, "")
	for _, it := range after {
		if it.Status != ItemUploading {
			t.Errorf("整體 Retry 後項目 %d 應為 uploading，得 %s", it.ID, it.Status)
		}
	}
}

func TestItemAttemptsOnlyOnRetry(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, _ := svc.Items(ctx, task.ID, "")
	itemID := items[0].ID

	// 模擬一次下載的多次進度更新與結算
	for _, st := range []ItemStatus{ItemDownloading, ItemDownloading, ItemDownloading, ItemDone} {
		if err := svc.UpdateItem(ctx, itemID, ItemUpdate{Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	items, _ = svc.Items(ctx, task.ID, "")
	if items[0].Attempts != 0 {
		t.Errorf("進度更新不應累加 attempts，得 %d", items[0].Attempts)
	}

	// 真正重試才 +1
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateItem(ctx, itemID, ItemUpdate{Status: ItemFailedDL}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusFailed, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Retry(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	items, _ = svc.Items(ctx, task.ID, "")
	if items[0].Attempts != 1 {
		t.Errorf("Retry 應累加 attempts 一次，得 %d", items[0].Attempts)
	}
}

func TestRecoverForRestart(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002, 1003},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}

	// crash 殘留：1001 downloading（中途）、1002 done、1003 pending
	items, _ := svc.Items(ctx, task.ID, "")
	states := map[int64]ItemStatus{1001: ItemDownloading, 1002: ItemDone, 1003: ItemPending}
	for _, it := range items {
		if _, err := svc.db.Exec(`UPDATE task_items SET status = ? WHERE id = ?`,
			string(states[it.MessageID]), it.ID); err != nil {
			t.Fatal(err)
		}
	}

	n, err := svc.RecoverForRestart(ctx)
	if err != nil {
		t.Fatalf("RecoverForRestart 失敗: %v", err)
	}
	if n != 1 {
		t.Errorf("應有 1 個任務被恢復為 pending，得 %d", n)
	}

	items, _ = svc.Items(ctx, task.ID, "")
	for _, it := range items {
		if it.MessageID == 1001 && it.Status != ItemFailedDL {
			t.Errorf("crash 殘留的 downloading 應轉 failed_dl，得 %s", it.Status)
		}
	}
	t2, _ := svc.Get(ctx, task.ID)
	if t2.Status != StatusPending {
		t.Errorf("crash 後任務應為 pending，得 %s", t2.Status)
	}
}

func TestInferStartStatus(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002, 1003},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 全 pending → DOWNLOADING
	if got, err := svc.InferStartStatus(ctx, task.ID); err != nil || got != StatusDownloading {
		t.Errorf("全 pending 應推斷 DOWNLOADING，得 %s / %v", got, err)
	}

	// 部分到位（downloaded + done）→ 仍 DOWNLOADING（有未下載項）
	_, _ = svc.db.Exec(`UPDATE task_items SET status='downloaded' WHERE message_id=1001`)
	_, _ = svc.db.Exec(`UPDATE task_items SET status='done' WHERE message_id=1002`)
	if got, _ := svc.InferStartStatus(ctx, task.ID); got != StatusDownloading {
		t.Errorf("存在未下載項應推斷 DOWNLOADING，得 %s", got)
	}

	// 全部到位 → COMPLETED（R2：直接完成）
	_, _ = svc.db.Exec(`UPDATE task_items SET status='done' WHERE message_id=1003`)
	if got, _ := svc.InferStartStatus(ctx, task.ID); got != StatusCompleted {
		t.Errorf("全部到位應推斷 COMPLETED，得 %s", got)
	}
}

// 暫停／崩潰恢復後，項目可能全停在 'downloaded'／'extracted' 這類
// 「已到達位置」。若任務還設定了解壓或自動上傳，就不能誤判為已完成。
func TestInferStartStatusRespectsPendingPhases(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	// 自動上傳任務：項目全 downloaded 但尚未上傳 → UPLOADING
	uploadTask, err := svc.Create(ctx, CreateParams{
		Type:       TypeMediaDownload,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1001},
		Config:     Config{TargetRemote: "gdrive:backup", AutoUpload: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.db.Exec(`UPDATE task_items SET status='downloaded' WHERE task_id=?`, uploadTask.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.InferStartStatus(ctx, uploadTask.ID); err != nil || got != StatusUploading {
		t.Errorf("待上傳應推斷 UPLOADING，得 %s / %v", got, err)
	}

	// archive + 解壓任務：項目全 downloaded 但仍需解壓 → EXTRACTING
	archiveTask, err := svc.Create(ctx, CreateParams{
		Type:       TypeArchive,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1002},
		Config:     Config{Extract: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.db.Exec(`UPDATE task_items SET status='downloaded', media_type='archive' WHERE task_id=?`, archiveTask.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.InferStartStatus(ctx, archiveTask.ID); err != nil || got != StatusExtracting {
		t.Errorf("待解壓應推斷 EXTRACTING，得 %s / %v", got, err)
	}
}

func TestFingerprintNormalization(t *testing.T) {
	a := fingerprint(TypeMediaDownload, "channel:100", []int64{3, 1, 2}, "")
	b := fingerprint(TypeMediaDownload, "channel:100", []int64{1, 2, 3}, "")
	c := fingerprint(TypeMediaDownload, "channel:100", []int64{1, 2}, "")
	d := fingerprint(TypeArchive, "channel:100", []int64{3, 1, 2}, "")
	if a != b {
		t.Error("同集合不同順序的指紋應相同")
	}
	if a == c {
		t.Error("不同集合的指紋應不同")
	}
	if a == d {
		t.Error("不同任務類型的指紋應不同")
	}
}

func TestPauseResumeCancelFlow(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}

	// pause → phase 保留 → resume 必須回 pending（讓 Scheduler/Claim 能接手）
	if err := svc.Pause(ctx, task.ID); err != nil {
		t.Fatalf("pause 失敗: %v", err)
	}
	t1, _ := svc.Get(ctx, task.ID)
	if t1.Status != StatusPaused || t1.Phase != "downloading" {
		t.Errorf("暫停後應為 paused/downloading，得 %s/%s", t1.Status, t1.Phase)
	}
	if err := svc.Resume(ctx, task.ID); err != nil {
		t.Fatalf("resume 失敗: %v", err)
	}
	t2, _ := svc.Get(ctx, task.ID)
	if t2.Status != StatusPending {
		t.Errorf("恢復後應為 pending（而非活動狀態，否則無 worker 分派），得 %s", t2.Status)
	}
	// Claim 應能領取並推斷回 downloading
	start, claimed, err := svc.Claim(ctx, task.ID)
	if err != nil || !claimed || start != StatusDownloading {
		t.Errorf("resume 後 Claim 應成功並推斷 downloading，得 %s/%v/%v", start, claimed, err)
	}

	// cancel（活動狀態允許）→ cancel 後 retry 允許
	if err := svc.Cancel(ctx, task.ID); err != nil {
		t.Fatalf("cancel 失敗: %v", err)
	}
	if err := svc.Retry(ctx, task.ID); err != nil {
		t.Fatalf("取消後 retry 應允許: %v", err)
	}
}

func TestSanitizeFileName(t *testing.T) {
	cases := map[string]string{
		"正常檔名.jpg":          "正常檔名.jpg",
		"bad/path:name.zip": "bad_path_name.zip",
		"..\\evil.txt":      ".._evil.txt",
		"\x01control":       "control",
		"trailing... ":      "trailing",
		"":                  "unnamed",
		"///":               "unnamed",
	}
	for in, want := range cases {
		if got := sanitizeFileName(in); got != want {
			t.Errorf("sanitize(%q) = %q，預期 %q", in, got, want)
		}
	}
}

func TestMediaKindsValid(t *testing.T) {
	for _, k := range []telegram.MediaKind{
		telegram.MediaPhoto, telegram.MediaVideo, telegram.MediaAnimation,
		telegram.MediaDocument, telegram.MediaAudio, telegram.MediaVideoNote,
		telegram.MediaSticker, telegram.MediaArchive,
	} {
		if !k.Valid() {
			t.Errorf("媒體類型 %s 應合法", k)
		}
	}
}

// seedChannelMessages 於測試庫預置一個 channel peer 與若干 photo 消息。
func seedChannelMessages(t *testing.T, db *database.DB, peerID int64, prefix string, ids []int64) {
	t.Helper()
	now := int64(1700000000000)
	if _, err := db.Exec(`INSERT INTO chats
		(peer_type, peer_id, title, access_hash, created_at, updated_at)
		VALUES ('channel', ?, '測試聊天', ?, ?, ?)`, peerID, ptr64(42), now, now); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if _, err := db.Exec(`INSERT INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, mime_type, media_key, created_at)
			VALUES ('channel', ?, ?, ?, '說明', 'photo', ?, ?, 'image/jpeg', ?, ?)`,
			peerID, id, now+int64(i),
			prefix+string(rune('A'+i))+".jpg", 1024*(i+1),
			fmt.Sprintf("photo:%s%d", prefix, id), now); err != nil {
			t.Fatal(err)
		}
	}
}

// 「訊息 + 評論區」單任務：Groups 混合兩個 peer，items 各自落自己的
// peer_type/peer_id；相同 groups（組間/組內順序無關）視為重複。
func TestCreateGroupsMixedPeers(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	// newTestService 已 seed channel:100（消息 1001-1003）；補討論群 channel:200
	seedChannelMessages(t, db, 200, "c", []int64{2001, 2002})

	task, err := svc.Create(ctx, CreateParams{
		Type:    TypeMediaDownload,
		PeerRef: "channel:100", // 主 peer（任務級顯示用）
		Groups: []CreateGroup{
			{PeerRef: "channel:100", MessageIDs: []int64{1001}},
			{PeerRef: "channel:200", MessageIDs: []int64{2002, 2001}},
		},
	})
	if err != nil {
		t.Fatalf("混合 peer 建立任務失敗: %v", err)
	}
	if task.TotalItems != 3 {
		t.Errorf("應有 3 個項目，得 %d", task.TotalItems)
	}
	if task.PeerType != "channel" || task.PeerID != 100 {
		t.Errorf("任務級 peer 應為主 peer channel:100，得 %s:%d", task.PeerType, task.PeerID)
	}

	items, err := svc.Items(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, it := range items {
		got[fmt.Sprintf("%s:%d#%d", it.PeerType, it.PeerID, it.MessageID)] = true
	}
	for _, want := range []string{"channel:100#1001", "channel:200#2001", "channel:200#2002"} {
		if !got[want] {
			t.Errorf("項目應含 %s，實得 %v", want, got)
		}
	}

	// 相同 groups（組順序與組內 ids 順序不同）→ 指紋相同 → ErrDuplicate
	_, err = svc.Create(ctx, CreateParams{
		Type:    TypeMediaDownload,
		PeerRef: "channel:100",
		Groups: []CreateGroup{
			{PeerRef: "channel:200", MessageIDs: []int64{2001, 2002}},
			{PeerRef: "channel:100", MessageIDs: []int64{1001}},
		},
	})
	if err != ErrDuplicate {
		t.Fatalf("相同 groups 應回 ErrDuplicate，得 %v", err)
	}
}

// Groups 每組都必須有 message_id；單組（無 Groups）行為與舊格式一致。
func TestCreateGroupsValidation(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100",
		Groups: []CreateGroup{{PeerRef: "channel:100", MessageIDs: nil}},
	}); err == nil {
		t.Error("缺 message_id 的組應拒絕")
	}

	// Groups 為空時 MessageIDs 必填（原語意）
	if _, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100",
	}); err == nil {
		t.Error("無 Groups 且無 message_ids 應拒絕")
	}
}

func TestRecordEventValidJSONWithEmoji(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.recordEvent(ctx, task.ID, StatusFailed, "表情🔥\n控制\x00字元", "")
	var payload string
	if err := db.QueryRow("SELECT payload FROM events WHERE task_id = ? ORDER BY id DESC LIMIT 1", task.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(payload)) {
		t.Fatalf("events.payload 應為合法 JSON，得 %q", payload)
	}
}

func TestRetryUploadItemIgnoresFailedDL(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001, 1002},
		Config: Config{AutoUpload: true, TargetRemote: "r:", DestName: "d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, _ := svc.Items(ctx, task.ID, "")
	if _, err := db.Exec("UPDATE task_items SET status = 'failed_dl' WHERE id = ?", items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE task_items SET status = 'failed_up' WHERE id = ?", items[1].ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	res, err := db.Exec(`INSERT INTO uploads
		(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
		VALUES (?, ?, 'r', 'r:d', 'failed', 10, 1, ?, ?)`, task.ID, items[1].ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	uploadID, _ := res.LastInsertId()
	if _, err := db.Exec("UPDATE tasks SET status = 'failed' WHERE id = ?", task.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.RetryUploadItem(ctx, uploadID); err != nil {
		t.Fatal(err)
	}
	startStatus, err := svc.InferStartStatus(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if startStatus != StatusUploading {
		t.Errorf("RetryUploadItem 應直接進入 uploading，不得重跑 failed_dl，得 %s", startStatus)
	}
}

// 回歸：Resume 限定的來源狀態必須是 paused。cancelled→pending 對 Retry
// 是合法轉移，若 Resume 只靠通用 Transition 驗證，競態時可能誤把已取消
// 任務復活；transition 的 onlyFrom 必須拒絕。
func TestResumeRestrictedSourceRejectsCancelled(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Cancel(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.transition(ctx, task.ID, StatusPaused, StatusPending, ""); err == nil {
		t.Fatal("僅允許 paused→pending 的轉移不可套用在 cancelled 任務上")
	}
	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusCancelled {
		t.Errorf("任務應維持 cancelled，得 %s", got.Status)
	}
}

// 回歸：舊版密碼候選耗盡被標為 skipped 且任務誤判 completed；Retry 應允許
// 這種 completed 任務把該項目重排回 downloaded 重新解壓，Claim 推斷 extracting。
func TestRetryLegacyPasswordExhaustedSkippedItem(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	if _, err := svc.db.ExecContext(ctx,
		`UPDATE tasks SET type='archive', status='completed', config='{"extract":true}' WHERE id=?`,
		task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.db.ExecContext(ctx, `UPDATE task_items SET
		status='skipped', skip_reason='password_candidates_exhausted', archive_format='zip'
		WHERE task_id=?`, task.ID); err != nil {
		t.Fatal(err)
	}

	if err := svc.Retry(ctx, task.ID); err != nil {
		t.Fatalf("舊版密碼耗盡 completed 任務應可 Retry: %v", err)
	}
	got, err := svc.Get(ctx, task.ID)
	if err != nil || got.Status != StatusPending {
		t.Fatalf("Retry 後任務應為 pending，得 %s (%v)", got.Status, err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("Items 失敗: %v / %d", err, len(items))
	}
	if items[0].Status != ItemDownloaded {
		t.Errorf("密碼耗盡的 skipped 項目應重排為 downloaded，得 %s", items[0].Status)
	}
	if items[0].Attempts != 1 {
		t.Errorf("重試應累加 attempts 一次，得 %d", items[0].Attempts)
	}
	start, claimed, err := svc.Claim(ctx, task.ID)
	if err != nil || !claimed || start != StatusExtracting {
		t.Errorf("Claim 應推斷為 extracting，得 %s/%v/%v", start, claimed, err)
	}
}

// 一般 completed 任務（無可重試的密碼耗盡項目）仍不可 Retry。
func TestRetryCompletedWithoutRetryableItemRejected(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})
	if _, err := svc.db.ExecContext(ctx, `UPDATE tasks SET status='completed' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Retry(ctx, task.ID); err == nil {
		t.Fatal("一般 completed 任務不應可 Retry")
	}
}

func TestPurgeByStatusDeletesAllRelatedRowsAndRejectsActive(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	tDone := seedTask(t, svc, []int64{1001})
	tCancel := seedTask(t, svc, []int64{1001, 1002})
	tFail := seedTask(t, svc, []int64{1002})
	tPend := seedTask(t, svc, []int64{1003})

	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status = 'completed' WHERE id = ?", tDone.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status = 'cancelled' WHERE id = ?", tCancel.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status = 'failed' WHERE id = ?", tFail.ID)

	now := time.Now().UnixMilli()
	seedRelated := func(taskID int64) {
		items, err := svc.Items(ctx, taskID, "")
		if err != nil || len(items) == 0 {
			t.Fatalf("查詢任務項目失敗: %v", err)
		}
		itemID := items[0].ID
		if _, err := db.ExecContext(ctx, `INSERT INTO uploads
			(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
			VALUES (?, ?, 'r', 'r:dst', 'success', 100, 1, ?, ?)`, taskID, itemID, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO extractions
			(task_item_id, archive_format, status, extracted_dir, file_count, total_size, created_at, updated_at)
			VALUES (?, 'zip', 'success', '/tmp/ex', 1, 100, ?, ?)`, itemID, now, now); err != nil {
			t.Fatal(err)
		}
		svc.recordEvent(ctx, taskID, StatusCompleted, "test", "")
	}
	seedRelated(tDone.ID)
	seedRelated(tCancel.ID)
	seedRelated(tFail.ID)
	seedRelated(tPend.ID)

	// 禁止清除非終態任務
	if _, err := svc.PurgeByStatus(ctx, []Status{StatusPending}); err == nil {
		t.Fatal("應拒絕清除 pending 任務")
	}

	// 清除已完成與已取消任務
	res, err := svc.PurgeByStatus(ctx, []Status{StatusCompleted, StatusCancelled})
	if err != nil {
		t.Fatalf("PurgeByStatus(completed, cancelled) 失敗: %v", err)
	}
	if res.DeletedTasks != 2 || res.DeletedItems != 3 || res.DeletedUploads != 2 || res.DeletedArchives != 2 || res.DeletedEvents == 0 {
		t.Fatalf("清除已完成／已取消統計不符: %+v", res)
	}

	countFor := func(table string, taskID int64) int {
		col := "task_id"
		if table == "tasks" {
			col = "id"
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE "+col+" = ?", taskID).Scan(&n); err != nil {
			t.Fatalf("count %s 失敗: %v", table, err)
		}
		return n
	}
	if countFor("tasks", tDone.ID) != 0 || countFor("tasks", tCancel.ID) != 0 ||
		countFor("task_items", tDone.ID) != 0 || countFor("task_items", tCancel.ID) != 0 ||
		countFor("uploads", tDone.ID) != 0 || countFor("events", tCancel.ID) != 0 {
		t.Fatal("已完成或已取消任務及其關聯記錄未從資料庫徹底刪除")
	}
	if countFor("tasks", tFail.ID) != 1 || countFor("tasks", tPend.ID) != 1 {
		t.Fatal("不應誤刪失敗或待處理任務")
	}

	// 清除失敗任務
	res2, err := svc.PurgeByStatus(ctx, []Status{StatusFailed})
	if err != nil {
		t.Fatalf("PurgeByStatus(failed) 失敗: %v", err)
	}
	if res2.DeletedTasks != 1 {
		t.Fatalf("應刪除 1 筆失敗任務，得 %+v", res2)
	}
	if countFor("tasks", tFail.ID) != 0 || countFor("tasks", tPend.ID) != 1 {
		t.Fatal("失敗任務未清除或誤刪待處理任務")
	}
}

func TestValidProxyModeAndResolveTaskProxy(t *testing.T) {
	for _, valid := range []string{"", "direct", "resolve_only", "all", " direct "} {
		if !ValidProxyMode(valid) {
			t.Errorf("ValidProxyMode(%q) 應回傳 true", valid)
		}
	}
	for _, invalid := range []string{"both", "proxy", "socks5"} {
		if ValidProxyMode(invalid) {
			t.Errorf("ValidProxyMode(%q) 應回傳 false", invalid)
		}
	}

	svc, db := newTestService(t)
	ctx := context.Background()
	w := &Worker{svc: svc}

	// 1. 尚未設定外部代理時一律直連
	if r, d := w.resolveTaskProxy(ctx, Config{ProxyMode: ProxyModeAll}); r != "" || d != "" {
		t.Fatalf("未設定代理時應全直連，得 resolve=%q download=%q", r, d)
	}

	// 2. 僅存在舊鍵 mediafire.proxy 時向下相容
	if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO settings(key, value, updated_at) VALUES ('mediafire.proxy', '"http://127.0.0.1:7890"', 0)`); err != nil {
		t.Fatal(err)
	}
	if r, d := w.resolveTaskProxy(ctx, Config{ProxyMode: ProxyModeResolveOnly}); r != "http://127.0.0.1:7890" || d != "" {
		t.Fatalf("舊鍵 mediafire.proxy 在 resolve_only 下應僅解析走代理，得 resolve=%q download=%q", r, d)
	}

	// 3. 新鍵 external.proxy 優先於舊鍵，且依逐任務 ProxyMode 精準分流
	if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO settings(key, value, updated_at) VALUES ('external.proxy', '"socks5://127.0.0.1:1080"', 0)`); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		mode     string
		wantRes  string
		wantDown string
	}{
		{"", "", ""},
		{ProxyModeDirect, "", ""},
		{ProxyModeResolveOnly, "socks5://127.0.0.1:1080", ""},
		{ProxyModeAll, "socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
	}
	for _, tc := range cases {
		gotR, gotD := w.resolveTaskProxy(ctx, Config{ProxyMode: tc.mode})
		if gotR != tc.wantRes || gotD != tc.wantDown {
			t.Errorf("ProxyMode=%q: 得 (%q, %q)，預期 (%q, %q)", tc.mode, gotR, gotD, tc.wantRes, tc.wantDown)
		}
	}

	// 4. 多代理清單 external.proxies：支援逐任務依 ProxyID 精準挑選指定代理
	if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO settings(key, value, updated_at) VALUES (
		'external.proxies',
		'[{"id":"jp","name":"日本節點","url":"socks5://127.0.0.1:1081"},{"id":"de","name":"德國節點","url":"http://127.0.0.1:8082"}]',
		0
	)`); err != nil {
		t.Fatal(err)
	}
	if r, d := w.resolveTaskProxy(ctx, Config{ProxyMode: ProxyModeResolveOnly, ProxyID: "de"}); r != "http://127.0.0.1:8082" || d != "" {
		t.Fatalf("指定 ProxyID=de 在 resolve_only 下應命中德國節點，得 (%q, %q)", r, d)
	}
	if r, d := w.resolveTaskProxy(ctx, Config{ProxyMode: ProxyModeAll, ProxyID: "jp"}); r != "socks5://127.0.0.1:1081" || d != "socks5://127.0.0.1:1081" {
		t.Fatalf("指定 ProxyID=jp 在 all 下應全程命中日本節點，得 (%q, %q)", r, d)
	}
	if r, d := w.resolveTaskProxy(ctx, Config{ProxyMode: ProxyModeAll, ProxyID: "missing"}); r != "" || d != "" {
		t.Fatalf("指定不存在的 ProxyID 應不靜默退回其他代理，得 (%q, %q)", r, d)
	}
}

func TestListGroupFilters(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	tPend := seedTask(t, svc, []int64{1001})
	tDL := seedTask(t, svc, []int64{1002})
	tComp := seedTask(t, svc, []int64{1003})
	tCancel := seedTask(t, svc, []int64{1001, 1002})
	tFail := seedTask(t, svc, []int64{1002, 1003})
	tPause := seedTask(t, svc, []int64{1001, 1003})

	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status='downloading' WHERE id=?", tDL.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status='completed' WHERE id=?", tComp.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status='cancelled' WHERE id=?", tCancel.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status='failed' WHERE id=?", tFail.ID)
	_, _ = db.ExecContext(ctx, "UPDATE tasks SET status='paused' WHERE id=?", tPause.ID)
	_ = tPend

	active, err := svc.List(ctx, "active", "")
	if err != nil || len(active) != 2 {
		t.Fatalf("active 分組應含 pending+downloading 共 2 筆，得 %d (%v)", len(active), err)
	}
	done, err := svc.List(ctx, "done", "")
	if err != nil || len(done) != 2 {
		t.Fatalf("done 分組應含 completed+cancelled 共 2 筆，得 %d (%v)", len(done), err)
	}
	failed, err := svc.List(ctx, "failed", "")
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed 應為 1 筆，得 %d (%v)", len(failed), err)
	}
	paused, err := svc.List(ctx, "paused", "")
	if err != nil || len(paused) != 1 {
		t.Fatalf("paused 應為 1 筆，得 %d (%v)", len(paused), err)
	}
}
