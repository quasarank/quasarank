import { describe, expect, it } from 'vitest';
import { escapeCsvCell, toFormulaSafeCsv } from './csv';

describe('escapeCsvCell (cleanup D5)', () => {
  it('prefixes formula triggers, including after leading spaces and control characters', () => {
    expect(escapeCsvCell('=1+1')).toBe("'=1+1");
    expect(escapeCsvCell('  @x')).toBe("'  @x");
    expect(escapeCsvCell('\tx')).toBe("'\tx");
    expect(escapeCsvCell('+SUM(A1)')).toBe("'+SUM(A1)");
    expect(escapeCsvCell('-1')).toBe("'-1");
    expect(escapeCsvCell('\rx')).toBe('"\'\rx"');
  });

  it('skips every control character, DEL and Unicode whitespace before a trigger', () => {
    expect(escapeCsvCell(' \t=1')).toBe("' \t=1");
    expect(escapeCsvCell('\v+1')).toBe("'\v+1");
    expect(escapeCsvCell(' =HYPERLINK(1)')).toBe("' =HYPERLINK(1)");
    expect(escapeCsvCell('\u00a0=HYPERLINK(1)')).toBe("'\u00a0=HYPERLINK(1)");
    expect(escapeCsvCell('\u3000@x')).toBe("'\u3000@x");
    expect(escapeCsvCell('\u0001\u007f-1')).toBe("'\u0001\u007f-1");
    expect(escapeCsvCell(' plain')).toBe(' plain');
  });

  it('never prefixes numbers and serializes them with String(n)', () => {
    expect(escapeCsvCell(-5)).toBe('-5');
    expect(escapeCsvCell(0.125)).toBe('0.125');
  });

  it('quotes cells with quotes, commas or line breaks and doubles inner quotes', () => {
    expect(escapeCsvCell('a"b,c')).toBe('"a""b,c"');
    expect(escapeCsvCell('line\nbreak')).toBe('"line\nbreak"');
    expect(escapeCsvCell('plain')).toBe('plain');
  });

  it('strips NUL bytes and renders null and undefined as empty cells', () => {
    expect(escapeCsvCell('a\u0000b')).toBe('ab');
    expect(escapeCsvCell('\u0000=1')).toBe("'=1");
    expect(escapeCsvCell(null)).toBe('');
    expect(escapeCsvCell(undefined)).toBe('');
  });
});

describe('toFormulaSafeCsv', () => {
  it('serializes a header row and data rows as CRLF-terminated records (RFC 4180)', () => {
    const csv = toFormulaSafeCsv(
      ['Query', 'Clicks', 'Position'],
      [
        ['=HYPERLINK("x")', 3, null],
        ['plain', -5, 2.5],
      ],
    );
    expect(csv).toBe(
      ['Query,Clicks,Position', '"\'=HYPERLINK(""x"")",3,', 'plain,-5,2.5', ''].join('\r\n'),
    );
  });
});
