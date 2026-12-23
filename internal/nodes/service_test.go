package nodes

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
)

func openNodesTestEnv(t *testing.T) (*Service, *service.AccountService, *tasks.Service, *database.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("開啟測試 DB 失敗: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("執行遷移失敗: %v", err)
	}

	var key [crypt.KeySize]byte
	for i := range key {
		key[i] = byte(i + 7)
	}
	cfg := &config.Config{
		Telegram: config.TelegramConfig{APIID: 12345, APIHash: "test-hash"},
		Limits:   config.LimitsConfig{MinFreeSpaceMB: 0},
		Storage:  config.StorageConfig{DataDir: dir},
	}
	creds := service.NewCredentialStore(db, key, cfg.Telegram)
	accSvc := service.NewAccountService(db, key, filepath.Join(dir, "sessions"), creds, cfg.Telegram, nil)
	taskSvc := tasks.NewService(db)
	pwSvc := service.NewPasswordService(db, key, nil)
	nodeSvc := NewService(db, key, cfg, taskSvc, accSvc, pwSvc, nil)
	return nodeSvc, accSvc, taskSvc, db
}

// 驗證：一次性註冊權杖僅能使用一次、Bearer 驗簽生效、TG 帳號單一綁定防中控與跨節點衝突。
func TestEnrollAndSingleNodeAccountBinding(t *testing.T) {
	ctx := context.Background()
	nodeSvc, accSvc, taskSvc, db := openNodesTestEnv(t)

	tok, err := nodeSvc.CreateEnrollToken(ctx, "JP-Worker", []string{"jp", "chrome"}, 3, "https://master.example.com", false, time.Minute)
	if err != nil {
		t.Fatalf("建立註冊權杖失敗: %v", err)
	}
	enr, err := nodeSvc.Enroll(ctx, EnrollRequest{
		Token:        tok.Token,
		Version:      "v0.7.7",
		OSArch:       "linux/amd64",
		Capabilities: []string{"http", "rclone", "7z", "chrome"},
	}, "1.2.3.4")
	if err != nil {
		t.Fatalf("子節點註冊失敗: %v", err)
	}
	// 重複消費同一一次性權杖必須失敗
	if _, err := nodeSvc.Enroll(ctx, EnrollRequest{Token: tok.Token}, "1.2.3.4"); err == nil {
		t.Fatalf("一次性權杖不應允許重複註冊")
	}

	// Bearer 驗簽必須成功，錯誤密鑰必須拒絕
	authed, err := nodeSvc.Authenticate(ctx, "Bearer "+enr.NodeID+"."+enr.NodeSecret)
	if err != nil || authed.ID != enr.NodeID {
		t.Fatalf("合法憑證驗簽應通過，得 node=%+v err=%v", authed, err)
	}
	if _, err := nodeSvc.Authenticate(ctx, "Bearer "+enr.NodeID+".wrong"); err == nil {
		t.Fatalf("錯誤密鑰應拒絕驗證")
	}

	// 建立 Telegram 帳號卡片並綁定給該子節點
	acc, err := accSvc.Create(ctx, service.CreateAccountParams{
		Data:  session.Data{UserID: 999, AuthKey: []byte("dummy-auth-key-32-bytes-01234567")},
		Phone: "+886900000000",
		Name:  "下載專用號",
	})
	if err != nil {
		t.Fatalf("建立帳號卡片失敗: %v", err)
	}
	if err := accSvc.SetBoundNode(ctx, acc.ID, enr.NodeID); err != nil {
		t.Fatalf("綁定帳號至節點失敗: %v", err)
	}

	// 已綁定遠端節點的帳號，絕不可出現在中控本機 EnabledAccounts 或被 ManagerByID 連線
	localAccs, err := accSvc.EnabledAccounts(ctx)
	if err != nil || len(localAccs) != 0 {
		t.Fatalf("已綁定子節點的帳號不可出現在中控本機池，得 len=%d err=%v", len(localAccs), err)
	}
	if _, err := accSvc.ManagerByID(ctx, acc.ID); err == nil {
		t.Fatalf("中控本機不應允許對遠端綁定帳號建立 MTProto Manager")
	}

	// 建立一筆 Telegram 任務，該節點應可領取並取得該綁定帳號 Session
	now := time.Now().UnixMilli()
	_, _ = db.Exec(`INSERT INTO chats (peer_type, peer_id, title, access_hash, created_at, updated_at)
		VALUES ('channel', 200, '測試頻道', 777, ?, ?)`, now, now)
	_, _ = db.Exec(`INSERT INTO messages (peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, media_key, created_at)
		VALUES ('channel', 200, 10, ?, 'msg', 'photo', 'a.jpg', 1024, 'photo:10', ?)`, now, now)
	tgTask, err := taskSvc.Create(ctx, tasks.CreateParams{
		Type:       tasks.TypeMediaDownload,
		PeerRef:    "channel:200",
		MessageIDs: []int64{10},
		Config:     tasks.Config{DestName: "demo", KeepLocal: true},
	})
	if err != nil {
		t.Fatalf("建立 TG 任務失敗: %v", err)
	}

	bundle, err := nodeSvc.ClaimForNode(ctx, enr.NodeID, ClaimRequest{
		Capabilities: []string{"http", "rclone", "7z"},
		FreeBytes:    10 << 30,
		RunningCount: 0,
	})
	if err != nil || bundle == nil {
		t.Fatalf("擁有綁定帳號的子節點應可領取 TG 任務，得 bundle=%v err=%v", bundle, err)
	}
	if bundle.Task.ID != tgTask.ID || bundle.TelegramAccount == nil || bundle.TelegramAccount.AccountID != acc.ID {
		t.Fatalf("工單內容不符預期: %+v", bundle)
	}

	// 移除節點時應自動解除帳號綁定歸還中控，並下發 shutdown、保留節點記錄
	removed, err := nodeSvc.Delete(ctx, enr.NodeID)
	if err != nil {
		t.Fatalf("移除節點失敗: %v", err)
	}
	boundAfter, err := accSvc.BoundNodeOf(ctx, acc.ID)
	if err != nil || boundAfter != "" {
		t.Fatalf("移除節點後帳號應歸還中控本機，得 bound=%q err=%v", boundAfter, err)
	}
	if removed.Status != StatusDisabled {
		t.Fatalf("移除後節點應為 disabled，得 %q", removed.Status)
	}
	if removed.PendingCommand != CmdShutdown {
		t.Fatalf("移除後應排入 shutdown 指令，得 %q", removed.PendingCommand)
	}
	// 記錄必須保留：刪列會讓節點心跳 401、收不到取消與 shutdown
	if _, err := nodeSvc.Get(ctx, enr.NodeID); err != nil {
		t.Fatalf("節點記錄應保留以便下發 shutdown，得 err=%v", err)
	}
}

