package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// 登入流程狀態（GET /api/telegram/login/state 回傳的 state 值域）。
const (
	LoginStateWaitingCode = "awaiting_code"     // 等待輸入 SMS/App 驗證碼
	LoginStateWaitingPass = "awaiting_password" // 等待輸入 2FA 密碼
	LoginStateQRPending   = "qr_pending"        // 等待掃碼（QR token 已就緒）
	LoginStateAuthorized  = "authorized"        // 完成
	LoginStateFailed      = "failed"
)

// 登入流程逾時：整體 8 分鐘；單次輸入等待 3 分鐘（Telegram 驗證碼約 60-120s 有效）。
const (
	loginFlowTimeout  = 8 * time.Minute
	loginInputTimeout = 3 * time.Minute
)

// ErrLoginFlowBusy 表示已有進行中的登入流程（同時僅允許一個）。
var ErrLoginFlowBusy = errors.New("已有進行中的登入流程，請先取消或等待完成")

// ErrNoLoginFlow 表示目前無進行中的登入流程。
var ErrNoLoginFlow = errors.New("目前沒有進行中的登入流程")

// LoginSnapshot 為登入流程的對外狀態快照（API 回應）。
type LoginSnapshot struct {
	Kind      string     `json:"kind"`                 // phone|qr
	State     string     `json:"state"`                // awaiting_code|awaiting_password|qr_pending|authorized|failed
	CodeHint  string     `json:"code_hint,omitempty"`  // Telegram 提示（驗證碼有效期等）
	QRURL     string     `json:"qr_url,omitempty"`     // tg://login?token=...（前端渲染 QR）
	QRExpires int64      `json:"qr_expires,omitempty"` // QR token 過期時間（Unix 秒）
	User      *UserBasic `json:"user,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// UserBasic 為登入帳號的基本資訊（供 UI 顯示）。
type UserBasic struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

// UserBasicFromTG 從 gotd User 提取顯示資訊。
func UserBasicFromTG(u *tg.User) *UserBasic {
	if u == nil {
		return nil
	}
	return &UserBasic{
		ID:       u.ID,
		Name:     strings.TrimSpace(u.FirstName + " " + u.LastName),
		Username: u.Username,
	}
}

// TelegramLoginService 管理進程內唯一的互動式登入流程
// （手機號+驗證碼+2FA 或掃碼），狀態經 GET state 端點輪詢。
// 登入成功的 session 先寫入臨時檔，驗證通過後轉為正式賬號卡片
// （<sessions_dir>/<id>.enc）——每次登入都是「新增賬號」，不覆蓋既有賬號。
type TelegramLoginService struct {
	store      *CredentialStore
	accounts   *AccountService
	tmpDir     string // 臨時登入 session 檔目錄（<data_dir>/tmp）
	sessionKey [32]byte
	baseCfg    config.TelegramConfig
	log        *slog.Logger

	mu   sync.Mutex
	flow *loginFlow
}

// loginFlow 為進行中的登入流程（內存狀態；進程重啟即消失——session 本身已持久化）。
type loginFlow struct {
	kind  string // phone|qr
	state string

	phone    string
	codeHint string
	qrURL    string
	qrExp    time.Time
	user     *UserBasic
	errText  string

	codeCh chan string
	pwCh   chan string

	cancel context.CancelFunc
}

// NewTelegramLoginService 建立登入服務。
// accounts 為賬號卡片服務（登入成功後建卡）；tmpDir 為臨時登入 session 目錄。
func NewTelegramLoginService(
	store *CredentialStore,
	accounts *AccountService,
	tmpDir string,
	sessionKey [32]byte,
	baseCfg config.TelegramConfig,
	log *slog.Logger,
) *TelegramLoginService {
	return &TelegramLoginService{
		store:      store,
		accounts:   accounts,
		tmpDir:     tmpDir,
		sessionKey: sessionKey,
		baseCfg:    baseCfg,
		log:        log,
	}
}

// newManagerFor 以當前憑證構建 Manager（session 寫入指定的臨時登入檔）。
func (s *TelegramLoginService) newManagerFor(creds TelegramCredentials, sessionPath string) (*telegram.Manager, error) {
	cfg := s.baseCfg
	cfg.APIID = creds.APIID
	cfg.APIHash = creds.APIHash
	return telegram.NewManager(cfg, sessionPath, s.sessionKey, s.log)
}

// newTempSessionPath 生成臨時登入 session 檔路徑（流程結束後清理）。
func (s *TelegramLoginService) newTempSessionPath() (string, error) {
	if err := os.MkdirAll(s.tmpDir, 0o700); err != nil {
		return "", fmt.Errorf("建立臨時目錄失敗: %w", err)
	}
	return filepath.Join(s.tmpDir, fmt.Sprintf("login-%d.enc", time.Now().UnixNano())), nil
}

// promoteToAccount 將登入成功的臨時 session 轉為正式賬號卡片。
// 失敗時臨時檔保留（會話資料不遺失），由呼叫方回報錯誤。
func (s *TelegramLoginService) promoteToAccount(tempPath string, phone string, user *tg.User) error {
	if user == nil || user.ID == 0 {
		return errors.New("登入後缺少有效的 Telegram 使用者資訊")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	data, err := telegram.LoadSessionData(telegram.NewEncryptedStorage(tempPath, s.sessionKey))
	if err != nil {
		return fmt.Errorf("讀取登入 session 失敗: %w", err)
	}
	// gotd 若未走 client.Self(ctx)，session.Data.UserID 可能為 0；
	// 已從授權結果取得合法 user.ID 時主動補齊，避免建卡因 UserID == 0 失敗。
	if data.UserID == 0 {
		data.UserID = user.ID
		data.Bot = user.Bot
	}
	acc, err := s.accounts.Create(ctx, CreateAccountParams{
		Data:     data,
		Phone:    phone,
		Name:     strings.TrimSpace(user.FirstName + " " + user.LastName),
		Username: user.Username,
	})
	if err != nil {
		return err
	}
	if s.log != nil {
		s.log.Info("新賬號卡片已建立", "account_id", acc.ID, "user_id", user.ID, "username", user.Username)
	}
	return nil
}

// newQRLoginFlow 建構 QR 登入流程狀態（含 2FA 所需的 pwCh 緩衝通道）。
func newQRLoginFlow(cancel context.CancelFunc) *loginFlow {
	return &loginFlow{
		kind:   "qr",
		state:  LoginStateQRPending,
		pwCh:   make(chan string, 1),
		cancel: cancel,
	}
}

// ── 快照與輸入提交 ──

// Snapshot 取目前流程狀態；無流程時回傳 nil。
func (s *TelegramLoginService) Snapshot() *LoginSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flow == nil {
		return nil
	}
	f := s.flow
	snap := &LoginSnapshot{Kind: f.kind, State: f.state, CodeHint: f.codeHint, Error: f.errText}
	if f.kind == "qr" && f.state == LoginStateQRPending {
		snap.QRURL = f.qrURL
		snap.QRExpires = f.qrExp.Unix()
	}
	snap.User = f.user
	return snap
}

// SubmitCode 提交驗證碼（僅 awaiting_code 狀態有效）。
func (s *TelegramLoginService) SubmitCode(code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flow == nil {
		return ErrNoLoginFlow
	}
	if s.flow.state != LoginStateWaitingCode {
		return fmt.Errorf("目前狀態為 %s，不接受驗證碼", s.flow.state)
	}
	select {
	case s.flow.codeCh <- code:
		return nil
	default:
		return errors.New("驗證碼已在處理中")
	}
}

// SubmitPassword 提交 2FA 密碼（僅 awaiting_password 狀態有效）。
func (s *TelegramLoginService) SubmitPassword(password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flow == nil {
		return ErrNoLoginFlow
	}
	if s.flow.state != LoginStateWaitingPass {
		return fmt.Errorf("目前狀態為 %s，不接受 2FA 密碼", s.flow.state)
	}
	select {
	case s.flow.pwCh <- password:
		return nil
	default:
		return errors.New("密碼已在處理中")
	}
}

// Cancel 取消進行中的流程（中止連線；無資料副作用）。
func (s *TelegramLoginService) Cancel() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flow == nil {
		return ErrNoLoginFlow
	}
	s.flow.errText = "已由使用者取消"
	s.flow.state = LoginStateFailed
	s.flow.cancel()
	return nil
}

// finish 收尾流程（goroutine 內部）：標記終態並清空欄位。
func (s *TelegramLoginService) finish(f *loginFlow, user *UserBasic, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flow != f {
		return // 已被取代
	}
	if errMsg != "" {
		f.state = LoginStateFailed
		f.errText = errMsg
		return
	}
	f.state = LoginStateAuthorized
	f.user = user
}

// ── 手機號流程 ──

// StartPhone 啟動手機號登入流程：發送驗證碼 → 前端輪詢狀態 → 提交驗證碼/2FA。
// gotd auth flow 的 Phone/Code/Password 回調由 webAuthenticator 狀態機供值；
// 登入成功的 session 轉為新賬號卡片。
func (s *TelegramLoginService) StartPhone(ctx context.Context, phone string) error {
	s.mu.Lock()
	creds, err := s.prepareFlow()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	tempPath, err := s.newTempSessionPath()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	// 登入流程在背景 goroutine 中執行，生命週期必須超越觸發它的 HTTP 請求。
	// 直接使用 r.Context() 會在 handler 回傳時被取消，導致 mgr.Run 立即中止、
	// Web 手機號 / QR 登入永遠失敗。WithoutCancel 保留 context 值但切斷父層取消。
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginFlowTimeout)
	f := &loginFlow{
		kind:   "phone",
		state:  LoginStateWaitingCode, // start 即同步發送驗證碼
		phone:  phone,
		codeCh: make(chan string, 1),
		pwCh:   make(chan string, 1),
		cancel: cancel,
	}
	s.flow = f
	s.mu.Unlock()

	mgr, err := s.newManagerFor(creds, tempPath)
	if err != nil {
		s.finish(f, nil, err.Error())
		cancel()
		return err
	}

	authn := &webAuthenticator{svc: s, phone: phone}
	go func() {
		keepTemp := false
		// 先註冊 15 秒延後清理，再註冊 panic 恢復與暫存檔清理（LIFO 確保先清理再休眠）。
		defer s.finishFlowCleanup(f)
		defer cancel()
		defer func() {
			// 登入流程的任何 panic 不得拖垮整個 daemon（Web UI/調度器獨立存活）
			if r := recover(); r != nil {
				s.log.Error("登入流程異常", "panic", r)
				s.finish(f, nil, fmt.Sprintf("登入流程內部錯誤: %v", r))
			}
			if !keepTemp {
				_ = os.Remove(tempPath)
			}
		}()

		var user *tg.User
		err := mgr.Run(fctx, func(ctx context.Context, client *gotd.Client, api *tg.Client) error {
			if err := client.Auth().IfNecessary(ctx,
				auth.NewFlow(authn, auth.SendCodeOptions{})); err != nil {
				return err
			}
			// 使用 client.Self 確保 gotd 將 UserID 寫入臨時 session 檔
			u, err := client.Self(ctx)
			if err != nil {
				return fmt.Errorf("telegram: 取得帳號資訊失敗: %w", err)
			}
			if u == nil {
				return errors.New("telegram: 登入後未能取得帳號資訊")
			}
			user = u
			return nil
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return // cancel 已標記狀態
			}
			s.finish(f, nil, err.Error())
			return
		}
		// 先建卡寫庫再對外標記 authorized，避免前端停止輪詢時卡片尚未入庫或漏報建卡失敗
		if perr := s.promoteToAccount(tempPath, phone, user); perr != nil {
			keepTemp = true // 保留已授權臨時 session 檔，避免會話資料遺失
			s.log.Error("手機號登入成功但建立賬號卡片失敗", "user_id", user.ID, "temp_path", tempPath, "error", perr)
			s.finish(f, nil, "登入成功但建立賬號卡片失敗: "+perr.Error())
			return
		}
		s.log.Info("Telegram 手機號登入成功", "user_id", user.ID)
		s.finish(f, UserBasicFromTG(user), "")
	}()
	return nil
}

// ── QR 流程 ──

// StartQR 啟動掃碼登入流程；QR token 經狀態輪詢取得（前端渲染圖像）。
// 帳號有 2FA 時經 awaiting_password 狀態收集密碼（QR 流程的 Password 回調）。
// 登入成功的 session 轉為新賬號卡片。
func (s *TelegramLoginService) StartQR(ctx context.Context) error {
	s.mu.Lock()
	creds, err := s.prepareFlow()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	tempPath, err := s.newTempSessionPath()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	// 登入流程在背景 goroutine 中執行，生命週期必須超越觸發它的 HTTP 請求。
	// 直接使用 r.Context() 會在 handler 回傳時被取消，導致 mgr.Run 立即中止、
	// Web 手機號 / QR 登入永遠失敗。WithoutCancel 保留 context 值但切斷父層取消。
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginFlowTimeout)
	f := newQRLoginFlow(cancel)
	s.flow = f
	s.mu.Unlock()

	mgr, err := s.newManagerFor(creds, tempPath)
	if err != nil {
		s.finish(f, nil, err.Error())
		cancel()
		return err
	}

	// 2FA 密碼回調：切 awaiting_password 狀態並等待前端提交
	password := func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		s.mu.Lock()
		if s.flow != f || f.state == LoginStateFailed || f.state == LoginStateAuthorized {
			s.mu.Unlock()
			return "", errors.New("登入流程已結束")
		}
		f.state = LoginStateWaitingPass
		pwCh := f.pwCh
		s.mu.Unlock()

		timer := time.NewTimer(loginInputTimeout)
		defer timer.Stop()
		select {
		case pw := <-pwCh:
			return pw, nil
		case <-timer.C:
			return "", errors.New("2FA 密碼輸入逾時（請重新發起登入）")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	// token 展示：更新狀態供前端輪詢（QR 進行中若已進入 2FA 階段則不覆寫狀態）
	show := func(ctx context.Context, url string, expires time.Time) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.flow == f && f.state != LoginStateFailed && f.state != LoginStateAuthorized {
			f.qrURL = url
			f.qrExp = expires
			if f.state != LoginStateWaitingPass {
				f.state = LoginStateQRPending
			}
		}
		s.mu.Unlock()
		return nil
	}

	go func() {
		keepTemp := false
		defer s.finishFlowCleanup(f)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("QR 登入流程異常", "panic", r)
				s.finish(f, nil, fmt.Sprintf("登入流程內部錯誤: %v", r))
			}
			if !keepTemp {
				_ = os.Remove(tempPath)
			}
		}()

		user, err := mgr.RunQRLogin(fctx, password, show)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			s.finish(f, nil, err.Error())
			return
		}
		if user == nil {
			// RunQRLogin 的防禦路徑：完成但未取得帳號資訊
			s.finish(f, nil, "授權完成但未能取得帳號資訊")
			return
		}
		// 先建卡寫庫再對外標記 authorized，避免前端停止輪詢時卡片尚未入庫或漏報建卡失敗
		if perr := s.promoteToAccount(tempPath, "", user); perr != nil {
			keepTemp = true // 保留已授權臨時 session 檔，避免會話資料遺失
			s.log.Error("QR 登入成功但建立賬號卡片失敗", "user_id", user.ID, "temp_path", tempPath, "error", perr)
			s.finish(f, nil, "登入成功但建立賬號卡片失敗: "+perr.Error())
			return
		}
		s.log.Info("Telegram 掃碼登入成功", "user_id", user.ID)
		s.finish(f, UserBasicFromTG(user), "")
	}()
	return nil
}

// prepareFlow 檢查忙碌狀態與憑證（呼叫方須在取得 s.mu 後調用，
// 並在啟動 goroutine 前 Unlock）。
func (s *TelegramLoginService) prepareFlow() (TelegramCredentials, error) {
	// 終態（authorized/failed）即使尚未被 finishFlowCleanup 清掉，也應允許
	// 立刻開始新流程——尤其「取消登入」後使用者不該被 15 秒清理延遲卡住。
	// finish()/finishFlowCleanup 都以 flow 指標比對，舊 goroutine 不會覆寫新流程。
	if s.flow != nil && s.flow.state != LoginStateAuthorized && s.flow.state != LoginStateFailed {
		return TelegramCredentials{}, ErrLoginFlowBusy
	}
	creds, err := s.store.GetTelegramCredentials(context.Background())
	if err != nil {
		return TelegramCredentials{}, err
	}
	return creds, nil
}

// finishFlowCleanup 清空已結束的流程欄位。
// 終態（authorized/failed）保留 15 秒供前端輪詢讀取結果，之後清理。
func (s *TelegramLoginService) finishFlowCleanup(f *loginFlow) {
	time.Sleep(15 * time.Second)
	s.mu.Lock()
	if s.flow == f {
		s.flow = nil
	}
	s.mu.Unlock()
}

// ── webAuthenticator：手機號流程的 gotd 互動介面 ──

// webAuthenticator 實作 auth.UserAuthenticator：以 Web 狀態機供值
// （Phone 於流程啟動時已給定；Code/Password 阻塞等待前端提交）。
type webAuthenticator struct {
	svc   *TelegramLoginService
	phone string
}

var _ auth.UserAuthenticator = (*webAuthenticator)(nil)

func (a *webAuthenticator) Phone(ctx context.Context) (string, error) {
	return a.phone, nil
}

func (a *webAuthenticator) Code(ctx context.Context, sentCode *tg.AuthSentCode) (string, error) {
	hint := ""
	if sentCode != nil && sentCode.Timeout > 0 {
		hint = fmt.Sprintf("驗證碼約 %d 秒後過期", sentCode.Timeout)
	}
	return a.svc.awaitInput(ctx, func(f *loginFlow) chan string {
		f.codeHint = hint
		return f.codeCh
	}, LoginStateWaitingCode)
}

func (a *webAuthenticator) Password(ctx context.Context) (string, error) {
	return a.svc.awaitInput(ctx, func(f *loginFlow) chan string {
		return f.pwCh
	}, LoginStateWaitingPass)
}

func (a *webAuthenticator) AcceptTermsOfService(ctx context.Context, tos tg.HelpTermsOfService) error {
	return nil
}

func (a *webAuthenticator) SignUp(ctx context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("本工具不支援註冊新帳號")
}

// awaitInput 通用輸入等待：切換狀態、阻塞輸入通道（逾時/取消即失敗）。
//
// 兩個重要語意：
//   - pickup 回調在鎖內執行，於同一临界區內複製 flow 與channel，避免
//     finishFlowCleanup 競態清空 s.flow 造成 nil deref；
//   - select 同時監聽 ctx.Done()：Cancel() 呼叫 flow.cancel() 後，
//     mgr.Run 的 context 被取消，gotd 的 Code/Password 回調收到的 ctx 隨之
//     結束，這裡必須立即返回，否則 goroutine 會卡到 3 分鐘輸入逾時才退出，
//     其間 s.flow 仍非 nil，使用者無法重新發起登入。
func (s *TelegramLoginService) awaitInput(ctx context.Context, pickup func(*loginFlow) chan string, state string) (string, error) {
	s.mu.Lock()
	if s.flow == nil {
		s.mu.Unlock()
		return "", errors.New("登入流程已結束")
	}
	flow := s.flow
	inputCh := pickup(flow)
	flow.state = state
	s.mu.Unlock()

	timer := time.NewTimer(loginInputTimeout)
	defer timer.Stop()
	select {
	case v := <-inputCh:
		return v, nil
	case <-timer.C:
		return "", errors.New("輸入逾時（請重新發起登入）")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
