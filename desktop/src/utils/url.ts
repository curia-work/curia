/**
 * Strictly validates that a URL uses an external http: or https: protocol.
 * Rejects javascript:, file:, data:, relative paths, empty strings, and malformed URLs.
 */
export function isSafeExternalHttpUrl(urlString?: string | null): boolean {
  if (typeof urlString !== 'string') {
    return false;
  }
  const trimmed = urlString.trim();
  if (!trimmed) {
    return false;
  }
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:';
  } catch {
    return false;
  }
}

// eslint-disable-next-line no-control-regex
const FORBIDDEN_CONTROL_CHARS_RE = /[\u0000-\u001f\u007f]/;
const WINDOWS_URL_DRIVE_PREFIX_RE = /^\/([A-Za-z]:)(?:[\\/]|$)/;
const WINDOWS_ABS_DRIVE_RE = /^[A-Za-z]:[\\/]/;

/**
 * Validates an already-decoded absolute local filesystem path (Unix `/...` or
 * Windows `C:/...` / `C:\...`), rejecting empty paths, NUL/control bytes,
 * UNC/network paths (`//server/share` or `\\server\share`), Windows device
 * paths, and parent-directory traversal (`..`) segments.
 */
export function validateLocalFilePath(rawPath?: string | null): string | null {
  if (typeof rawPath !== 'string') {
    return null;
  }
  const trimmed = rawPath.trim();
  if (!trimmed || FORBIDDEN_CONTROL_CHARS_RE.test(trimmed)) {
    return null;
  }

  const isUnixAbs = trimmed.startsWith('/') && !trimmed.startsWith('//') && !trimmed.startsWith('/\\');
  const isWinAbs = WINDOWS_ABS_DRIVE_RE.test(trimmed);
  if (!isUnixAbs && !isWinAbs) {
    return null;
  }

  const segments = trimmed.split(/[\\/]/);
  if (segments.some((seg) => seg === '..')) {
    return null;
  }

  return trimmed;
}

/**
 * Parses and sanitizes a local `file://` URL into an absolute filesystem path.
 * - Supports Unix (`file:///path/to/file`) and Windows (`file:///C:/...`), plus
 *   RFC 8089 `file://localhost/...` authority.
 * - Strips `#fragment` (e.g. `#L10-L20`) and `?query` before decoding.
 * - Percent-decodes spaces, UTF-8 / CJK filenames, etc. via `decodeURIComponent`.
 * - Rejects remote hosts, UNC paths (`file:////...`), malformed encodings,
 *   NUL/control bytes, relative paths, and `..` traversal segments (both raw and
 *   percent-encoded such as `%2e%2e`).
 */
export function parseLocalFileUrl(urlString?: string | null): string | null {
  if (typeof urlString !== 'string') {
    return null;
  }
  const trimmed = urlString.trim();
  if (!trimmed || FORBIDDEN_CONTROL_CHARS_RE.test(trimmed)) {
    return null;
  }
  if (!/^file:\/\//i.test(trimmed)) {
    return null;
  }

  const afterScheme = trimmed.slice('file://'.length);
  let rawPathAndTail: string;
  if (afterScheme.startsWith('/')) {
    rawPathAndTail = afterScheme;
  } else if (/^localhost(?=\/)/i.test(afterScheme)) {
    rawPathAndTail = afterScheme.slice('localhost'.length);
  } else {
    // Reject remote hosts (`file://evil.com/...`) and authority-only (`file://localhost`).
    return null;
  }

  if (!rawPathAndTail.startsWith('/') || rawPathAndTail.startsWith('//') || rawPathAndTail.startsWith('/\\')) {
    return null;
  }

  // Strip fragment (#...) first, then query (?...) before percent-decoding so
  // literal %23 / %3F inside filenames survive decoding intact.
  const hashIdx = rawPathAndTail.indexOf('#');
  const withoutHash = hashIdx >= 0 ? rawPathAndTail.slice(0, hashIdx) : rawPathAndTail;
  const queryIdx = withoutHash.indexOf('?');
  const rawPath = queryIdx >= 0 ? withoutHash.slice(0, queryIdx) : withoutHash;

  if (!rawPath) {
    return null;
  }

  let decoded: string;
  try {
    decoded = decodeURIComponent(rawPath);
  } catch {
    return null;
  }

  if (!decoded || FORBIDDEN_CONTROL_CHARS_RE.test(decoded)) {
    return null;
  }

  // Normalize Windows drive URLs: `/C:/Users/...` -> `C:/Users/...`
  let normalized = decoded;
  if (WINDOWS_URL_DRIVE_PREFIX_RE.test(normalized)) {
    normalized = normalized.slice(1);
  }

  return validateLocalFilePath(normalized);
}

/**
 * Accepts either a `file://` URL or an already-decoded absolute local path
 * and returns a validated absolute local path, or `null` if invalid.
 */
export function normalizeLocalPathInput(input?: string | null): string | null {
  if (typeof input !== 'string') {
    return null;
  }
  const trimmed = input.trim();
  if (!trimmed) {
    return null;
  }
  if (/^file:\/\//i.test(trimmed)) {
    return parseLocalFileUrl(trimmed);
  }
  return validateLocalFilePath(trimmed);
}
