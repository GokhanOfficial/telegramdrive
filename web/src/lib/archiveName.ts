/**
 * Archive names the server can extract: ZIP, RAR and 7z, including the
 * volumes of a multi-volume set (`a.part2.rar`, `a.r00`, `a.7z.001`,
 * `a.zip.001`). Spanned ZIP volumes (`a.z01`) are not supported.
 */
const EXTRACTABLE = [
  /\.zip$/i,
  /\.rar$/i,
  /\.r\d{2,}$/i,
  /\.7z$/i,
  /\.(7z|zip)\.\d+$/i,
];

export function isExtractable(node: { kind: string; name: string }): boolean {
  return node.kind === "file" && EXTRACTABLE.some((re) => re.test(node.name));
}

/** Default name for a ZIP made from `items`, before the server's auto-rename. */
export function defaultZipName(items: { kind: string; name: string }[], folderName?: string): string {
  if (items.length === 1) {
    const only = items[0]!;
    const dot = only.kind === "file" ? only.name.lastIndexOf(".") : -1;
    return `${dot > 0 ? only.name.slice(0, dot) : only.name}.zip`;
  }
  return `${folderName?.trim() || "Archive"}.zip`;
}

/** Appends `.zip` unless the name already ends with it. */
export function withZipExtension(name: string): string {
  const trimmed = name.trim();
  return /\.zip$/i.test(trimmed) ? trimmed : `${trimmed}.zip`;
}
