// 分卷與常見壓縮包檔名判斷與基名剝離（與後端 internal/archive/detect.go 保持一致）。

const ARCHIVE_EXT_RE = /\.(?:zip|7z|rar|tar|gz|xz|z\d{2}|r\d{2})$/i;
const MULTIPART_NUMERIC_RE = /\.(?:7z|zip|rar)\.\d{3,}$/i;
const PART_RAR_RE = /\.part\d+\.rar$/i;
const COMPOUND_TAR_RE = /\.tar\.(?:gz|xz|bz2|zst)$/i;

// isArchiveFileName 判斷檔名是否為壓縮包（含 .part1.rar / .7z.001 / .zip.001 / .r00 / .z01 等分卷）。
export function isArchiveFileName(fileName: string): boolean {
  const name = (fileName || "").trim();
  if (!name) return false;
  return (
    PART_RAR_RE.test(name) ||
    MULTIPART_NUMERIC_RE.test(name) ||
    ARCHIVE_EXT_RE.test(name)
  );
}

// stripArchiveExt 剝離分卷與壓縮包副檔名（例如 .part1.rar / .7z.001 / .zip.001 / .tar.gz），
// 供預設保存資料夾名與遠端資料夾名推導使用。
export function stripArchiveExt(fileName: string): string {
  const name = (fileName || "").trim();
  if (!name) return "";
  if (PART_RAR_RE.test(name)) {
    return name.replace(PART_RAR_RE, "").trim() || name;
  }
  if (MULTIPART_NUMERIC_RE.test(name)) {
    return name.replace(MULTIPART_NUMERIC_RE, "").trim() || name;
  }
  if (COMPOUND_TAR_RE.test(name)) {
    return name.replace(COMPOUND_TAR_RE, "").trim() || name;
  }
  return name.replace(/\.[^.]+$/, "").trim() || name;
}
