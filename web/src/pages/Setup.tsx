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

// OOBE（首次設定）：網頁僅接受純 SSO，因此必須填寫唯一所有者信箱與 OIDC 設定；
// 後端驗證連線測試並寫入成功後才會在同一事務標記 OOBE 完成。
// 完成後不建立本地會話，直接導回登入頁以 SSO 登入。
export default function Setup({ onSuccess }: { onSuccess: () => void }) {
  const [ownerEmail, setOwnerEmail] = useState("");
  const [requireEmailVerified, setRequireEmailVerified] = useState(true);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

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
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<OIDCTestResult | null>(null);

  const oidcPayload = () => ({
    enabled: true,
    issuer: issuer.trim(),
    client_id: clientId.trim(),
    client_secret: clientSecret,
    redirect_url: redirectUrl.trim(),
    scopes: splitList(scopes),
    username_claim: usernameClaim.trim(),
    allowed_emails: splitList(allowedEmails),
    owner_email: ownerEmail.trim().toLowerCase(),
    require_email_verified: requireEmailVerified,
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
    const email = ownerEmail.trim().toLowerCase();
    if (!email || !/^[^\s@]+@[^\s@]+$/.test(email)) {
      setError("請填寫合法的所有者信箱（owner_email）");
      return;
    }
    if (!issuer.trim() || !clientId.trim() || !redirectUrl.trim()) {
      setError("請填寫 Issuer、Client ID 與 Redirect URL");
      return;
    }
    setBusy(true);
    try {
      await api.post("/api/setup", {
        owner_email: email,
        require_email_verified: requireEmailVerified,
        oidc: oidcPayload(),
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
            設定站點所有者信箱與 SSO（OIDC）登入；網頁不提供本地密碼登入。
          </p>
        </Card.Header>
        <Card.Content>
          <form onSubmit={submit} className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="setup-owner-email">所有者信箱（owner_email）</Label>
              <Input
                id="setup-owner-email"
                type="email"
                value={ownerEmail}
                onChange={(e) => setOwnerEmail(e.target.value)}
                placeholder="owner@example.com"
                autoComplete="email"
              />
              <p className="text-[11px] leading-relaxed text-dim">
                僅此信箱的 SSO 登入會被接受；比對前一律轉為小寫去空白。
              </p>
            </div>

            <label className="flex cursor-pointer items-start gap-2 text-xs leading-relaxed text-soft">
              <Checkbox
                className="mt-0.5"
                checked={requireEmailVerified}
                onCheckedChange={(c) => setRequireEmailVerified(c)}
              />
              <span>
                要求 IdP 明確宣告 email_verified=true（建議保持勾選；若 ID Token
                缺少此欄位會自動以 UserInfo 補抓）
              </span>
            </label>

            <div className="space-y-3 rounded-xl border border-line bg-panel2/40 p-3">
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
                  placeholder="https://archive.example.com/api/auth/oidc/callback"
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

            {error && <p className="text-xs text-red-500">{error}</p>}
            <p className="text-[11px] leading-relaxed text-dim">
              {"此頁面僅在尚未完成設定時出現，完成後永久停用。若服務將對外開放，建議先完成設定再開放存取。"}
            </p>
            <Button type="submit" variant="primary" fullWidth isDisabled={busy}>
              {busy ? "設定中…" : "完成設定並前往登入"}
            </Button>
          </form>
        </Card.Content>
      </Card>
    </div>
  );
}
