import { useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Lock } from "lucide-react";
import { api } from "../api";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";

// 登入頁：錯誤回應與鎖定狀態統一 401（不透露帳號資訊，架構 §7.1）。
export default function Login({ onSuccess }: { onSuccess: () => void }) {
  const [username, setUsername] = useState("admin");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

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

  return (
    <div className="flex min-h-screen items-center justify-center bg-app p-4">
      <Card className="w-full max-w-sm border border-line bg-panel">
        <Card.Header className="items-center text-center">
          <div className="mb-2 flex h-10 w-10 items-center justify-center rounded-xl bg-btn text-btn-text">
            <Lock className="h-5 w-5" />
          </div>
          <Card.Title className="text-lg font-semibold">
            tg-archive 管理介面
          </Card.Title>
          <Card.Description className="text-xs text-dim">
            請輸入管理員帳號與密碼以繼續
          </Card.Description>
        </Card.Header>
        <Card.Content>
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
            {error && <p className="text-xs text-red-500">{error}</p>}
            <Button
              type="submit"
              variant="primary"
              fullWidth
              isDisabled={busy}
            >
              {busy ? "登入中…" : "登入"}
            </Button>
          </form>
        </Card.Content>
        <Card.Footer className="justify-center">
          <p className="text-center text-xs text-dim">
            初始密碼見資料目錄 admin_password.txt 或啟動日誌
          </p>
        </Card.Footer>
      </Card>
    </div>
  );
}
