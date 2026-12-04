import { useEffect, useState } from 'react';
import { useLocation, useNavigate } from 'react-router';
import { safeExternalHref } from '../../lib/url';
import { startGoogleOAuth, type GoogleProvider } from './api';

// OAuth return ergonomics: the Google callback redirects back with
// ?google_link=<provider>&status=connected or
// ?google_link_error=<provider>&error=<code>. Those params are read once and
// stripped from the address bar synchronously, so a stale error never survives
// a reload. A sessionStorage intent re-opens the site picker after consent.

export interface GoogleLinkReturn {
  provider: string;
  status?: string;
  error?: string;
}

/** The callback query keys the backend appends to the return path. */
const GOOGLE_LINK_PARAM_KEYS = ['google_link', 'google_link_error', 'status', 'error'] as const;

export const SITE_PICKER_INTENT_KEY = 'quasarank.gscSitePickerIntent';

const MAX_PARAM_LENGTH = 64;

function clip(value: string | null): string | undefined {
  if (value === null) {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed ? trimmed.slice(0, MAX_PARAM_LENGTH) : undefined;
}

/** Returns the search string with every Google callback key removed. */
export function stripGoogleLinkSearch(search: string): string {
  const params = new URLSearchParams(search);
  for (const key of GOOGLE_LINK_PARAM_KEYS) {
    params.delete(key);
  }
  const next = params.toString();
  return next ? `?${next}` : '';
}

/** Reports whether a search string carries a Google callback result. */
export function hasGoogleLinkParams(search: string): boolean {
  const params = new URLSearchParams(search);
  return params.has('google_link') || params.has('google_link_error');
}

/**
 * Reads the Google callback result from the current URL and strips the four
 * callback keys with history.replaceState before returning. It is meant to run
 * during the first render. status and error are only stripped together with a
 * google_link or google_link_error key, so unrelated params are left alone.
 */
function consumeGoogleLinkParams(): GoogleLinkReturn | null {
  if (typeof window === 'undefined') {
    return null;
  }
  const url = new URL(window.location.href);
  if (!hasGoogleLinkParams(url.search)) {
    return null;
  }
  const params = url.searchParams;
  const linked = clip(params.get('google_link'));
  const linkError = clip(params.get('google_link_error'));
  const status = clip(params.get('status'));
  const error = clip(params.get('error'));

  const nextUrl = `${url.pathname}${stripGoogleLinkSearch(url.search)}${url.hash}`;
  window.history.replaceState(window.history.state, '', nextUrl);

  if (linkError !== undefined) {
    return { provider: linkError, status: 'error', error: error ?? 'unknown_error' };
  }
  return { provider: linked ?? 'google', status, error };
}

/** Records that the site picker should open when this project's consent returns. */
function rememberSitePickerIntent(projectId: string): void {
  try {
    window.sessionStorage.setItem(SITE_PICKER_INTENT_KEY, projectId);
  } catch {
    // Storage can be unavailable in restricted browsing contexts.
  }
}

/** Reads and clears the site-picker intent; true only for the same project. */
function takeSitePickerIntent(projectId: string): boolean {
  try {
    const stored = window.sessionStorage.getItem(SITE_PICKER_INTENT_KEY);
    window.sessionStorage.removeItem(SITE_PICKER_INTENT_KEY);
    return stored !== null && stored === projectId;
  } catch {
    return false;
  }
}

/** Reports whether a callback result is a successful Search Console link. */
function isSearchConsoleLinked(link: GoogleLinkReturn | null): boolean {
  return (
    link !== null &&
    link.status === 'connected' &&
    (link.provider === 'gsc' || link.provider === 'both')
  );
}

const CALLBACK_ERROR_MESSAGES: Record<string, string> = {
  access_denied: 'Google sign-in was cancelled or access was denied. Nothing was changed.',
  state_mismatch:
    'The Google sign-in link expired or was already used. Start the connection again.',
  missing_code: 'Google sign-in could not be completed. Start the connection again.',
  oauth_code_verification_failed:
    'Google could not verify the sign-in. Start the connection again.',
  scope_not_granted:
    'Quasarank needs the read-only Google access it requested. Grant the requested permission and try again.',
  connection_save_failed: 'The Google connection could not be saved. Try again.',
};

/** A user-facing sentence for a callback result. */
export function describeGoogleLinkReturn(link: GoogleLinkReturn): {
  tone: 'success' | 'error';
  message: string;
} {
  if (link.status === 'connected') {
    const what = link.provider === 'ga4' ? 'Google Analytics 4' : 'Google Search Console';
    return { tone: 'success', message: `${what} connected.` };
  }
  const code = link.error ?? 'unknown_error';
  return {
    tone: 'error',
    message: CALLBACK_ERROR_MESSAGES[code] ?? `The Google connection failed (${code}).`,
  };
}

/**
 * Sends the browser to Google's consent screen. It is an object so tests can
 * replace open without navigating the test document.
 */
export const googleConsentNavigator = {
  open(url: string): void {
    window.location.assign(url);
  },
};

interface StartGoogleConsentOptions {
  /** The grant to ask for (default gsc). */
  provider?: GoogleProvider;
  /** Same-origin path Google returns to; the callback appends its result keys. */
  returnPath: string;
  /** Re-open the site picker on return (used when no site is bound yet). */
  openSitePickerOnReturn: boolean;
}

/**
 * Starts Google consent for one provider (Search Console by default): asks the
 * server for the consent URL, records the site-picker intent, then leaves for
 * Google. Only an http(s) consent URL is followed.
 */
export async function startGoogleConsent(
  projectId: string,
  options: StartGoogleConsentOptions,
): Promise<void> {
  const start = await startGoogleOAuth(projectId, {
    provider: options.provider ?? 'gsc',
    return_path: options.returnPath,
  });
  const href = safeExternalHref(start.authorization_url);
  if (!href) {
    throw new Error('The server returned an invalid Google consent URL.');
  }
  if (options.openSitePickerOnReturn) {
    rememberSitePickerIntent(projectId);
  }
  googleConsentNavigator.open(href);
}

interface GoogleLinkReturnState {
  /** The callback result to announce, or null once dismissed or when absent. */
  notice: GoogleLinkReturn | null;
  dismissNotice: () => void;
  /** True when Search Console was just linked and this project asked for the picker. */
  openSitePicker: boolean;
}

/**
 * Consumes the callback params during the first render (address bar stripped
 * synchronously), takes (and so clears) the site-picker intent on any callback
 * return but opens the picker only for a successful Search Console link, and
 * then drops the same keys from the router location so a later search-param
 * update cannot bring them back.
 */
export function useGoogleLinkReturn(projectId: string): GoogleLinkReturnState {
  const [initial] = useState(() => {
    const link = consumeGoogleLinkParams();
    const intent = link !== null ? takeSitePickerIntent(projectId) : false;
    return {
      link,
      openSitePicker: intent && isSearchConsoleLinked(link),
    };
  });
  const [notice, setNotice] = useState<GoogleLinkReturn | null>(initial.link);
  const location = useLocation();
  const navigate = useNavigate();

  useEffect(() => {
    if (!hasGoogleLinkParams(location.search)) {
      return;
    }
    void navigate(
      {
        pathname: location.pathname,
        search: stripGoogleLinkSearch(location.search),
        hash: location.hash,
      },
      { replace: true },
    );
  }, [location.pathname, location.search, location.hash, navigate]);

  return {
    notice,
    dismissNotice: () => setNotice(null),
    openSitePicker: initial.openSitePicker,
  };
}
