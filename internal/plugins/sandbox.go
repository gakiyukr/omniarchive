package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// SandboxRequest 為父進程交給隔離沙盒子進程的一次解析請求。
// 以 JSON 經 stdin 傳遞：腳本本身、目標 URL、代理與各項上限。
type SandboxRequest struct {
	Script       string        `json:"script"`
	TargetURL    string        `json:"target_url"`
	ProxyURL     string        `json:"proxy_url,omitempty"`
	Timeout      time.Duration `json:"timeout"`
	AllowPrivate bool          `json:"allow_private"`
}

// SandboxResponse 為沙盒子進程回傳的結果。錯誤一律以字串回報，
// 讓父進程能把「腳本錯誤」與「子進程被殺」區分開。
type SandboxResponse struct {
	Result  *ParseResult `json:"result,omitempty"`
	Handled bool         `json:"handled"`
	Error   string       `json:"error,omitempty"`
}

// errSandboxKilled 表示沙盒子進程被信號終止（通常是 RLIMIT_AS 觸發的 OOM kill）。
// 父進程據此回報可讀的錯誤，而不是一個含糊的退出碼。
var errSandboxKilled = errors.New("plugins: 沙盒子進程被終止（可能超出記憶體上限）")

// RunSandbox 為沙盒子進程的入口：從 stdin 讀請求、執行插件、把結果寫到 stdout。
// 由隱藏的 `plugin-sandbox` 子命令呼叫；只在獨立進程中執行，因此這裡可以
// 放心地讓 goja 吃掉記憶體——RLIMIT_AS 會先讓核心殺掉本進程。
func RunSandbox(stdin io.Reader, stdout io.Writer, logf func(string, ...any)) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxSandboxRequestBytes))
	if err != nil {
		return fmt.Errorf("plugins: 讀取沙盒請求失敗: %w", err)
	}
	var req SandboxRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("plugins: 沙盒請求格式錯誤: %w", err)
	}
	if logf != nil {
		logf("沙盒開始執行插件（腳本 %d 位元組，目標 %s）", len(req.Script), req.TargetURL)
	}

	eng := &Engine{
		Timeout:      req.Timeout,
		AllowPrivate: req.AllowPrivate,
	}
	ctx := WithProxyOverride(context.Background(), req.ProxyURL)

	// 必須走 ExecuteInProcess：沙盒子進程內若再啟沙盒會無限遞歸。
	// 子進程自身的記憶體上限已由 ApplySelfLimits 在啟動時套用。
	res, handled, execErr := eng.ExecuteInProcess(ctx, req.Script, req.TargetURL)

	resp := SandboxResponse{Handled: handled}
	if execErr != nil {
		resp.Error = execErr.Error()
	} else {
		resp.Result = res
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("plugins: 序列化沙盒結果失敗: %w", err)
	}
	if _, err := stdout.Write(out); err != nil {
		return fmt.Errorf("plugins: 寫入沙盒結果失敗: %w", err)
	}
	return nil
}

// maxSandboxRequestBytes 為父進程寫入沙盒 stdin 的上限：腳本上限加上 URL 與
// 其他欄位的餘裕，避免以異常大的請求撐爆子進程的讀取緩衝。
const maxSandboxRequestBytes = maxPluginScriptBytes + (64 << 10)
