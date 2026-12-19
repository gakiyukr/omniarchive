// 統一全站「預設上傳目標／單選驅動器＋遠端路徑」的顯示標籤、路徑拼接與預覽邏輯：
// 1. 選「預設目標」時於括號明確展示實際驅動器與目錄（例如：預設目標（pikpak-new:gakiyukr/NSFW）），
//    並允許使用者於預設目錄後方繼續追加子資料夾（例如填 Z-Zzyuri → pikpak-new:gakiyukr/NSFW/Z-Zzyuri）；
// 2. 單獨選其他驅動器時一律從該驅動器根目錄起算；
// 3. 即時預覽最終雲端目標目錄，所見即所得。

export interface DefaultUploadTarget {
  remote: string;
  remotePath: string;
}

export const EMPTY_DEFAULT_UPLOAD_TARGET: DefaultUploadTarget = {
  remote: "",
  remotePath: "",
};

function trimSlashes(v?: string): string {
  return (v ?? "").trim().replace(/^\/+|\/+$/g, "");
}

export function joinRemoteSubPath(base?: string, sub?: string): string {
  return [trimSlashes(base), trimSlashes(sub)].filter(Boolean).join("/");
}

export function parseDefaultUploadTarget(settings?: {
  upload?: { default_remote?: string; default_remote_path?: string };
}): DefaultUploadTarget {
  return {
    remote: (settings?.upload?.default_remote ?? "").trim(),
    remotePath: trimSlashes(settings?.upload?.default_remote_path),
  };
}

export function hasDefaultUploadTarget(def: DefaultUploadTarget): boolean {
  return def.remote.length > 0;
}

/** 將預設目標格式化為「驅動器:路徑」或「驅動器:（根目錄）」供括號內呈現。 */
export function formatDefaultUploadTarget(def: DefaultUploadTarget): string {
  if (!def.remote) return "尚未設定";
  return def.remotePath ? `${def.remote}:${def.remotePath}` : `${def.remote}:（根目錄）`;
}

export function defaultUploadOptionLabel(
  def: DefaultUploadTarget,
  prefix = "自動上傳至預設目標",
): string {
  return `${prefix}（${formatDefaultUploadTarget(def)}）`;
}

export interface UploadChoiceOption {
  value: string;
  label: string;
  disabled?: boolean;
}

export function buildUploadChoiceOptions(
  remotes: string[],
  def: DefaultUploadTarget,
  opts?: {
    includeNone?: boolean;
    noneLabel?: string;
    defaultPrefix?: string;
    showDefaultWhenEmpty?: boolean;
    emptyFallbackLabel?: string;
  },
): UploadChoiceOption[] {
  const includeNone = opts?.includeNone ?? true;
  const noneLabel = opts?.noneLabel ?? "僅下載（不上傳）";
  const defaultPrefix = opts?.defaultPrefix ?? "預設目標";
  const showDefaultWhenEmpty = opts?.showDefaultWhenEmpty ?? true;
  const hasDef = hasDefaultUploadTarget(def);

  const out: UploadChoiceOption[] = [];
  if (includeNone) {
    out.push({ value: "none", label: noneLabel });
  }
  if (hasDef || showDefaultWhenEmpty) {
    out.push({
      value: "default",
      label: defaultUploadOptionLabel(def, defaultPrefix),
      disabled: !hasDef,
    });
  }
  for (const r of remotes) {
    out.push({ value: r, label: `${r}:（根目錄）` });
  }
  if (out.length === 0 && opts?.emptyFallbackLabel) {
    out.push({ value: "none", label: opts.emptyFallbackLabel });
  }
  return out;
}

export interface ResolvedUploadSubmission {
  autoUpload: boolean;
  /** 若有值，代表應顯式送出 target_remote；若未設定且 autoUpload=true，代表交由後端直接套用預設目標。 */
  targetRemote?: string;
}

/**
 * 依使用者選擇的目標、追加路徑與目前預設目標，計算應送給後端的 auto_upload 與 target_remote。
 */
export function resolveUploadSubmission(
  choice: string,
  subPath: string,
  def: DefaultUploadTarget,
): ResolvedUploadSubmission {
  if (!choice || choice === "none") {
    return { autoUpload: false };
  }
  const cleanSub = trimSlashes(subPath);
  if (choice === "default") {
    if (cleanSub && def.remote) {
      const joined = joinRemoteSubPath(def.remotePath, cleanSub);
      return {
        autoUpload: true,
        targetRemote: joined ? `${def.remote}:${joined}` : `${def.remote}:`,
      };
    }
    return { autoUpload: true };
  }
  return {
    autoUpload: true,
    targetRemote: cleanSub ? `${choice}:${cleanSub}` : `${choice}:`,
  };
}

/** 回傳遠端路徑輸入框對應的繁體中文標籤與佔位符提示。 */
export function remoteSubPathMeta(
  choice: string,
  def: DefaultUploadTarget,
): { label: string; placeholder: string } {
  if (choice === "default") {
    return {
      label: `預設目錄下的子資料夾（選填，接在 ${formatDefaultUploadTarget(def)} 後）`,
      placeholder: "例如：Z-Zzyuri（留空 = 直接上傳到預設目錄）",
    };
  }
  return {
    label: `遠端上級路徑（選填，從 ${choice}: 根目錄起算）`,
    placeholder: `例如：archive/media（留空 = 直接上傳到 ${choice}: 根目錄）`,
  };
}

/** 計算最終上傳目錄預覽字串（供表單即時提示）；不上傳或預設目標未設時回傳空字串。 */
export function previewFinalUploadDir(
  choice: string,
  subPath: string,
  def: DefaultUploadTarget,
  destFolder?: string,
): string {
  if (!choice || choice === "none") return "";
  const cleanDest = trimSlashes(destFolder);
  if (choice === "default") {
    if (!def.remote) return "";
    const base = joinRemoteSubPath(def.remotePath, subPath);
    const full = joinRemoteSubPath(base, cleanDest);
    return full ? `${def.remote}:${full}/` : `${def.remote}:`;
  }
  const full = joinRemoteSubPath(subPath, cleanDest);
  return full ? `${choice}:${full}/` : `${choice}:`;
}
