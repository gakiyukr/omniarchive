import { useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Lock, ShieldCheck } from "lucide-react";
import { api } from "../api";

// 登入方式狀態：由公開端點取得（網頁僅接受 OIDC SSO）。
interface OIDCStatus {
  enabled: boolean;
  issuer?: string;
}

// 後端回呼失敗時僅帶回固定錯誤碼，前端對應為可讀訊息。
const LOGIN_ERROR_MESSAGES: Record<string, string> = {
  owner_mismatch: "登入的帳號信箱與本站設定的所有者信箱不符，已拒絕登入。",
  email_unverified: "您的信箱尚未通過 IdP 驗證（email_verified 非 true），無法登入。",
  sub_mismatch: "登入的使用者識別（sub）與已鎖定的所有者不符，已拒絕登入。",
  oidc_failed: "SSO 登入失敗，請稍後再試；若持續發生請檢查伺服器日誌。",
};

function describeLoginError(code: string): string {
  return LOGIN_ERROR_MESSAGES[code] ?? "SSO 登入失敗，請重新嘗試。";
}

// 登入頁：純 SSO。沒有本地密碼表單；SSO 損壞時使用 CLI 一次性應急登入連結。
export default function Login({ onSuccess: _onSuccess }: { onSuccess: () => void }) {
  const [error, setError] = useState("");
  const [oidc, setOidc] = useState<OIDCStatus | null>(null);

  // 讀取登入方式；OIDC 回呼失敗時後端以 ?login_error=<固定錯誤碼> 帶回原因。
  useEffect(() => {
    api
      .get<OIDCStatus>("/api/auth/oidc/status")
      .then(setOidc)
      .catch(() => setOidc({ enabled: false }));

    const params = new URLSearchParams(window.location.search);
    const loginError = params.get("login_error");
    if (loginError) {
      setError(describeLoginError(loginError));
      // 清除網址參數，避免重新整理時重複顯示同一錯誤
      params.delete("login_error");
      const qs = params.toString();
      window.history.replaceState(
        {},
        "",
        window.location.pathname + (qs ? `?${qs}` : ""),
      );
    }
  }, []);

  const ssologin = () => {
    // 由後端產生 state/nonce/PKCE 後重定向至 IdP
    window.location.href = "/api/auth/oidc/start";
  };

  const ssoEnabled = Boolean(oidc?.enabled);
  let issuerHost = "";
  if (oidc?.issuer) {
    try {
      issuerHost = new URL(oidc.issuer).host;
    } catch {
      issuerHost = oidc.issuer;
    }
  }

  return (
    <div className="flex min-h-screen items-center justify-center bg-app p-4">
      <Card className="w-full max-w-sm border border-line bg-panel">
        <Card.Header className="items-center text-center">
          <div className="mb-2 flex h-10 w-10 items-center justify-center rounded-xl bg-btn text-btn-text">
            <Lock className="h-5 w-5" />
          </div>
          <Card.Title className="text-lg font-semibold">
            OmniArchive 管理介面
          </Card.Title>
          {ssoEnabled && issuerHost && (
            <p className="mt-1 text-xs text-dim">單一登入：{issuerHost}</p>
          )}
        </Card.Header>
        <Card.Content>
          {oidc === null ? (
            <p className="py-6 text-center text-xs text-dim">檢查登入方式…</p>
          ) : (
            <div className="space-y-4">
              {error && <p className="text-xs text-red-500">{error}</p>}

              {ssoEnabled ? (
                <Button variant="primary" fullWidth onPress={ssologin}>
                  <ShieldCheck className="mr-2 h-4 w-4" />
                  使用 SSO 登入
                </Button>
              ) : (
                <div className="space-y-2 text-center">
                  <p className="text-xs text-red-500">
                    尚未啟用 SSO，無法登入。
                  </p>
                  <p className="text-[11px] leading-relaxed text-dim">
                    請於伺服器完成首次設定（OOBE）或檢查 SSO 設定；若 SSO
                    已損壞，可執行{" "}
                    <span className="font-mono">
                      omniarchive admin emergency-login
                    </span>{" "}
                    取得一次性應急登入連結。
                  </p>
                </div>
              )}
            </div>
          )}
        </Card.Content>
      </Card>
    </div>
  );
}
