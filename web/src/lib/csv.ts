// Formula-safe CSV serialization shared by every web export.
//
// Rules:
//   - NUL bytes are removed.
//   - A string cell whose first character is = + - @ tab, CR or LF, or whose
//     first character after any run of control characters (<= 0x20), DEL or
//     Unicode whitespace (NBSP, ideographic space, ...) is = + - @, gets a
//     leading apostrophe so spreadsheet apps treat it as text, not a formula.
//   - Number cells are serialized with String(n) and never prefixed.
//   - A cell containing a double quote, comma, CR or LF is wrapped in double
//     quotes with inner quotes doubled, and records end with CRLF (RFC 4180).

type CsvCell = string | number | null | undefined;

const LEADING_TRIGGER = /^[=+\-@\t\r\n]/;
const FORMULA_TRIGGERS = new Set(['=', '+', '-', '@']);
const WHITESPACE = /\s/;

/**
 * Reports whether the first character after the skip set [\s\x00-\x20\x7f]
 * is a formula trigger. A character-code scan, so no control characters
 * appear in a regular expression.
 */
function triggerAfterSkipped(text: string): boolean {
  for (const ch of text) {
    const code = ch.charCodeAt(0);
    if (code <= 0x20 || code === 0x7f || WHITESPACE.test(ch)) {
      continue;
    }
    return FORMULA_TRIGGERS.has(ch);
  }
  return false;
}
const NEEDS_QUOTES = /[",\r\n]/;

export function escapeCsvCell(value: CsvCell): string {
  if (value === null || value === undefined) {
    return '';
  }
  if (typeof value === 'number') {
    return String(value);
  }
  let text = value.replace(/\0/g, '');
  if (LEADING_TRIGGER.test(text) || triggerAfterSkipped(text)) {
    text = `'${text}`;
  }
  if (NEEDS_QUOTES.test(text)) {
    return `"${text.replace(/"/g, '""')}"`;
  }
  return text;
}

/** Serializes a header row and data rows; every record ends with CRLF. */
export function toFormulaSafeCsv(
  headers: string[],
  rows: Array<Array<string | number | null>>,
): string {
  const lines = [headers, ...rows].map((row) => row.map(escapeCsvCell).join(','));
  return `${lines.join('\r\n')}\r\n`;
}

/** Downloads CSV text as a file through a temporary object URL. */
export function downloadCsv(csvText: string, filename: string): void {
  if (typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
    return;
  }
  const blob = new Blob([csvText], { type: 'text/csv;charset=utf-8' });
  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = filename;
  anchor.style.display = 'none';
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  if (typeof URL.revokeObjectURL === 'function') {
    URL.revokeObjectURL(objectUrl);
  }
}
