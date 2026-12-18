package telegram

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"golang.org/x/term"
)

// TerminalAuthenticator 實作 auth.UserAuthenticator：以終端互動取得手機號、
// 驗證碼與 2FA 密碼。密碼輸入以 term.ReadPassword 關閉回顯。
//
// 註：設計文件原規劃以 Bubble Tea 實作登入互動；實作改用終端 stdin 提示，
// 因其在 SSH 無 TTY 包裝環境下更穩健（偏差記錄見 docs/PROGRESS.md）。
type TerminalAuthenticator struct {
	// phone 為預先指定的手機號（--phone 旗標）；空字串時互動輸入。
	phone  string
	stdin  *bufio.Reader
	stdout io.Writer
}

// 編譯期斷言：TerminalAuthenticator 滿足 gotd auth.UserAuthenticator 接口。
var _ auth.UserAuthenticator = (*TerminalAuthenticator)(nil)

// NewTerminalAuthenticator 建立終端互動式認證器。
func NewTerminalAuthenticator(phone string, stdin io.Reader, stdout io.Writer) *TerminalAuthenticator {
	return &TerminalAuthenticator{
		phone:  phone,
		stdin:  bufio.NewReader(stdin),
		stdout: stdout,
	}
}

// Phone 回傳手機號（國際格式）；未預先指定時互動輸入。
func (a *TerminalAuthenticator) Phone(ctx context.Context) (string, error) {
	_ = ctx
	if a.phone != "" {
		return a.phone, nil
	}
	return a.prompt("請輸入 Telegram 手機號（國際格式，如 +886912345678）: ")
}

// Code 提示輸入 Telegram 發送的登入驗證碼。
func (a *TerminalAuthenticator) Code(ctx context.Context, sentCode *tg.AuthSentCode) (string, error) {
	_ = ctx
	// 顯示發送提示（不顯示驗證碼本身；Telegram 不經 API 傳送碼值）
	fmt.Fprintln(a.stdout, "驗證碼已發送至你的 Telegram / 簡訊，請查收後輸入。")
	if sentCode != nil && sentCode.Timeout > 0 {
		fmt.Fprintf(a.stdout, "（驗證碼約 %d 秒後過期）\n", sentCode.Timeout)
	}
	return a.prompt("驗證碼: ")
}

// Password 提示輸入兩步驟驗證（2FA）密碼；輸入不回顯。
func (a *TerminalAuthenticator) Password(ctx context.Context) (string, error) {
	_ = ctx
	fmt.Fprint(a.stdout, "兩步驟驗證密碼（輸入不回顯）: ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(a.stdout)
	if err != nil {
		return "", fmt.Errorf("讀取密碼失敗: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// AcceptTermsOfService 自動接受 Telegram 服務條款（登入必要步驟；內容由官方客戶端展示）。
func (a *TerminalAuthenticator) AcceptTermsOfService(ctx context.Context, tos tg.HelpTermsOfService) error {
	_ = ctx
	_ = tos
	fmt.Fprintln(a.stdout, "已接受 Telegram 服務條款。")
	return nil
}

// SignUp 拒絕註冊流程：本工具僅服務既有帳號。
func (a *TerminalAuthenticator) SignUp(ctx context.Context) (auth.UserInfo, error) {
	_ = ctx
	return auth.UserInfo{}, errors.New("本工具不支援註冊新帳號；請先在官方 Telegram 客戶端完成註冊")
}

// prompt 輸出提示並讀取一行輸入（去頭尾空白）。
func (a *TerminalAuthenticator) prompt(msg string) (string, error) {
	fmt.Fprint(a.stdout, msg)
	line, err := a.stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("讀取輸入失敗: %w", err)
	}
	return strings.TrimSpace(line), nil
}
