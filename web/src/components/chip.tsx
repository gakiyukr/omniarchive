import { STATUS_LABELS } from "../lib/labels";
import { cn } from "../lib/utils";

type ChipTone = "default" | "accent" | "success" | "warning" | "danger";

const STATUS_TONES: Record<string, ChipTone> = {
  pending: "default",
  scanning: "accent",
  downloading: "accent",
  extracting: "accent",
  uploading: "accent",
  downloaded: "warning",
  extracted: "warning",
  paused: "warning",
  wrong_password: "warning",
  completed: "success",
  done: "success",
  success: "success",
  uploaded: "success",
  failed: "danger",
  failed_dl: "danger",
  failed_ex: "danger",
  failed_up: "danger",
  cancelled: "default",
  skipped: "default",
  none: "default",
  enabled: "success",
  disabled: "default",
};

const TONE_CLASSES: Record<ChipTone, string> = {
  default: "bg-panel2 text-soft border-line",
  accent: "bg-sky-500/12 text-sky-600 dark:text-sky-400 border-sky-500/25",
  success: "bg-emerald-500/12 text-emerald-700 dark:text-emerald-400 border-emerald-500/25",
  warning: "bg-amber-500/12 text-amber-700 dark:text-amber-400 border-amber-500/25",
  danger: "bg-red-500/12 text-red-700 dark:text-red-400 border-red-500/25",
};

export function StatusChip({
  status,
  label,
  className,
}: {
  status: string;
  label?: string;
  className?: string;
}) {
  const tone = STATUS_TONES[status] ?? "default";
  const text = label ?? STATUS_LABELS[status] ?? status;
  return (
    <span
      className={cn(
        "inline-flex items-center whitespace-nowrap rounded-full border px-2 py-0.5 text-[11px] font-medium leading-tight",
        TONE_CLASSES[tone],
        className,
      )}
    >
      {text}
    </span>
  );
}
