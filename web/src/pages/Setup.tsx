import { useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { api } from "../api";
import { ShieldCheck } from "lucide-react";

// OOBE 的 OIDC 連線測試結果（與設定頁相同格式）。
interface OIDCTestResult {
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  jwks_keys: number;
  client_credentials_ok: boolean;
  note?: string;
}

// 把逗號（或換行）分隔的清單拆成陣列，去除空白與空項。
function splitList(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((v) => v.trim())
    .filter(Boolean);
}

// OOBE（首次初始化）：在尚未設定管理員憑證時取代登入頁，
// 由使用者自行指定本地管理員帳號，並可選擇一併設定 SSO（OIDC）。
// 成功後直接進入主介面（後端同時發放會話），OOBE 端點隨即永久停用。
export default function Setup({
  suggestedUsername,
  onSuccess,
}: {
  suggestedUsername: string;
  onSuccess: () => void;
}) {
  const [username, setUsername] = useState(suggestedUsername || "admin");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  // 可選的 SSO 設定：預設不啟用，勾選後展開欄位並可測試連線。
  const [ssoEnabled, setSsoEnabled] = useState(false);
  const [issuer, setIssuer] = useState("");
  const [clientId, setClientId] = useState("");
  const [clientSecret, setClientSecret] = useState("");
  const [redirectUrl, setRedirectUrl] = useState(
    typeof window !== "undefined"
      ? `${window.location.origin}/api/auth/oidc/callback`
      : "",
  );
  const [scopes, setScopes] = useState("openid, profile, email");
  const [usernameClaim, setUsernameClaim] = useState("preferred_username");
  const [allowedEmails, setAllowedEmails] = useState("");
  const [keepLocalLogin, setKeepLocalLogin] = useState(true);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<OIDCTestResult | null>(null);

  const oidcPayload = () => ({
    enabled: ssoEnabled,
    issuer: issuer.trim(),
    client_id: clientId.trim(),
    client_secret: clientSecret,
    redirect_url: redirectUrl.trim(),
    scopes: splitList(scopes),
    username_claim: usernameClaim.trim(),
    allowed_emails: splitList(allowedEmails),
    local_login_enabled: keepLocalLogin,
  });

  const testOIDC = async () => {
    setTesting(true);
    setTestResult(null);
    setError("");
    try {
      const res = await api.post<{ ok: boolean; result: OIDCTestResult }>(
        "/api/setup/oidc/test",
        oidcPayload(),
      );
      setTestResult(res.result);
    } catch (err: any) {
      setError(err.message ?? "SSO 連線測試失敗");
    } finally {
      setTesting(false);
    }
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError("");
    if (password.length < 8) {
      setError("密碼長度至少 8 個字元");
      return;
    }
    if (password !== confirm) {
      setError("兩次輸入的密碼不一致");
      return;
    }
    setBusy(true);
    try {
      await api.post("/api/setup", {
        username,
        password,
        ...(ssoEnabled ? { oidc: oidcPayload() } : {}),
      });
      onSuccess();
    } catch (err: any) {
      setError(err.message ?? "初始化失敗");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex min-h-screen items-center justify-center bg-app p-4">
      <Card className="w-full max-w-lg border border-line bg-panel">
        <Card.Header className="items-center text-center">
          <div className="mb-2 flex h-10 w-10 items-center justify-center rounded-xl bg-btn text-btn-text">
            <ShieldCheck className="h-5 w-5" />
          </div>
          <Card.Title className="text-lg font-semibold">首次設定</Card.Title>
          <p className="mt-1 text-xs text-dim">
            建立本地管理員帳號，完成後即可登入；也可在此一併設定 SSO。
          </p>
        </Card.Header>
        <Card.Content>
          <form onSubmit={submit} className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="setup-user">使用者名稱</Label>
              <Input
                id="setup-user"
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                placeholder="3–32 個英文字母、數字、底線、點或連字號"
                autoComplete="username"
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="setup-pass">密碼</Label>
              <Input
                id="setup-pass"
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="至少 8 個字元"
                autoComplete="new-password"
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="setup-confirm">確認密碼</Label>
              <Input
                id="setup-confirm"
                type="password"
                value={confirm}
                onChange={(e) => setConfirm(e.target.value)}
                placeholder="再次輸入密碼"
                autoComplete="new-password"
              />
            </div>

            {/* 可選 SSO（OIDC）：保存前必須通過連線測試 */}
            <div className="space-y-3 rounded-xl border border-line bg-panel2/40 p-3">
              <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                <Checkbox
                  checked={ssoEnabled}
                  onCheckedChange={(c) => {
                    setSsoEnabled(c);
                    setTestResult(null);
                  }}
                />
                <span>同時設定 SSO（OIDC 單一登入）</span>
              </label>
              {ssoEnabled && (
                <div className="space-y-3">
                  <p className="text-[11px] leading-relaxed text-dim">
                    {"支援 Authentik、Keycloak、Authelia、Google 等標準 OIDC Provider。Redirect URL 必須先在 IdP 端註冊；完成前會驗證 discovery、JWKS 與 client 憑證。"}
                  </p>
                  <div className="space-y-1.5">
                    <Label htmlFor="setup-issuer">Issuer</Label>
                    <Input
                      id="setup-issuer"
                      value={issuer}
                      onChange={(e) => setIssuer(e.target.value)}
                      placeholder="https://auth.example.com/application/o/omniarchive/"
                    />
                    <p className="text-[11px] leading-relaxed text-dim">
                      可填 Issuer URL，或完整 discovery 網址（結尾 /.well-known/openid-configuration）。
                    </p>
                  </div>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <Label htmlFor="setup-client-id">Client ID</Label>
                      <Input
                        id="setup-client-id"
                        value={clientId}
                        onChange={(e) => setClientId(e.target.value)}
                        placeholder="omniarchive"
                      />
                    </div>
                    <div className="space-y-1.5">
                      <Label htmlFor="setup-client-secret">Client Secret</Label>
                      <Input
                        id="setup-client-secret"
                        type="password"
                        value={clientSecret}
                        onChange={(e) => setClientSecret(e.target.value)}
                        placeholder="public client 可留空"
                        autoComplete="new-password"
                      />
                    </div>
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="setup-redirect">Redirect URL</Label>
                    <Input
                      id="setup-redirect"
                      value={redirectUrl}
                      onChange={(e) => setRedirectUrl(e.target.value)}
                      placeholder="https://tg.example.com/api/auth/oidc/callback"
                    />
                  </div>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <Label htmlFor="setup-scopes">Scopes</Label>
                      <Input
                        id="setup-scopes"
                        value={scopes}
                        onChange={(e) => setScopes(e.target.value)}
                        placeholder="openid, profile, email"
                      />
                    </div>
                    <div className="space-y-1.5">
                      <Label htmlFor="setup-claim">Username claim</Label>
                      <Input
                        id="setup-claim"
                        value={usernameClaim}
                        onChange={(e) => setUsernameClaim(e.target.value)}
                        placeholder="preferred_username"
                      />
                    </div>
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="setup-emails">Email 白名單（可選）</Label>
                    <Input
                      id="setup-emails"
                      value={allowedEmails}
                      onChange={(e) => setAllowedEmails(e.target.value)}
                      placeholder="逗號分隔；留空代表不限制"
                    />
                  </div>
                  <label className="flex cursor-pointer items-start gap-2 text-xs leading-relaxed text-soft">
                    <Checkbox
                      className="mt-0.5"
                      checked={keepLocalLogin}
                      onCheckedChange={(c) => setKeepLocalLogin(c)}
                    />
                    <span>
                      保留本地管理員密碼登入（救援入口；建議保持勾選，避免 IdP
                      設定有誤時無法登入）
                    </span>
                  </label>
                  {testResult && (
                    <div className="rounded-lg border border-line bg-panel px-3 py-2 text-[11px] leading-relaxed text-soft">
                      <p>Issuer：{testResult.issuer}</p>
                      <p>授權端點：{testResult.authorization_endpoint}</p>
                      <p>Token 端點：{testResult.token_endpoint}</p>
                      <p>
                        JWKS 金鑰：{testResult.jwks_keys} 把 · Client 認證：
                        {testResult.client_credentials_ok ? "通過" : "失敗"}
                      </p>
                      {testResult.note && (
                        <p className="text-dim">{testResult.note}</p>
                      )}
                    </div>
                  )}
                  <div className="flex justify-end">
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      isDisabled={testing}
                      onPress={testOIDC}
                    >
                      {testing ? "測試中…" : "測試 SSO 連線"}
                    </Button>
                  </div>
                </div>
              )}
            </div>

            {error && <p className="text-xs text-red-500">{error}</p>}
            <p className="text-[11px] leading-relaxed text-dim">
              {"此頁面僅在尚未設定管理員帳號時出現，完成後永久停用。若服務對外開放，建議先在伺服器執行 omniarchive admin init 完成設定，再開放存取。"}
            </p>
            <Button type="submit" variant="primary" fullWidth isDisabled={busy}>
              {busy ? "設定中…" : "完成設定"}
            </Button>
          </form>
        </Card.Content>
      </Card>
    </div>
  );
}
