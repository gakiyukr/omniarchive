import { useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { api } from "../api";
import { ShieldCheck } from "lucide-react";

// OOBE（首次初始化）：在尚未設定管理員憑證時取代登入頁，
// 由使用者自行指定使用者名稱與密碼；成功後直接進入主介面（後端同時發放會話）。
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
      await api.post("/api/setup", { username, password });
      onSuccess();
    } catch (err: any) {
      setError(err.message ?? "初始化失敗");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex min-h-screen items-center justify-center bg-app p-4">
      <Card className="w-full max-w-md border border-line bg-panel">
        <Card.Header className="items-center text-center">
          <div className="mb-2 flex h-10 w-10 items-center justify-center rounded-xl bg-btn text-btn-text">
            <ShieldCheck className="h-5 w-5" />
          </div>
          <Card.Title className="text-lg font-semibold">首次設定</Card.Title>
          <p className="mt-1 text-xs text-dim">
            建立管理員帳號，完成後即可登入。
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
            {error && <p className="text-xs text-red-500">{error}</p>}
            <p className="text-[11px] leading-relaxed text-dim">
              {"此頁面僅在尚未設定管理員帳號時出現。若服務對外開放，建議先在伺服器執行 tg-archive admin init 完成設定，再開放存取。"}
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
