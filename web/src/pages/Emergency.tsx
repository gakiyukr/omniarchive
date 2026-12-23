import { useState } from "react";
import { AlertTriangle, KeyRound } from "lucide-react";
import { api } from "../api";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";

// 從網址 hash 取出應急 token（格式 /emergency#<raw_token>）。
function readHashToken(): string {
  const raw = window.location.hash.replace(/^#/, "");
  return raw.trim();
}

// 應急登入頁：僅在 CLI 執行 `omniarchive admin emergency-login` 產生一次性連結後使用。
// 讀取 hash 中的 token 後立刻以 history.replaceState 清除網址列，避免留在瀏覽歷史／同步；
// 必須使用者點擊「確認應急登入」才送出請求，防止連結預覽爬蟲誤消費。
export default function Emergency() {
  const [token] = useState<string>(() => {
    const value = readHashToken();
    // 立即清除 hash，token 只保留在記憶體中
    if (window.location.hash) {
      window.history.replaceState(null, "", window.location.pathname);
    }
    return value;
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const confirm = async () => {
    if (!token) return;
    setBusy(true);
    setError("");
    try {
      await api.post("/api/auth/emergency", { token });
      window.location.replace("/");
    } catch (e: any) {
      setError(e.message ?? "應急登入失敗");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex min-h-screen items-center justify-center bg-app p-4">
      <Card className="w-full max-w-md border border-line bg-panel">
        <Card.Header className="items-center text-center">
          <div className="mb-2 flex h-10 w-10 items-center justify-center rounded-xl bg-amber-500/15 text-amber-600 dark:text-amber-400">
            <KeyRound className="h-5 w-5" />
          </div>
          <Card.Title className="text-lg font-semibold">CLI 應急登入</Card.Title>
          <p className="mt-1 text-xs text-dim">
            一次性連結 · 驗證通過後建立 2 小時有效的工作階段
          </p>
        </Card.Header>
        <Card.Content className="space-y-4">
          {!token ? (
            <p className="text-center text-sm text-red-500">
              網址缺少應急登入 token，請重新執行{" "}
              <span className="font-mono">omniarchive admin emergency-login</span>。
            </p>
          ) : (
            <>
              <div className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-soft">
                <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                <span>
                  此工作階段為應急用途，不會修改已鎖定的 owner_sub。修復 SSO
                  後建議立即登出並改回 SSO 登入。
                </span>
              </div>
              {error && <p className="text-xs text-red-500">{error}</p>}
              <Button
                variant="primary"
                fullWidth
                isDisabled={busy}
                onPress={confirm}
              >
                {busy ? "驗證中…" : "確認應急登入"}
              </Button>
            </>
          )}
        </Card.Content>
      </Card>
    </div>
  );
}
