package service

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// AccountPool 以「逐任務輪詢」方式在啟用賬號間分配下載連線：
// 每次任務開始時 Worker 調用 NextFetcher 取得一個賬號的 Fetcher，
// 整個任務的下載階段固定使用該賬號，攤平單賬號的 API 調用量。
//
// 每次選擇都即時讀取啟用賬號列表（單行索引查詢，成本低），
// Web 新增/停用賬號即刻對下一個任務生效，無需重啟。
// 某賬號 Manager 構建失敗（如憑證缺失）時跳過並嘗試下一個；
// 全部失敗或無啟用賬號時回 (0, nil, nil)——Worker 回退默認單賬號。
type AccountPool struct {
	svc *AccountService
	rr  atomic.Uint64
}

// NewAccountPool 建立分流池。
func NewAccountPool(svc *AccountService) *AccountPool {
	return &AccountPool{svc: svc}
}

// NextFetcher 輪詢返回 (賬號 ID, Fetcher)；無可用賬號時 (0, nil, nil)。
func (p *AccountPool) NextFetcher(ctx context.Context) (int64, telegram.Fetcher, error) {
	accs, err := p.svc.EnabledAccounts(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("讀取賬號列表失敗: %w", err)
	}
	if len(accs) == 0 {
		return 0, nil, nil
	}
	var lastErr error
	for attempt := 0; attempt < len(accs); attempt++ {
		idx := int(p.rr.Add(1)) % len(accs)
		acc := accs[idx]
		mgr, err := p.svc.ManagerFor(ctx, acc)
		if err != nil {
			lastErr = err
			continue // 該賬號憑證缺失等，嘗試下一個
		}
		p.svc.MarkUsed(ctx, acc.ID)
		return acc.ID, mgr, nil
	}
	return 0, nil, fmt.Errorf("無可用賬號構建下載連線（共 %d 張啟用卡片）: %w", len(accs), lastErr)
}

// FetcherForAccount 取得指定本機啟用帳號的 Fetcher（若該帳號已綁定至遠端節點則直接回錯拒絕）。
func (p *AccountPool) FetcherForAccount(ctx context.Context, accountID int64) (telegram.Fetcher, error) {
	if accountID <= 0 {
		return nil, fmt.Errorf("無效帳號 ID: %d", accountID)
	}
	mgr, err := p.svc.ManagerByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	p.svc.MarkUsed(ctx, accountID)
	return mgr, nil
}

// HasAnyAccount 回報帳號服務是否已接管帳號管理（true 時呼叫方禁止回退舊版 session.enc）。
func (p *AccountPool) HasAnyAccount(ctx context.Context) bool {
	if p == nil || p.svc == nil {
		return false
	}
	has, err := p.svc.HasAnyAccount(ctx)
	return err == nil && has
}

// IsLocalAccountActive 回報指定帳號是否仍為啟用且歸屬中控本機（供即時監聽巡檢使用，避免輪詢誤斷重連）。
func (p *AccountPool) IsLocalAccountActive(ctx context.Context, accountID int64) bool {
	if p == nil || p.svc == nil {
		return false
	}
	return p.svc.IsLocalAccountActive(ctx, accountID)
}
