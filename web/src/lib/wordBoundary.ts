const DEFAULT_WORD_BOUNDARY_LOOKBACK = 64;

const WORD_BOUNDARY_PUNCT = new Set<string>([
  '.',
  ',',
  ';',
  ':',
  '!',
  '?',
  ')',
  ']',
  '}',
  '\u3002',
  '\uFF0C',
  '\u3001',
  '\uFF1B',
  '\uFF1A',
  '\uFF01',
  '\uFF1F',
  '\uFF09',
  '\u3011',
  '\u300B',
]);

function isSpaceRune(ch: string): boolean {
  return /^\s$/u.test(ch);
}

function isWordBoundaryPunct(ch: string): boolean {
  return WORD_BOUNDARY_PUNCT.has(ch);
}

function trimTrailingSpaceAndComma(input: string): string {
  const runes = Array.from(input);
  let end = runes.length;
  while (end > 0) {
    const ch = runes[end - 1];
    if (ch !== undefined && (isSpaceRune(ch) || ch === ',' || ch === '\uFF0C' || ch === '\u3001')) {
      end -= 1;
    } else {
      break;
    }
  }
  return runes.slice(0, end).join('');
}

/**
 * Truncates text to at most maxRunes Unicode code points (runes), cutting cleanly
 * on a word or punctuation boundary within `lookback` runes without splitting
 * astral surrogate pairs or mid-word characters.
 */
export function truncateRunesAtWordBoundary(
  input: string,
  maxRunes: number,
  lookback: number = DEFAULT_WORD_BOUNDARY_LOOKBACK,
): string {
  if (maxRunes <= 0) {
    return '';
  }
  const trimmed = input.trim();
  if (!trimmed) {
    return '';
  }

  const runes = Array.from(trimmed);
  if (runes.length <= maxRunes) {
    return trimmed;
  }

  const nextRune = runes[maxRunes];
  if (nextRune !== undefined && isSpaceRune(nextRune)) {
    const head = runes.slice(0, maxRunes).join('');
    const candidate = trimTrailingSpaceAndComma(head);
    return candidate || head.trimEnd();
  }

  const boundedLookback = Math.max(0, lookback);
  const floor = Math.max(0, maxRunes - boundedLookback);
  for (let i = maxRunes - 1; i >= floor; i -= 1) {
    if (i === 0) {
      break;
    }
    const ch = runes[i];
    if (ch === undefined) {
      continue;
    }
    if (isSpaceRune(ch)) {
      const candidate = trimTrailingSpaceAndComma(runes.slice(0, i).join(''));
      if (candidate) {
        return candidate;
      }
      continue;
    }
    if (isWordBoundaryPunct(ch)) {
      const candidate = trimTrailingSpaceAndComma(runes.slice(0, i + 1).join(''));
      if (candidate) {
        return candidate;
      }
    }
  }

  return runes.slice(0, maxRunes).join('').trimEnd();
}
