package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// 取消登入時（flow.cancel() → mgr.Run 的 ctx 結束），等待驗證碼/2FA 的
// awaitInput 必須立即返回，而不是卡到 3 分鐘輸入逾時才退出——後者會讓
// s.flow 遲遲不清，使用者無法重新發動登入。
func TestAwaitInputRespectsContextCancellation(t *testing.T) {
	s := &TelegramLoginService{}
	ctx, cancel := context.WithCancel(context.Background())
	codeCh := make(chan string, 1)
	s.flow = &loginFlow{
		state:  LoginStateWaitingCode,
		codeCh: codeCh,
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.awaitInput(ctx, func(f *loginFlow) chan string { return f.codeCh }, LoginStateWaitingCode)
		done <- err
	}()

	// 讓 goroutine 進入 select 後再取消
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("取消後應回 context.Canceled，得 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("awaitInput 未回應 context 取消（仍卡在輸入等待）")
	}
}

// 終態流程不應阻礙新登入（cancel/success 後可立即重試，不必等 15 秒清理）。
func TestPrepareFlowAllowsAfterTerminalState(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "login-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	var key [32]byte
	s := &TelegramLoginService{
		store: NewCredentialStore(db, key, cfg.Telegram),
	}
	// 無憑證時仍會回 ErrCredentialsNotSet（而非 ErrLoginFlowBusy），
	// 代表忙碌檢查已通過。
	for _, state := range []string{LoginStateFailed, LoginStateAuthorized} {
		s.flow = &loginFlow{state: state}
		_, err := s.prepareFlow()
		if errors.Is(err, ErrLoginFlowBusy) {
			t.Errorf("終態 %s 不應回 ErrLoginFlowBusy", state)
		}
	}

	s.flow = &loginFlow{state: LoginStateWaitingCode}
	if _, err := s.prepareFlow(); !errors.Is(err, ErrLoginFlowBusy) {
		t.Errorf("活動中流程應回 ErrLoginFlowBusy，得 %v", err)
	}
}

// QR 登入若遇到 2FA，pwCh 必須已初始化且 SubmitPassword 能順利送入密碼（不再因 nil channel 死鎖）。
func TestQRFlowPasswordChannelAccepts2FA(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := newQRLoginFlow(cancel)
	if f.pwCh == nil {
		t.Fatal("newQRLoginFlow 應初始化 pwCh")
	}
	f.state = LoginStateWaitingPass
	s := &TelegramLoginService{flow: f}

	if err := s.SubmitPassword("my-2fa-pass"); err != nil {
		t.Fatalf("SubmitPassword 失敗: %v", err)
	}
	select {
	case got := <-f.pwCh:
		if got != "my-2fa-pass" {
			t.Errorf("收到密碼 %q，預期 my-2fa-pass", got)
		}
	default:
		t.Fatal("SubmitPassword 成功後應可從 pwCh 讀到密碼")
	}
}

// 臨時登入檔中若 session.Data.UserID == 0（如未經 client.Self 寫回），
// promoteToAccount 仍應以已驗證 user.ID 回填並成功建卡。
func TestPromoteToAccountBackfillsMissingUserID(t *testing.T) {
	accSvc, _, dir := newTestAccounts(t)
	tempPath := filepath.Join(dir, "login-tmp.enc")

	// makeSessionData(0) 含有效 AuthKey 但 UserID=0
	if err := telegram.SaveSessionData(
		telegram.NewEncryptedStorage(tempPath, accSvc.key), makeSessionData(0)); err != nil {
		t.Fatal(err)
	}

	loginSvc := &TelegramLoginService{
		accounts:   accSvc,
		sessionKey: accSvc.key,
		log:        accSvc.log,
	}
	user := &tg.User{ID: 556677, FirstName: "小明", Username: "ming"}
	if err := loginSvc.promoteToAccount(tempPath, "+886912345678", user); err != nil {
		t.Fatalf("promoteToAccount 失敗: %v", err)
	}

	list, err := accSvc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].UserID != 556677 || list[0].Label != "小明" {
		t.Fatalf("建卡結果不符預期：%+v", list)
	}

	persisted, err := telegram.LoadSessionData(
		telegram.NewEncryptedStorage(filepath.Join(accSvc.sessionsDir, "1.enc"), accSvc.key))
	if err != nil {
		t.Fatalf("讀回正式 session 失敗: %v", err)
	}
	if persisted.UserID != 556677 {
		t.Errorf("正式 session 檔中的 UserID = %d，預期 556677", persisted.UserID)
	}
}
