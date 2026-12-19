import { useEffect, useState } from "react";
import { ErrorCodeMeta, loadErrorCodeMap } from "../api";
import { errorCategoryLabel, resumeActionLabel } from "../lib/labels";
import { notify } from "./toast-provider";

interface ErrorCodeBadgeProps {
  code?: string | null;
  /** 精簡模式（表格內列使用，不額外展開標題與建議動作）。 */
  compact?: boolean;
  /** 是否在徽章旁一併展示「可自動重試／建議處置動作」（供詳情錯誤卡片使用）。 */
  showAction?: boolean;
}

/**
 * 顯示標準 TGA 錯誤碼徽章，點擊可複製代碼，滑鼠懸停檢視分類、是否可重試與斷點續傳建議動作。
 */
export function ErrorCodeBadge({ code, compact = false, showAction = false }: ErrorCodeBadgeProps) {
  const clean = (code ?? "").trim();
  const [meta, setMeta] = useState<ErrorCodeMeta | null>(null);

  useEffect(() => {
    if (!clean) return;
    let alive = true;
    loadErrorCodeMap().then((m) => {
      if (alive) setMeta(m[clean] ?? null);
    });
    return () => {
      alive = false;
    };
  }, [clean]);

  if (!clean) return null;

  const tooltipParts = [clean];
  if (meta) {
    tooltipParts.push(`${errorCategoryLabel(meta.category)}：${meta.title}`);
    tooltipParts.push(meta.retryable ? "可自動重試／續傳" : "不可自動重試");
    tooltipParts.push(`建議：${resumeActionLabel(meta.resume_action)}`);
  }
  tooltipParts.push("點擊複製代碼");

  const badgeTone = meta?.retryable
    ? "border-amber-400/50 bg-amber-500/10 text-amber-600 dark:text-amber-300"
    : "border-red-400/50 bg-red-500/10 text-red-600 dark:text-red-300";

  const buttonEl = (
    <button
      type="button"
      title={tooltipParts.join("\n")}
      onClick={(e) => {
        e.stopPropagation();
        navigator.clipboard?.writeText(clean);
        notify.info(`已複製錯誤碼 ${clean}`);
      }}
      className={`inline-flex shrink-0 whitespace-nowrap items-center rounded border font-mono transition hover:opacity-80 ${badgeTone} ${
        compact ? "px-1.5 py-0 text-[10px] leading-4" : "px-2 py-0.5 text-[11px]"
      }`}
    >
      {clean}
    </button>
  );

  if (!showAction) {
    return buttonEl;
  }

  return (
    <span className="inline-flex flex-wrap items-center gap-1.5">
      {buttonEl}
      {meta && (
        <>
          <span className="text-xs font-medium text-main">{meta.title}</span>
          <span className="rounded border border-line bg-panel2 px-1.5 py-0.5 text-[11px] text-soft">
            {meta.retryable ? "可續傳／重試" : "需人工處理"} · {resumeActionLabel(meta.resume_action)}
          </span>
        </>
      )}
    </span>
  );
}
