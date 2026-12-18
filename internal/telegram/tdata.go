package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gotd/td/session"
	"github.com/gotd/td/session/tdesktop"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// ErrNoTDDataAccount 表示 tdata 中沒有可用的授權帳號。
var ErrNoTDDataAccount = errors.New("telegram: tdata 中沒有已登入的帳號（請確認 Telegram Desktop 保持登入狀態）")

// ImportTData 從 Telegram Desktop 的 tdata 目錄提取授權 session。
//
// root 為 tdata 根目錄（含 key_datas / session / s_* 檔案）；passcode 為
// Telegram Desktop 本地密碼（未設定時傳 nil）。取第一個已授權帳號，
// 轉換為 gotd session.Data（auth key + DC + UserID）。
func ImportTData(root string, passcode []byte) (session.Data, error) {
	var zero session.Data
	accounts, err := tdesktop.Read(root, passcode)
	if err != nil {
		return zero, fmt.Errorf("telegram: 讀取 tdata 失敗（passcode 是否正確？）: %w", err)
	}
	for _, acc := range accounts {
		data, convErr := convertAccount(acc)
		if convErr == nil {
			return data, nil
		}
		// 該帳號無可用 key，嘗試下一個（多帳號 tdata）
	}
	return zero, ErrNoTDDataAccount
}

// ImportTDataAll 從 tdata 目錄提取**全部**已授權帳號（多賬號 tdata 的
// datas / data#2s / data#3s…），逐個轉為 gotd session.Data。
// 單一帳號無法轉換時跳過（與 ImportTData 的容錯一致）。
func ImportTDataAll(root string, passcode []byte) ([]session.Data, error) {
	accounts, err := tdesktop.Read(root, passcode)
	if err != nil {
		return nil, fmt.Errorf("telegram: 讀取 tdata 失敗（passcode 是否正確？）: %w", err)
	}
	var out []session.Data
	for _, acc := range accounts {
		data, convErr := convertAccount(acc)
		if convErr != nil {
			continue // 該帳號無可用 key，嘗試下一個
		}
		out = append(out, data)
	}
	if len(out) == 0 {
		return nil, ErrNoTDDataAccount
	}
	return out, nil
}

// convertAccount 將 tdesktop Account 轉為 gotd session.Data。
func convertAccount(acc tdesktop.Account) (session.Data, error) {
	var zero session.Data
	authz := acc.Authorization
	if authz.UserID == 0 {
		return zero, errors.New("帳號未授權")
	}

	dc := authz.MainDC
	key, ok := authz.Keys[dc]
	if !ok || key.Zero() {
		// MainDC 的 key 缺失時，取任一非零 key 並同步更新 DC ID
		for dcID, k := range authz.Keys {
			if !k.Zero() {
				key = k
				dc = dcID
				ok = true
				break
			}
		}
	}
	if !ok || key.Zero() {
		return zero, errors.New("帳號無有效 auth key")
	}

	if dc <= 0 {
		dc = 2
	}
	keyID := key.ID()
	return session.Data{
		DC:        dc,
		AuthKey:   key[:],
		AuthKeyID: keyID[:],
		UserID:    int64(authz.UserID),
	}, nil
}

// StoreSessionData 以加密存儲持久化 session 資料
// （格式與 gotd session.Loader 一致，Worker 重連即可使用該授權）。
func (m *Manager) StoreSessionData(data session.Data) error {
	loader := session.Loader{Storage: m.Storage()}
	return loader.Save(context.Background(), &data)
}

// VerifySession 以全新連線驗證當前 session 是否已授權，
// 回傳帳號資訊。用於 tdata 匯入後的立即確認。
func (m *Manager) VerifySession(ctx context.Context) (*tg.User, error) {
	var user *tg.User
	err := m.Run(ctx, func(ctx context.Context, client *telegram.Client, api *tg.Client) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return err
		}
		if !status.Authorized || status.User == nil {
			return errors.New("session 未授權")
		}
		user = status.User
		return nil
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// UserDisplayName 帳號顯示名稱（拆出的輔助，避免前綴歧義）。
func UserDisplayName(u *tg.User) string {
	if u == nil {
		return ""
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	return name
}

// NewEncryptedStorage 建立 session 加密存儲（伺服器層 tdata 匯入用，
// 與 Manager 內部使用同一格式與金鑰）。
func NewEncryptedStorage(path string, key [32]byte) *EncryptedFileStorage {
	return &EncryptedFileStorage{Path: path, Key: key}
}

// SaveSessionData 以 gotd session.Loader 格式持久化 session 資料
// （授權 key + DC + UserID），供 Worker 重連時載入。
func SaveSessionData(storage *EncryptedFileStorage, data session.Data) error {
	loader := session.Loader{Storage: storage}
	return loader.Save(context.Background(), &data)
}

// LoadSessionData 從加密存儲讀回 session 資料（多賬號建卡時讀臨時登入檔用）。
func LoadSessionData(storage *EncryptedFileStorage) (session.Data, error) {
	loader := session.Loader{Storage: storage}
	data, err := loader.Load(context.Background())
	if err != nil {
		return session.Data{}, err
	}
	if data == nil {
		return session.Data{}, errors.New("telegram: session 資料為空")
	}
	return *data, nil
}
