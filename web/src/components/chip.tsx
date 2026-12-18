import { Chip } from "@heroui/react/chip";
import { STATUS_LABELS } from "../lib/labels";

type ChipColor = "default" | "accent" | "success" | "warning" | "danger";

const STATUS_COLORS: Record<string, ChipColor> = {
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

export function StatusChip({
  status,
  label,
}: {
  status: string;
  label?: string;
}) {
  const color = STATUS_COLORS[status] ?? "default";
  const text = label ?? STATUS_LABELS[status] ?? status;
  return (
    <Chip size="sm" variant="soft" color={color}>
      {text}
    </Chip>
  );
}
