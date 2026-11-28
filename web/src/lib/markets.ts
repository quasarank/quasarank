export interface MarketOption {
  country: string;
  label: string;
  locationCode: number;
  defaultLanguage: string;
  languages: readonly string[];
}

export const DEFAULT_MARKET_COUNTRY = 'US';
export const DEFAULT_LOCATION_CODE = 2840;
export const DEFAULT_LANGUAGE = 'en';

export const LANGUAGE_LABELS: Readonly<Record<string, string>> = {
  ar: 'Arabic',
  cs: 'Czech',
  da: 'Danish',
  de: 'German',
  el: 'Greek',
  en: 'English',
  es: 'Spanish',
  fi: 'Finnish',
  fr: 'French',
  he: 'Hebrew',
  hi: 'Hindi',
  id: 'Indonesian',
  it: 'Italian',
  ja: 'Japanese',
  ko: 'Korean',
  ms: 'Malay',
  nb: 'Norwegian (Bokmal)',
  nl: 'Dutch',
  pl: 'Polish',
  pt: 'Portuguese',
  ru: 'Russian',
  sv: 'Swedish',
  th: 'Thai',
  tl: 'Tagalog',
  tr: 'Turkish',
  uk: 'Ukrainian',
  vi: 'Vietnamese',
  'zh-CN': 'Chinese (Simplified)',
  'zh-TW': 'Chinese (Traditional)',
};

export const MARKET_OPTIONS: readonly MarketOption[] = [
  { country: 'US', label: 'United States', locationCode: 2840, defaultLanguage: 'en', languages: ['en', 'es'] },
  { country: 'GB', label: 'United Kingdom', locationCode: 2826, defaultLanguage: 'en', languages: ['en'] },
  { country: 'CA', label: 'Canada', locationCode: 2124, defaultLanguage: 'en', languages: ['en', 'fr'] },
  { country: 'AU', label: 'Australia', locationCode: 2036, defaultLanguage: 'en', languages: ['en'] },
  { country: 'NZ', label: 'New Zealand', locationCode: 2554, defaultLanguage: 'en', languages: ['en'] },
  { country: 'SG', label: 'Singapore', locationCode: 2702, defaultLanguage: 'en', languages: ['en', 'zh-CN'] },
  { country: 'MY', label: 'Malaysia', locationCode: 2458, defaultLanguage: 'en', languages: ['en', 'ms'] },
  { country: 'ID', label: 'Indonesia', locationCode: 2360, defaultLanguage: 'id', languages: ['en', 'id'] },
  { country: 'TH', label: 'Thailand', locationCode: 2764, defaultLanguage: 'th', languages: ['th'] },
  { country: 'VN', label: 'Vietnam', locationCode: 2704, defaultLanguage: 'vi', languages: ['en', 'vi'] },
  { country: 'PH', label: 'Philippines', locationCode: 2608, defaultLanguage: 'en', languages: ['en', 'tl'] },
  { country: 'JP', label: 'Japan', locationCode: 2392, defaultLanguage: 'ja', languages: ['ja'] },
  { country: 'KR', label: 'South Korea', locationCode: 2410, defaultLanguage: 'ko', languages: ['ko'] },
  { country: 'TW', label: 'Taiwan', locationCode: 2158, defaultLanguage: 'zh-TW', languages: ['zh-TW'] },
  { country: 'HK', label: 'Hong Kong', locationCode: 2344, defaultLanguage: 'zh-TW', languages: ['en', 'zh-TW'] },
  { country: 'IN', label: 'India', locationCode: 2356, defaultLanguage: 'en', languages: ['en', 'hi'] },
  { country: 'DE', label: 'Germany', locationCode: 2276, defaultLanguage: 'de', languages: ['de'] },
  { country: 'FR', label: 'France', locationCode: 2250, defaultLanguage: 'fr', languages: ['fr'] },
  { country: 'ES', label: 'Spain', locationCode: 2724, defaultLanguage: 'es', languages: ['es'] },
  { country: 'IT', label: 'Italy', locationCode: 2380, defaultLanguage: 'it', languages: ['it'] },
  { country: 'NL', label: 'Netherlands', locationCode: 2528, defaultLanguage: 'nl', languages: ['nl'] },
  { country: 'BE', label: 'Belgium', locationCode: 2056, defaultLanguage: 'nl', languages: ['de', 'fr', 'nl'] },
  { country: 'CH', label: 'Switzerland', locationCode: 2756, defaultLanguage: 'de', languages: ['de', 'fr', 'it'] },
  { country: 'AT', label: 'Austria', locationCode: 2040, defaultLanguage: 'de', languages: ['de'] },
  { country: 'IE', label: 'Ireland', locationCode: 2372, defaultLanguage: 'en', languages: ['en'] },
  { country: 'SE', label: 'Sweden', locationCode: 2752, defaultLanguage: 'sv', languages: ['sv'] },
  { country: 'NO', label: 'Norway', locationCode: 2578, defaultLanguage: 'nb', languages: ['nb'] },
  { country: 'DK', label: 'Denmark', locationCode: 2208, defaultLanguage: 'da', languages: ['da'] },
  { country: 'FI', label: 'Finland', locationCode: 2246, defaultLanguage: 'fi', languages: ['fi'] },
  { country: 'PL', label: 'Poland', locationCode: 2616, defaultLanguage: 'pl', languages: ['pl'] },
  { country: 'PT', label: 'Portugal', locationCode: 2620, defaultLanguage: 'pt', languages: ['pt'] },
  { country: 'CZ', label: 'Czechia', locationCode: 2203, defaultLanguage: 'cs', languages: ['cs'] },
  { country: 'BR', label: 'Brazil', locationCode: 2076, defaultLanguage: 'pt', languages: ['pt'] },
  { country: 'MX', label: 'Mexico', locationCode: 2484, defaultLanguage: 'es', languages: ['es'] },
  { country: 'AR', label: 'Argentina', locationCode: 2032, defaultLanguage: 'es', languages: ['es'] },
  { country: 'CO', label: 'Colombia', locationCode: 2170, defaultLanguage: 'es', languages: ['es'] },
  { country: 'CL', label: 'Chile', locationCode: 2152, defaultLanguage: 'es', languages: ['es'] },
  { country: 'AE', label: 'United Arab Emirates', locationCode: 2784, defaultLanguage: 'en', languages: ['ar', 'en'] },
  { country: 'SA', label: 'Saudi Arabia', locationCode: 2682, defaultLanguage: 'ar', languages: ['ar'] },
  { country: 'IL', label: 'Israel', locationCode: 2376, defaultLanguage: 'he', languages: ['ar', 'he'] },
  { country: 'TR', label: 'Turkiye', locationCode: 2792, defaultLanguage: 'tr', languages: ['tr'] },
  { country: 'ZA', label: 'South Africa', locationCode: 2710, defaultLanguage: 'en', languages: ['en'] },
  { country: 'NG', label: 'Nigeria', locationCode: 2566, defaultLanguage: 'en', languages: ['en'] },
  { country: 'EG', label: 'Egypt', locationCode: 2818, defaultLanguage: 'ar', languages: ['ar', 'en'] },
  { country: 'UA', label: 'Ukraine', locationCode: 2804, defaultLanguage: 'uk', languages: ['ru', 'uk'] },
];

