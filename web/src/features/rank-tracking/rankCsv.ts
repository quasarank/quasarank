import { toFormulaSafeCsv } from '../../lib/csv';
import type { RankResultRow } from '../../lib/api';

const RANK_CSV_HEADERS = [
  'Keyword',
  'Device',
  'Position',
  'Previous Position',
  'Delta',
  'Landing URL',
  'SERP Features',
  'Search Volume',
  'KD',
  'CPC',
  'Checked At',
  'Google SERP URL',
];

/**
 * Maps rank result rows onto CSV columns. Formula neutralization (a leading
 * = + - @ gets an apostrophe) and RFC 4180 quoting come from toFormulaSafeCsv;
 * absent values are empty cells so the file stays machine-readable.
 */
export function toRankCsv(rows: readonly RankResultRow[]): string {
  return toFormulaSafeCsv(
    RANK_CSV_HEADERS,
    rows.map((row) => [
      row.keyword,
      row.device,
      row.position,
      row.previous_position,
      row.delta,
      row.url,
      row.serp_features.join('; '),
      row.search_volume,
      row.keyword_difficulty,
      row.cpc,
      row.checked_at,
      row.google_serp_url,
    ]),
  );
}
