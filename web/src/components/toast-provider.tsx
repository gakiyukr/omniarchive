import { ReactNode } from "react";
import { Toast, toast } from "@heroui/react/toast";

const recentToasts = new Map<string, number>();
const DEDUP_WINDOW_MS = 2500;

function shouldEmit(kind: string, message: string): boolean {
  const key = `${kind}:${message}`;
  const now = Date.now();
  const prev = recentToasts.get(key);
  if (prev && now - prev < DEDUP_WINDOW_MS) {
    return false;
  }
  recentToasts.set(key, now);
  return true;
}

export const notify = {
  success(message: string) {
    if (!message || !shouldEmit("success", message)) return;
    toast.success(message);
  },
  error(message: string) {
    if (!message || !shouldEmit("error", message)) return;
    toast.danger(message);
  },
  info(message: string) {
    if (!message || !shouldEmit("info", message)) return;
    toast.info(message);
  },
};

export function ToastProvider({ children }: { children: ReactNode }) {
  return (
    <>
      <Toast.Provider placement="top end" maxVisibleToasts={4} />
      {children}
    </>
  );
}