// 驗證：節點失聯租約過期後，keep_local=false 自動回收重派，keep_local=true 轉 paused 保護本機檔。
func TestReclaimExpiredLeases(t *testing.T) {
	ctx := context.Background()
	nodeSvc, _, taskSvc, db := openNodesTestEnv(t)

	tok, _ := nodeSvc.CreateEnrollToken(ctx, "Worker-B", nil, 2, "https://master.example.com", false, time.Minute)
	enr, err := nodeSvc.Enroll(ctx, EnrollRequest{
		Token:        tok.Token,
		Capabilities: []string{"http"},
	}, "2.2.2.2")
	if err != nil {
		t.Fatal(err)
	}

	tAuto, err := taskSvc.CreateExternal(ctx, tasks.CreateExternalParams{
		Type:   tasks.TypeDirectLink,
		URLs:   []tasks.ExternalItem{{URL: "https://example.com/a.bin", FileName: "a.bin"}},
		Config: tasks.Config{DestName: "auto-reclaim", KeepLocal: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	tKeep, err := taskSvc.CreateExternal(ctx, tasks.CreateExternalParams{
		Type:   tasks.TypeDirectLink,
		URLs:   []tasks.ExternalItem{{URL: "https://example.com/b.bin", FileName: "b.bin"}},
		Config: tasks.Config{DestName: "keep-local", KeepLocal: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 領取兩筆並模擬租約過期與心跳超時
	if b, err := nodeSvc.ClaimForNode(ctx, enr.NodeID, ClaimRequest{Capabilities: []string{"http"}, FreeBytes: 1 << 30}); err != nil || b == nil {
		t.Fatalf("領取任務 1 失敗: %v", err)
	}
	if b, err := nodeSvc.ClaimForNode(ctx, enr.NodeID, ClaimRequest{Capabilities: []string{"http"}, FreeBytes: 1 << 30}); err != nil || b == nil {
		t.Fatalf("領取任務 2 失敗: %v", err)
	}

	expired := time.Now().Add(-2 * time.Minute).UnixMilli()
	_, _ = db.Exec("UPDATE nodes SET last_heartbeat_at = ? WHERE id = ?", expired, enr.NodeID)
	_, _ = db.Exec("UPDATE tasks SET lease_until = ? WHERE assigned_node_id = ?", expired, enr.NodeID)

	nodeSvc.ReclaimExpiredLeases(ctx)

	nAfter, err := nodeSvc.Get(ctx, enr.NodeID)
	if err != nil || nAfter.Status != StatusOffline {
		t.Fatalf("超時節點應標記 offline，得 %+v err=%v", nAfter, err)
	}
	t1, _ := taskSvc.Get(ctx, tAuto.ID)
	if t1.Status != tasks.StatusPending || t1.AssignedNodeID != "" {
		t.Fatalf("keep_local=false 逾期任務應回收為 pending，得 status=%s node=%q", t1.Status, t1.AssignedNodeID)
	}
	t2, _ := taskSvc.Get(ctx, tKeep.ID)
	if t2.Status != tasks.StatusPaused {
		t.Fatalf("keep_local=true 逾期任務應轉 paused 保護本機檔案，得 status=%s", t2.Status)
	}
}