const marketByCountryMap = new Map<string, MarketOption>(
  MARKET_OPTIONS.map((option) => [option.country, option]),
);

const marketByLocationMap = new Map<number, MarketOption>(
  MARKET_OPTIONS.map((option) => [option.locationCode, option]),
);

export function getMarketByCountry(country: string): MarketOption | undefined {
  const normalized = country.trim().toUpperCase();
  const iso = normalized === 'UK' ? 'GB' : normalized;
  return marketByCountryMap.get(iso);
}

export function getMarketByLocationCode(locationCode: number): MarketOption | undefined {
  return marketByLocationMap.get(locationCode);
}

export function getDefaultLanguageForLocation(codeOrCountry: number | string): string {
  if (typeof codeOrCountry === 'number') {
    return marketByLocationMap.get(codeOrCountry)?.defaultLanguage ?? DEFAULT_LANGUAGE;
  }
  const numeric = Number(codeOrCountry);
  if (Number.isInteger(numeric) && numeric > 0) {
    return marketByLocationMap.get(numeric)?.defaultLanguage ?? DEFAULT_LANGUAGE;
  }
  return getMarketByCountry(codeOrCountry)?.defaultLanguage ?? DEFAULT_LANGUAGE;
}

export function getLanguageLabel(code: string): string {
  return LANGUAGE_LABELS[code] ?? code;
}

const IPV4_PATTERN = /^\d{1,3}(?:\.\d{1,3}){3}$/;
const PRIVATE_SUFFIXES = ['.localhost', '.local', '.internal', '.localdomain', '.home.arpa'];
const VALID_DOMAIN_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$/;

export function normalizeClientDomain(raw: string): string | null {
  const trimmed = raw.trim().toLowerCase();
  if (!trimmed || /\s/.test(trimmed)) {
    return null;
  }

  const candidate = trimmed.includes('://') ? trimmed : `https://${trimmed}`;
  let parsed: URL;
  try {
    parsed = new URL(candidate);
  } catch {
    return null;
  }

  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return null;
  }
  if (parsed.username || parsed.password || parsed.port) {
    return null;
  }

  let host = parsed.hostname.toLowerCase().replace(/\.$/, '');
  if (host.startsWith('www.')) {
    host = host.slice(4);
  }

  if (!host || host === 'localhost' || host.includes(':') || IPV4_PATTERN.test(host)) {
    return null;
  }
  if (PRIVATE_SUFFIXES.some((suffix) => host.endsWith(suffix))) {
    return null;
  }
  if (!VALID_DOMAIN_PATTERN.test(host)) {
    return null;
  }

  const labels = host.split('.');
  const tld = labels[labels.length - 1] ?? '';
  if (!/^(?:[a-z]{2,}|xn--[a-z0-9-]{2,})$/.test(tld)) {
    return null;
  }

  return host;
}

export function countRunes(text: string): number {
  return Array.from(text).length;
}
