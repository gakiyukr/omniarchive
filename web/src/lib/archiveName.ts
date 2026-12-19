// 常見壓縮格式與分卷命名匹配規則清單（與後端 internal/archive/detect.go 完全對齊）。

// 常見單檔壓縮格式副檔名清單（小寫，含前導點）。
const SINGLE_ARCHIVE_EXTS: readonly string[] = [
  ".zip",
  ".zipx",
  ".7z",
  ".rar",
  ".tar",
  ".tgz",
  ".txz",
  ".tbz",
  ".tbz2",
  ".tzst",
  ".gz",
  ".xz",
  ".bz2",
  ".zst",
];

// 常見複合壓縮副檔名清單（剝離資料夾名時優先比對）。
const COMPOUND_ARCHIVE_EXTS: readonly string[] = [
  ".tar.gz",
  ".tar.xz",
  ".tar.bz2",
  ".tar.zst",
  ".tar.lzma",
];

// 常見分卷壓縮命名匹配列表（精確規則在前、通用純數字規則在後）。
const MULTIPART_ARCHIVE_PATTERNS: readonly RegExp[] = [
  /\.part\d+\.rar$/i, // foo.part1.rar / foo.part01.rar
  /\.part\d+\.(?:7z|zip|zipx)$/i, // foo.part1.7z / foo.part1.zip / foo.part1.zipx
  /\.tar\.(?:gz|xz|bz2|zst|lzma)\.\d{2,}$/i, // foo.tar.gz.001 / foo.tar.xz.002
  /\.(?:7z|zip|zipx|rar|tar|tgz|txz|tbz|tbz2|tzst|gz|xz|bz2|zst)\.\d{2,}$/i, // foo.7z.001 / foo.zip.002 / foo.rar.001
  /\.[rst]\d{2}$/i, // foo.r00~r99 / foo.s00~s99 / foo.t00~t99（舊式 RAR 分卷）
  /\.zx\d{2}$/i, // foo.zx01~zx99（舊式 ZIPX 分卷）
  /\.z\d{2}$/i, // foo.z01~z99（舊式 ZIP 分卷）
  /\.\d{3,}$/i, // foo.001 / foo.002（無中間副檔名的純數字分卷）
];

// isArchiveFileName 判斷檔名是否為常見壓縮包或分卷壓縮包。
export function isArchiveFileName(fileName: string): boolean {
  const name = (fileName || "").trim();
  if (!name) return false;
  if (MULTIPART_ARCHIVE_PATTERNS.some((re) => re.test(name))) {
    return true;
  }
  const lower = name.toLowerCase();
  return SINGLE_ARCHIVE_EXTS.some((ext) => lower.endsWith(ext));
}

// stripArchiveExt 剝離分卷與壓縮包副檔名，供預設資料夾名推導使用。
export function stripArchiveExt(fileName: string): string {
  const name = (fileName || "").trim();
  if (!name) return "";
  for (const re of MULTIPART_ARCHIVE_PATTERNS) {
    if (re.test(name)) {
      return name.replace(re, "").trim() || name;
    }
  }
  const lower = name.toLowerCase();
  for (const ext of COMPOUND_ARCHIVE_EXTS) {
    if (lower.endsWith(ext) && name.length > ext.length) {
      return name.slice(0, name.length - ext.length).trim() || name;
    }
  }
  return name.replace(/\.[^.]+$/, "").trim() || name;
}
