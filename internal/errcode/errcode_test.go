package errcode

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"syscall"
	"testing"
)

var codeFormatRe = regexp.MustCompile(`^TGA-[A-Z]+-\d{4}$`)

// 驗證註冊表中所有錯誤碼格式合法、元資料齊全且 HTTP 狀態與續傳動作均非空。
func TestRegistryIntegrity(t *testing.T) {
	all := All()
	if len(all) < 40 {
		t.Fatalf("錯誤碼註冊表數量過少，僅 %d 筆", len(all))
	}
	seen := make(map[Code]bool, len(all))
	for _, m := range all {
		if !codeFormatRe.MatchString(string(m.Code)) {
			t.Errorf("錯誤碼格式不符 TGA-<CAT>-<NNNN>：%q", m.Code)
		}
		if seen[m.Code] {
			t.Errorf("重複的錯誤碼：%q", m.Code)
		}
		seen[m.Code] = true
		if m.Category == "" || m.Title == "" || m.ResumeAction == "" {
			t.Errorf("錯誤碼 %s 缺少必要元資料：%+v", m.Code, m)
		}
		if m.HTTPStatus < 200 || m.HTTPStatus > 599 {
			t.Errorf("錯誤碼 %s 的 HTTPStatus 非法：%d", m.Code, m.HTTPStatus)
		}
	}
}

// 驗證 CodedError 包裝與 errors.Is/CodeOf 解析。
func TestWrapAndCodeOf(t *testing.T) {
	root := errors.New("boom")
	wrapped := Wrap(ArcWrongPassword, "解壓密碼錯誤", root)
	if !errors.Is(wrapped, root) {
		t.Fatalf("Wrap 應保留 Unwrap 錯誤鏈")
	}
	if got := CodeOf(wrapped); got != ArcWrongPassword {
		t.Fatalf("預期 %s，得 %s", ArcWrongPassword, got)
	}
	if got := CodeOf(context.DeadlineExceeded); got != NetTimeout {
		t.Fatalf("DeadlineExceeded 應歸類為 %s，得 %s", NetTimeout, got)
	}
	if got := CodeOf(syscall.ENOSPC); got != DiskNoSpace {
		t.Fatalf("ENOSPC 應歸類為 %s，得 %s", DiskNoSpace, got)
	}
}

// 驗證常見斷點續傳與自動化場景的自動分類準確度。
func TestClassifyRepresentativeErrors(t *testing.T) {
	cases := []struct {
		name  string
		msg   string
		phase string
		want  Code
	}{
		{"密碼錯誤", "archive: 密碼錯誤（退出碼 2）", "extract", ArcWrongPassword},
		{"MTProto 限流", "rpcDoRequest: FLOOD_WAIT_35", "download", TGFloodWait},
		{"多端衝突", "AUTH_KEY_DUPLICATED: session used elsewhere", "download", TGSessionDup},
		{"檔案參照過期", "FILE_REFERENCE_EXPIRED", "download", TGFileRefExpired},
		{"Cloudflare 驗證", "external: MediaFire 觸發 Cloudflare 人機驗證（cf-mitigated: challenge）", "download", ExtChallenge},
		{"Xvfb 異常", "external: 有頭瀏覽器無法取得顯示：找不到 Xvfb", "download", ExtDisplayFailed},
		{"磁碟空間不足", "下載目錄可用空間不足（低於 1024 MB）", "download", DiskNoSpace},
		{"Rclone 未配置", "任務配置上傳但 rclone 未配置", "upload", UplNotConfigured},
		{"子節點超時", "原執行子節點離線，已自動回收重派", "", NodeOfflineTimeout},
		{"重啟恢復", "recovered after restart", "download", SysRestarted},
		{"HTTP 403", "external: HTTP 403", "download", NetForbidden},
		{"HTTP 404", "下載失敗: HTTP 404", "download", NetNotFound},
	}
	for _, tc := range cases {
		if got := ClassifyMessage(tc.msg, tc.phase); got != tc.want {
			t.Errorf("[%s] ClassifyMessage(%q, %q) = %s，預期 %s", tc.name, tc.msg, tc.phase, got, tc.want)
		}
	}
}

// 驗證 FromAPI 與既有簡碼向後相容並正確映射標準 TGA 錯誤碼。
func TestFromAPI(t *testing.T) {
	if got := FromAPI("NO_CREDENTIALS", "尚未配置憑證", http.StatusBadRequest); got != TGNoCredentials {
		t.Fatalf("NO_CREDENTIALS 應映射至 %s，得 %s", TGNoCredentials, got)
	}
	if got := FromAPI("CSRF", "CSRF 驗證失敗", http.StatusForbidden); got != AuthCSRF {
		t.Fatalf("CSRF 應映射至 %s，得 %s", AuthCSRF, got)
	}
	if got := FromAPI(string(ArcWrongPassword), "任意文案", http.StatusBadRequest); got != ArcWrongPassword {
		t.Fatalf("直接傳入標準碼應原樣保留，得 %s", got)
	}
}
