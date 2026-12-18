import { ReactNode, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { X } from "lucide-react";
import { cn } from "../lib/utils";

export interface ModalProps {
  open: boolean;
  onClose: () => void;
  title: string;
  subtitle?: string;
  size?: "sm" | "md" | "lg" | "xl";
  dismissable?: boolean;
  /** 覆寫 z-index（預設依開啟堆疊層級自動遞增，從 50 起算） */
  zIndex?: number;
  footer?: ReactNode;
  children: ReactNode;
}

const SIZE_CLASSES: Record<NonNullable<ModalProps["size"]>, string> = {
  sm: "max-w-md",
  md: "max-w-lg",
  lg: "max-w-2xl",
  xl: "max-w-4xl",
};

// 全域 Modal 堆疊追蹤：確保多層 Modal 同時開啟時，ESC 僅關閉最頂層、
// 且只在全部 Modal 關閉後才恢復最初的 document.body.style.overflow（杜絕雙層關閉鎖死捲軸）。
const openModalStack: number[] = [];
let nextModalToken = 1;
let savedBodyOverflow: string | null = null;

export default function Modal({
  open,
  onClose,
  title,
  subtitle,
  size = "lg",
  dismissable = true,
  zIndex,
  footer,
  children,
}: ModalProps) {
  const tokenRef = useRef<number>(0);
  const [layerIndex, setLayerIndex] = useState(0);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const dismissableRef = useRef(dismissable);
  dismissableRef.current = dismissable;

  useEffect(() => {
    if (!open) return;
    const tok = nextModalToken++;
    tokenRef.current = tok;
    if (openModalStack.length === 0) {
      savedBodyOverflow = document.body.style.overflow;
      document.body.style.overflow = "hidden";
    }
    openModalStack.push(tok);
    setLayerIndex(openModalStack.length - 1);

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      if (openModalStack[openModalStack.length - 1] !== tok) return;
      if (!dismissableRef.current) return;
      e.preventDefault();
      onCloseRef.current();
    };
    window.addEventListener("keydown", onKeyDown);

    return () => {
      window.removeEventListener("keydown", onKeyDown);
      const idx = openModalStack.indexOf(tok);
      if (idx >= 0) openModalStack.splice(idx, 1);
      if (openModalStack.length === 0) {
        document.body.style.overflow = savedBodyOverflow ?? "";
        savedBodyOverflow = null;
      }
    };
  }, [open]);

  if (!open) return null;

  const computedZ = zIndex ?? 50 + layerIndex * 10;

  return createPortal(
    <div
      style={{ zIndex: computedZ }}
      className="animate-fade-in fixed inset-0 flex items-center justify-center p-4 sm:p-6"
      role="dialog"
      aria-modal="true"
      aria-label={title}
    >
      {/* 半透明背景遮罩 */}
      <div
        className="fixed inset-0 bg-black/55 backdrop-blur-[2px]"
        onMouseDown={(e) => {
          if (e.target === e.currentTarget && dismissable) {
            onClose();
          }
        }}
      />

      {/* 彈窗主體：固定最大高度、內部彈性捲動、絕不遮擋 z-[90] 下拉選單 */}
      <div
        className={cn(
          "animate-pop-in relative flex max-h-[88vh] w-full min-w-0 flex-col overflow-hidden rounded-2xl border border-line bg-panel text-main shadow-2xl ring-1 ring-black/5 dark:ring-white/10",
          SIZE_CLASSES[size],
        )}
      >
        <div className="flex shrink-0 items-start justify-between gap-4 border-b border-line px-6 py-4">
          <div className="min-w-0 flex-1">
            <h2 className="text-base font-semibold leading-snug text-main">
              {title}
            </h2>
            {subtitle && (
              <p className="mt-1 text-xs leading-relaxed text-dim">{subtitle}</p>
            )}
          </div>
          {dismissable && (
            <button
              type="button"
              onClick={onClose}
              aria-label="關閉彈窗"
              className="inline-flex h-8 w-8 shrink-0 cursor-pointer items-center justify-center rounded-lg text-dim transition-colors hover:bg-panel2 hover:text-main"
            >
              <X className="h-4 w-4" />
            </button>
          )}
        </div>

        <div className="min-w-0 flex-1 space-y-4 overflow-y-auto px-6 py-5">
          {children}
        </div>

        {footer && (
          <div className="flex shrink-0 flex-wrap items-center justify-end gap-2 border-t border-line bg-panel2/30 px-6 py-3.5">
            {footer}
          </div>
        )}
      </div>
    </div>,
    document.body,
  );
}

export const inputClass =
  "flex h-9 w-full min-w-0 rounded-lg border border-line bg-input px-3 py-1.5 text-sm text-main placeholder:text-dim2 outline-none transition-colors focus:border-main/40 focus:ring-2 focus:ring-main/20 disabled:cursor-not-allowed disabled:opacity-50";
export const selectClass = inputClass;
export const primaryBtn =
  "inline-flex h-9 shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-lg bg-btn px-3.5 text-sm font-medium text-btn-text transition hover:bg-btn-hover disabled:pointer-events-none disabled:opacity-45";
export const secondaryBtn =
  "inline-flex h-9 shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-line bg-panel px-3.5 text-sm font-medium text-main transition hover:bg-panel2 disabled:pointer-events-none disabled:opacity-45";

export function Field({
  label,
  hint,
  children,
}: {
  label: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    <div className="min-w-0 space-y-1.5 text-sm">
      <div className="text-xs font-medium text-soft">{label}</div>
      {children}
      {hint && <p className="break-words text-[11px] leading-relaxed text-dim">{hint}</p>}
    </div>
  );
}
