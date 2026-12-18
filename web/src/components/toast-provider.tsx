import { ReactNode, useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { CheckCircle2, Info, X, XCircle } from "lucide-react";
import { cn } from "../lib/utils";

type ToastKind = "success" | "error" | "info";

interface ToastItem {
  id: number;
  kind: ToastKind;
  message: string;
}

const recentToasts = new Map<string, number>();
const DEDUP_WINDOW_MS = 2500;
let seq = 1;
const listeners = new Set<(item: ToastItem) => void>();

function emit(kind: ToastKind, message: string) {
  if (!message) return;
  const key = `${kind}:${message}`;
  const now = Date.now();
  const prev = recentToasts.get(key);
  if (prev && now - prev < DEDUP_WINDOW_MS) return;
  recentToasts.set(key, now);

  const item: ToastItem = { id: seq++, kind, message };
  listeners.forEach((fn) => fn(item));
}

export const notify = {
  success(message: string) {
    emit("success", message);
  },
  error(message: string) {
    emit("error", message);
  },
  info(message: string) {
    emit("info", message);
  },
};

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([]);

  useEffect(() => {
    const onAdd = (item: ToastItem) => {
      setItems((prev) => [...prev.slice(-3), item]);
      window.setTimeout(() => {
        setItems((prev) => prev.filter((x) => x.id !== item.id));
      }, item.kind === "error" ? 5000 : 3200);
    };
    listeners.add(onAdd);
    return () => {
      listeners.delete(onAdd);
    };
  }, []);

  const dismiss = (id: number) =>
    setItems((prev) => prev.filter((x) => x.id !== id));

  return (
    <>
      {children}
      {items.length > 0 &&
        createPortal(
          <div className="pointer-events-none fixed right-4 top-4 z-[100] flex w-full max-w-sm flex-col gap-2">
            {items.map((t) => (
              <div
                key={t.id}
                role="status"
                className={cn(
                  "animate-pop-in pointer-events-auto flex items-start gap-2.5 rounded-xl border bg-panel px-3.5 py-2.5 text-sm text-main shadow-lg ring-1 ring-black/5 dark:ring-white/10",
                  t.kind === "success" && "border-emerald-500/35",
                  t.kind === "error" && "border-red-500/40",
                  t.kind === "info" && "border-line",
                )}
              >
                {t.kind === "success" && (
                  <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-500" />
                )}
                {t.kind === "error" && (
                  <XCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-500" />
                )}
                {t.kind === "info" && (
                  <Info className="mt-0.5 h-4 w-4 shrink-0 text-sky-500" />
                )}
                <span className="min-w-0 flex-1 break-words text-xs leading-relaxed text-main">
                  {t.message}
                </span>
                <button
                  type="button"
                  onClick={() => dismiss(t.id)}
                  className="shrink-0 cursor-pointer rounded p-0.5 text-dim hover:bg-panel2 hover:text-main"
                  aria-label="關閉通知"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>
            ))}
          </div>,
          document.body,
        )}
    </>
  );
}
