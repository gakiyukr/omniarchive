import * as React from "react";
import { cn } from "../../lib/utils";

export interface SwitchProps {
  id?: string;
  checked?: boolean;
  disabled?: boolean;
  className?: string;
  onCheckedChange?: (checked: boolean) => void;
  "aria-label"?: string;
}

export const Switch = React.forwardRef<HTMLButtonElement, SwitchProps>(
  ({ id, checked = false, disabled = false, className, onCheckedChange, ...rest }, ref) => (
    <button
      ref={ref}
      id={id}
      type="button"
      role="switch"
      aria-checked={checked}
      disabled={disabled}
      onClick={() => {
        if (!disabled) onCheckedChange?.(!checked);
      }}
      className={cn(
        "inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent p-0.5 transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-main/30 disabled:cursor-not-allowed disabled:opacity-45",
        checked ? "bg-btn" : "bg-panel2h",
        className,
      )}
      {...rest}
    >
      <span
        className={cn(
          "pointer-events-none block h-4 w-4 rounded-full bg-panel shadow-xs transition-transform",
          checked ? "translate-x-4 bg-btn-text" : "translate-x-0",
        )}
      />
    </button>
  ),
);
Switch.displayName = "Switch";
