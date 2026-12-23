import { useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Lock, ShieldCheck } from "lucide-react";
import { api } from "../api";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";

// 登入方式狀態：由公開端點取得，決定顯示 SSO 按鈕與／或本地密碼表單。
interface OIDCStatus {
  enabled: boolean;
  issuer?: string;
  local_login_enabled: boolean;
}

// 登入頁：錯誤回應與鎖定狀態統一 401（不透露帳號資訊，架構 §7.1）。
// OIDC 啟用時以 SSO 為主入口；本地密碼表單僅在後端允許時顯示（救援路徑）。
export default function Login({ onSuccess }: { onSuccess: () => void }) {
  const [username, setUsername] = useState("admin");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [oidc, setOidc] = useState<OIDCStatus | null>(null);

  // 讀取登入方式；OIDC 回呼失敗時後端以 ?login_error= 帶回原因。
  useEffect(() => {
    api
      .get<OIDCStatus>("/api/auth/oidc/status")
      .then(setOidc)
      .catch(() => setOidc({ enabled: false, local_login_enabled: true }));

    const params = new URLSearchParams(window.location.search);
    const loginError = params.get("login_error");
    if (loginError) {
      setError(loginError);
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

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api.post("/api/auth/login", { username, password });
      onSuccess();
    } catch (err: any) {
      setError(err.message ?? "登入失敗");
    } finally {
      setBusy(false);
    }
  };

  const ssologin = () => {
    // 由後端產生 state/nonce/PKCE 後重定向至 IdP
    window.location.href = "/api/auth/oidc/start";
  };

  const localAllowed = oidc?.local_login_enabled !== false;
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

              {ssoEnabled && (
                <Button variant="primary" fullWidth onPress={ssologin}>
                  <ShieldCheck className="mr-2 h-4 w-4" />
                  使用 SSO 登入
                </Button>
              )}

              {ssoEnabled && localAllowed && (
                <div className="flex items-center gap-3">
                  <div className="h-px flex-1 bg-line" />
                  <span className="text-[11px] text-dim">或使用本地密碼</span>
                  <div className="h-px flex-1 bg-line" />
                </div>
              )}

              {localAllowed ? (
                <form onSubmit={submit} className="space-y-4">
                  <div className="space-y-1.5">
                    <Label htmlFor="login-user">使用者名稱</Label>
                    <Input
                      id="login-user"
                      value={username}
                      onChange={(e) => setUsername(e.target.value)}
                      placeholder="使用者名稱"
                      autoComplete="username"
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="login-pass">密碼</Label>
                    <Input
                      id="login-pass"
                      type="password"
                      value={password}
                      onChange={(e) => setPassword(e.target.value)}
                      placeholder="密碼"
                      autoComplete="current-password"
                    />
                  </div>
                  <Button
                    type="submit"
                    variant={ssoEnabled ? "secondary" : "primary"}
                    fullWidth
                    isDisabled={busy}
                  >
                    {busy ? "登入中…" : "登入"}
                  </Button>
                </form>
              ) : (
                !ssoEnabled && (
                  <p className="text-center text-xs text-red-500">
                    未啟用任何登入方式，請於伺服器檢查 SSO 設定或
                    local_login_enabled。
                  </p>
                )
              )}
            </div>
          )}
        </Card.Content>
      </Card>
    </div>
  );
}
