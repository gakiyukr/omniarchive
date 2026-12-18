import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { Check, ChevronDown } from "lucide-react";
import { cn } from "../../lib/utils";

export interface SelectOption {
  value: string;
  label: string;
  disabled?: boolean;
}

interface PopoverPos {
  top: number;
  left: number;
  width: number;
  maxHeight: number;
  placement: "bottom" | "top";
}

// CustomSelect：自研零依賴 Portal 下拉選單。
// 以 position: fixed + 視窗邊界碰撞偵測（空間不足自動往上展開）+ z-[90] 繪製於 body，
// 徹底杜絕在 Modal 或可捲動容器內被遮罩蓋住、偏移或裁切的問題。
export function CustomSelect({
  value,
  onValueChange,
  options,
  placeholder = "請選擇",
  disabled,
  className,
  id,
}: {
  value: string;
  onValueChange: (val: string) => void;
  options: SelectOption[];
  placeholder?: string;
  disabled?: boolean;
  className?: string;
  id?: string;
}) {
  const [open, setOpen] = useState(false);
  const [pos, setPos] = useState<PopoverPos | null>(null);
  const [activeIdx, setActiveIdx] = useState<number>(-1);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);

  const selected = options.find((o) => o.value === value);

  const computePos = useCallback(() => {
    const el = triggerRef.current;
    if (!el) return;
    const rect = el.getBoundingClientRect();
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    const gap = 6;
    const margin = 10;
    const desiredMaxH = 260;

    const spaceBelow = vh - rect.bottom - gap - margin;
    const spaceAbove = rect.top - gap - margin;
    const placement: "bottom" | "top" =
      spaceBelow < 160 && spaceAbove > spaceBelow ? "top" : "bottom";

    const maxHeight = Math.max(
      110,
      Math.min(desiredMaxH, placement === "bottom" ? spaceBelow : spaceAbove),
    );

    const width = Math.min(Math.max(rect.width, 160), vw - margin * 2);
    let left = rect.left;
    if (left + width > vw - margin) {
      left = Math.max(margin, vw - margin - width);
    }
    if (left < margin) left = margin;

    const top = placement === "bottom" ? rect.bottom + gap : rect.top - gap;
    setPos({ top, left, width, maxHeight, placement });
  }, []);

  useLayoutEffect(() => {
    if (!open) return;
    computePos();
    const curIdx = options.findIndex((o) => o.value === value && !o.disabled);
    setActiveIdx(curIdx >= 0 ? curIdx : options.findIndex((o) => !o.disabled));
  }, [open, computePos, options, value]);

  // 監聽視窗縮放、任何捲動容器捲動、外部點擊與鍵盤導覽
  useEffect(() => {
    if (!open) return;

    const onScrollOrResize = () => computePos();
    const onPointerDown = (e: PointerEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (triggerRef.current?.contains(target)) return;
      if (menuRef.current?.contains(target)) return;
      // 阻止事件繼續傳遞至外層 Modal 遮罩，避免「點一下收下拉選單」連帶關掉整個對話框
      e.stopPropagation();
      setOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        setOpen(false);
        triggerRef.current?.focus();
        return;
      }
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        const dir = e.key === "ArrowDown" ? 1 : -1;
        setActiveIdx((prev) => {
          if (options.length === 0) return -1;
          let idx = prev;
          for (let i = 0; i < options.length; i++) {
            idx = (idx + dir + options.length) % options.length;
            if (!options[idx].disabled) return idx;
          }
          return prev;
        });
        return;
      }
      if (e.key === "Enter" || e.key === " ") {
        if (activeIdx >= 0 && options[activeIdx] && !options[activeIdx].disabled) {
          e.preventDefault();
          onValueChange(options[activeIdx].value);
          setOpen(false);
          triggerRef.current?.focus();
        }
      }
    };

    window.addEventListener("resize", onScrollOrResize);
    window.addEventListener("scroll", onScrollOrResize, true);
    document.addEventListener("pointerdown", onPointerDown, true);
    document.addEventListener("keydown", onKeyDown, true);

    return () => {
      window.removeEventListener("resize", onScrollOrResize);
      window.removeEventListener("scroll", onScrollOrResize, true);
      document.removeEventListener("pointerdown", onPointerDown, true);
      document.removeEventListener("keydown", onKeyDown, true);
    };
  }, [open, computePos, options, activeIdx, onValueChange]);

  return (
    <>
      <button
        ref={triggerRef}
        id={id}
        type="button"
        role="combobox"
        aria-expanded={open}
        aria-haspopup="listbox"
        disabled={disabled}
        onClick={() => {
          if (!disabled) setOpen((v) => !v);
        }}
        className={cn(
          "inline-flex h-9 w-full min-w-0 cursor-pointer items-center justify-between gap-2 rounded-lg border border-line bg-input px-3 py-1.5 text-left text-sm text-main transition-colors hover:border-main/30 hover:bg-panel2/40 focus:outline-none focus:ring-2 focus:ring-main/25 disabled:cursor-not-allowed disabled:opacity-50",
          open && "border-main/40 ring-2 ring-main/20",
          className,
        )}
      >
        <span className={cn("min-w-0 flex-1 truncate", !selected && "text-dim2")}>
          {selected ? selected.label : placeholder}
        </span>
        <ChevronDown
          className={cn(
            "h-4 w-4 shrink-0 text-dim transition-transform duration-150",
            open && "rotate-180",
          )}
        />
      </button>

      {open &&
        pos &&
        createPortal(
          <div
            ref={menuRef}
            role="listbox"
            data-tgarch-popover="true"
            style={{
              position: "fixed",
              left: pos.left,
              width: pos.width,
              maxHeight: pos.maxHeight,
              ...(pos.placement === "bottom"
                ? { top: pos.top }
                : { bottom: window.innerHeight - pos.top }),
            }}
            className="animate-pop-in z-[90] overflow-y-auto rounded-xl border border-line bg-panel p-1 text-main shadow-xl ring-1 ring-black/5 dark:ring-white/10"
          >
            {options.length === 0 ? (
              <div className="px-3 py-2 text-xs text-dim">無可選項目</div>
            ) : (
              options.map((opt, idx) => {
                const isSelected = opt.value === value;
                const isActive = idx === activeIdx;
                return (
                  <button
                    key={`${opt.value}-${idx}`}
                    type="button"
                    role="option"
                    aria-selected={isSelected}
                    disabled={opt.disabled}
                    onMouseEnter={() => {
                      if (!opt.disabled) setActiveIdx(idx);
                    }}
                    onClick={() => {
                      if (opt.disabled) return;
                      onValueChange(opt.value);
                      setOpen(false);
                      triggerRef.current?.focus();
                    }}
                    className={cn(
                      "relative flex w-full cursor-pointer select-none items-center rounded-lg py-1.5 pl-8 pr-3 text-left text-sm transition-colors",
                      isActive ? "bg-panel2 text-main" : "text-soft hover:bg-panel2 hover:text-main",
                      isSelected && "font-medium text-main",
                      opt.disabled && "pointer-events-none opacity-45",
                    )}
                  >
                    <span className="absolute left-2.5 flex h-3.5 w-3.5 items-center justify-center">
                      {isSelected && <Check className="h-3.5 w-3.5 text-main" />}
                    </span>
                    <span className="min-w-0 flex-1 truncate">{opt.label}</span>
                  </button>
                );
              })
            )}
          </div>,
          document.body,
        )}
    </>
  );
}
