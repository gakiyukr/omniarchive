import * as React from "react";
import { cn } from "../../lib/utils";

export type ButtonVariant = "primary" | "secondary" | "danger" | "ghost";
export type ButtonSize = "sm" | "md";

export interface ButtonProps
  extends Omit<React.ButtonHTMLAttributes<HTMLButtonElement>, "disabled"> {
  variant?: ButtonVariant;
  size?: ButtonSize;
  fullWidth?: boolean;
  isIconOnly?: boolean;
  isDisabled?: boolean;
  disabled?: boolean;
  /** 相容既有 HeroUI 風格的回調 */
  onPress?: () => void;
}

const VARIANT_CLASSES: Record<ButtonVariant, string> = {
  primary:
    "bg-btn text-btn-text border border-transparent shadow-xs hover:bg-btn-hover active:scale-[0.99]",
  secondary:
    "bg-panel text-main border border-line shadow-2xs hover:bg-panel2 active:bg-panel2h",
  danger:
    "bg-red-600 text-white border border-transparent shadow-xs hover:bg-red-500 active:bg-red-700",
  ghost:
    "bg-transparent text-soft border border-transparent hover:bg-panel2 hover:text-main",
};

const SIZE_CLASSES: Record<ButtonSize, string> = {
  sm: "h-8 px-3 text-xs gap-1.5 rounded-lg",
  md: "h-9 px-3.5 text-sm gap-2 rounded-lg",
};

export const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  (
    {
      className,
      variant = "secondary",
      size = "md",
      fullWidth = false,
      isIconOnly = false,
      isDisabled,
      disabled,
      onPress,
      onClick,
      type = "button",
      ...props
    },
    ref,
  ) => {
    const isOff = Boolean(isDisabled ?? disabled);
    return (
      <button
        ref={ref}
        type={type}
        disabled={isOff}
        onClick={(e) => {
          onClick?.(e);
          if (!e.defaultPrevented) {
            onPress?.();
          }
        }}
        className={cn(
          "inline-flex shrink-0 cursor-pointer select-none items-center justify-center font-medium transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-main/30 disabled:pointer-events-none disabled:opacity-45",
          VARIANT_CLASSES[variant],
          SIZE_CLASSES[size],
          isIconOnly && (size === "sm" ? "w-8 px-0" : "w-9 px-0"),
          fullWidth && "w-full",
          className,
        )}
        {...props}
      />
    );
  },
);

Button.displayName = "Button";
