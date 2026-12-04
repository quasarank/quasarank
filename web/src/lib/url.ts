// The single external-URL sanitizer for the workbench and the widget bundle
// (spec 7.2). Every other URL check delegates here.

// Bans control characters by char code, because oxlint rejects control-char
// regexes. The check runs before trimming, so a control prefix cannot be
// trimmed away.
function hasControlCharacter(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

/**
 * Returns the normalized URL when value is an absolute http: or https: URL
 * with no embedded credentials and no control characters; otherwise null.
 * Relative and protocol-relative values, and every other scheme (javascript:,
 * data:, vbscript:, file:, blob:, ftp:), are rejected.
 */
export function safeExternalHref(value: string | null | undefined): string | null {
  if (typeof value !== 'string' || value === '' || hasControlCharacter(value)) {
    return null;
  }
  const trimmed = value.trim();
  if (trimmed === '') {
    return null;
  }
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return null;
  }
  if (parsed.username !== '' || parsed.password !== '') {
    return null;
  }
  return parsed.toString();
}

/** Spec 7.2 name for safeExternalHref; the same function, not a second check. */
export const safeHttpUrl = safeExternalHref;
