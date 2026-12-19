import { PasswordRow } from "../api";
import { Checkbox } from "./ui/checkbox";
import { Input } from "./ui/input";
import { Textarea } from "./ui/textarea";

export interface PasswordPickerValue {
  manualText: string;
  vaultIDs: number[];
  saveToVault: boolean;
  saveLabel: string;
}

export const EMPTY_PASSWORD_PICKER: PasswordPickerValue = {
  manualText: "",
  vaultIDs: [],
  saveToVault: false,
  saveLabel: "",
};

/** 將多行輸入解析為去重後的明文密碼清單。 */
export function parseManualPasswords(text: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of text.split(/\r?\n/)) {
    const s = raw.trim();
    if (!s || seen.has(s)) continue;
    seen.add(s);
    out.push(s);
  }
  return out;
}

/** 組裝提交給後端建任務／重試 API 的密碼欄位。 */
export function buildPasswordPayload(v: PasswordPickerValue): {
  password_mode: string;
  password_ids: number[];
  manual_passwords: string[];
  save_to_vault: boolean;
  save_label: string;
} {
  const manual = parseManualPasswords(v.manualText);
  const ids = v.vaultIDs.filter((id) => id > 0);
  let mode = "";
  if (manual.length > 0 && ids.length > 0) {
    mode = "mixed";
  } else if (manual.length > 0) {
    mode = "manual";
  } else if (ids.length > 0) {
    mode = "vault";
  }
  return {
    password_mode: mode,
    password_ids: ids,
    manual_passwords: manual,
    save_to_vault: manual.length > 0 && v.saveToVault,
    save_label: manual.length > 0 && v.saveToVault ? v.saveLabel.trim() : "",
  };
}

/**
 * 統一的解壓密碼選擇器：同時支援「手動輸入密碼（可多行、可順手存密碼庫）」與「從密碼庫勾選」，
 * 兩者可獨立使用亦可同時併用；執行解壓時會優先嘗試手動輸入的密碼，再依序嘗試密碼庫候選。
 */
export function ExtractPasswordPicker({
  value,
  onChange,
  passwords,
  title = "解壓密碼（可手動輸入或從密碼庫勾選，兩者可併用）",
}: {
  value: PasswordPickerValue;
  onChange: (next: PasswordPickerValue) => void;
  passwords: PasswordRow[];
  title?: string;
}) {
  const manualCount = parseManualPasswords(value.manualText).length;

  return (
    <div className="space-y-3 rounded-xl border border-line bg-panel2/40 p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <label className="text-xs font-medium text-main">{title}</label>
        <span className="text-[11px] text-dim">
          {manualCount === 0 && value.vaultIDs.length === 0
            ? "留空＝無密碼解壓"
            : `已設定：手動 ${manualCount} 組 · 密碼庫 ${value.vaultIDs.length} 組`}
        </span>
      </div>

      <div className="space-y-1.5">
        <label className="block text-[11px] font-medium text-soft">
          手動輸入密碼（每行一組，將優先嘗試）
        </label>
        <Textarea
          rows={2}
          className="font-mono text-xs"
          value={value.manualText}
          onChange={(e) => onChange({ ...value, manualText: e.target.value })}
          placeholder="直接輸入解壓密碼；支援多行輸入多組候選密碼（留空表示不手動輸入）"
        />
        {manualCount > 0 && (
          <div className="flex flex-wrap items-center gap-3 pt-0.5">
            <label className="flex cursor-pointer items-center gap-1.5 text-xs text-soft">
              <Checkbox
                checked={value.saveToVault}
                onCheckedChange={(c) =>
                  onChange({ ...value, saveToVault: c === true })
                }
              />
              <span>同時保存到密碼庫</span>
            </label>
            {value.saveToVault && (
              <Input
                className="h-7 max-w-xs text-xs"
                value={value.saveLabel}
                onChange={(e) =>
                  onChange({ ...value, saveLabel: e.target.value })
                }
                placeholder="密碼備註標籤（選填，預設用資料夾名）"
              />
            )}
          </div>
        )}
      </div>

      <div className="space-y-1.5">
        <div className="flex items-center justify-between">
          <label className="text-[11px] font-medium text-soft">
            從密碼庫勾選（可多選）
          </label>
          {passwords.length > 0 && value.vaultIDs.length > 0 && (
            <button
              type="button"
              className="text-[11px] text-dim hover:text-main hover:underline"
              onClick={() => onChange({ ...value, vaultIDs: [] })}
            >
              清除已選
            </button>
          )}
        </div>
        {passwords.length === 0 ? (
          <p className="text-xs text-dim">
            密碼庫目前為空——可直接在上方手動輸入密碼，或至「壓縮包與密碼」頁新增。
          </p>
        ) : (
          <div className="max-h-36 space-y-1.5 overflow-y-auto rounded-lg border border-line bg-panel p-2.5">
            {passwords.map((p) => (
              <label
                key={p.id}
                className="flex cursor-pointer items-center gap-2 text-xs text-soft"
              >
                <Checkbox
                  checked={value.vaultIDs.includes(p.id)}
                  onCheckedChange={(c) => {
                    const nextIDs =
                      c === true
                        ? value.vaultIDs.includes(p.id)
                          ? value.vaultIDs
                          : [...value.vaultIDs, p.id]
                        : value.vaultIDs.filter((x) => x !== p.id);
                    onChange({ ...value, vaultIDs: nextIDs });
                  }}
                />
                <span className="truncate font-medium text-main">{p.label}</span>
                {p.password && (
                  <code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[11px] text-main">
                    {p.password}
                  </code>
                )}
              </label>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
