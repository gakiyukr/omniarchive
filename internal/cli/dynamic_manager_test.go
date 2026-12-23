package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// dynamicFetcher 必須每次操作即時讀取 CredentialStore：憑證缺失時報錯，
// Web 設定寫入後無需重建 fetcher 或重啟即可取得 Manager。
func TestDynamicFetcherResolvesCredentialsLive(t *testing.T) {
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var key [crypt.KeySize]byte
	store := service.NewCredentialStore(db, key, config.TelegramConfig{})
	fetcher := &dynamicFetcher{
		credStore:   store,
		baseCfg:     config.TelegramConfig{DeviceModel: "test", LangCode: "en"},
		sessionPath: filepath.Join(dir, "session.enc"),
		key:         key,
	}
	if _, err := fetcher.manager(ctx); err == nil {
		t.Fatal("未配置憑證時應回錯")
	}
	if _, err := fetcher.FetchMedia(ctx, telegram.PeerRef{Type: telegram.PeerChat, ID: 1}, 1); err == nil {
		// 憑證缺失時 FetchMedia 應在建立 Manager 前失敗（不應碰網路）
		t.Fatal("無憑證時 FetchMedia 應失敗")
	}
	if err := store.SetTelegramCredentials(ctx, 12345, "test-hash"); err != nil {
		t.Fatal(err)
	}
	mgr, err := fetcher.manager(ctx)
	if err != nil || mgr == nil {
		t.Fatalf("憑證寫入後應即時建出 Manager，得 mgr=%v err=%v", mgr, err)
	}
}
