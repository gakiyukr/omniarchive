import { Button } from "@heroui/react/button";
import { Card } from "@heroui/react/card";
import { AlertTriangle } from "lucide-react";

const STATUS_TITLES: Record<number, string> = {
  401: "未授權或會話已過期",
  403: "權限不足",
  404: "找不到頁面或資源",
  500: "伺服器內部錯誤",
  503: "服務暫時不可用",
};

export function StatusPage({
  code = 500,
  message,
  onRetry,
}: {
  code?: number;
  message?: string;
  onRetry?: () => void;
}) {
  return (
    <div className="flex min-h-[60vh] items-center justify-center p-6">
      <Card className="w-full max-w-md border border-line bg-panel">
        <Card.Header className="flex flex-row items-center gap-3">
          <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-panel2 text-main">
            <AlertTriangle className="h-5 w-5" />
          </div>
          <div>
            <Card.Title className="text-base font-semibold">
              {code} · {STATUS_TITLES[code] ?? "發生錯誤"}
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              {message || "請稍後再試或重新整理頁面。"}
            </Card.Description>
          </div>
        </Card.Header>
        {onRetry && (
          <Card.Footer className="flex justify-end">
            <Button variant="primary" size="sm" onPress={onRetry}>
              重試
            </Button>
          </Card.Footer>
        )}
      </Card>
    </div>
  );
}
