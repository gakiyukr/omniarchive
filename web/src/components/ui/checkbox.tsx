import * as React from "react";
import { Check } from "lucide-react";
import { cn } from "../../lib/utils";

export interface CheckboxProps {
  id?: string;
  checked?: boolean;
  disabled?: boolean;
  className?: string;
  onCheckedChange?: (checked: boolean) => void;
  "aria-label"?: string;
}

export const Checkbox = React.forwardRef<HTMLButtonElement, CheckboxProps>(
  ({ id, checked = false, disabled = false, className, onCheckedChange, ...rest }, ref) => (
    <button
      ref={ref}
      id={id}
      type="button"
      role="checkbox"
      aria-checked={checked}
      disabled={disabled}
      onClick={() => {
        if (!disabled) onCheckedChange?.(!checked);
      }}
      className={cn(
        "inline-flex h-4 w-4 shrink-0 cursor-pointer items-center justify-center rounded border transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-main/30 disabled:cursor-not-allowed disabled:opacity-45",
        checked
          ? "border-btn bg-btn text-btn-text"
          : "border-line bg-input text-transparent hover:border-main/40",
        className,
      )}
      {...rest}
    >
      <Check className="h-3 w-3 stroke-[2.75]" />
    </button>
  ),
);
Checkbox.displayName = "Checkbox";
