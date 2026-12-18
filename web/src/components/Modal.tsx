import { ReactNode } from "react";
import { Modal as HeroModal } from "@heroui/react/modal";

export interface ModalProps {
  open: boolean;
  onClose: () => void;
  title: string;
  subtitle?: string;
  size?: "md" | "lg" | "xl";
  footer?: ReactNode;
  children: ReactNode;
}

const SIZE_MAP = {
  md: "md",
  lg: "lg",
  xl: "cover",
} as const;

export default function Modal({
  open,
  onClose,
  title,
  subtitle,
  size = "lg",
  footer,
  children,
}: ModalProps) {
  return (
    <HeroModal.Backdrop
      isOpen={open}
      onOpenChange={(isOpen) => {
        if (!isOpen) onClose();
      }}
    >
      <HeroModal.Container
        size={SIZE_MAP[size]}
        placement="center"
        scroll="inside"
      >
        <HeroModal.Dialog className={size === "xl" ? "max-w-4xl" : undefined}>
          <HeroModal.CloseTrigger />
          <HeroModal.Header>
            <HeroModal.Heading>{title}</HeroModal.Heading>
            {subtitle && (
              <p className="mt-0.5 truncate text-xs text-dim">{subtitle}</p>
            )}
          </HeroModal.Header>
          <HeroModal.Body className="space-y-4">{children}</HeroModal.Body>
          {footer && (
            <HeroModal.Footer className="flex flex-wrap justify-end gap-2">
              {footer}
            </HeroModal.Footer>
          )}
        </HeroModal.Dialog>
      </HeroModal.Container>
    </HeroModal.Backdrop>
  );
}

export const inputClass =
  "w-full rounded-lg border border-line bg-input px-3 py-1.5 text-sm text-main outline-none focus:ring-2 focus:ring-main/25";
export const selectClass = inputClass;
export const primaryBtn =
  "rounded-lg bg-btn px-3 py-1.5 text-sm font-medium text-btn-text transition hover:bg-btn-hover disabled:opacity-50";
export const secondaryBtn =
  "rounded-lg border border-line bg-panel px-3 py-1.5 text-sm text-soft transition hover:bg-panel2 disabled:opacity-50";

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
    <label className="block space-y-1 text-sm">
      <span className="block text-xs font-medium text-soft">{label}</span>
      {children}
      {hint && <span className="block text-xs text-dim">{hint}</span>}
    </label>
  );
}
