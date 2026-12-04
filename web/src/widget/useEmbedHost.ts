import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { EmbedHostConfig } from './contracts';
import {
  applyTheme,
  embedDataUrl,
  initialEmbedContext,
  nextSnapshot,
  type WidgetContext,
  type WidgetHost,
  type WidgetSnapshot,
} from './host';
import { safeHttpUrl } from './safeUrl';

// Host A: the read-only /e/{token} embed (spec 5.1 and 5.2 B). It reads only
// the relative /e/<token>/data of its own token, always without credentials,
// so a same-origin preview inside the workbench never sends the session
// cookie. It never posts to a parent and has no conversation actions.

const EMBED_UNAVAILABLE_MESSAGE = 'This embed link is unavailable.';
const EMBED_VIEW_FORBIDDEN_MESSAGE = 'This read-only embed cannot show this view.';
const EMBED_RATE_LIMITED_MESSAGE = 'Too many requests for this embed. Wait a minute and try again.';
const EMBED_INVALID_FILTERS_MESSAGE = 'This embed does not support those filters.';
const EMBED_LOAD_FAILED_MESSAGE = 'The embed data could not be loaded. Try again later.';

const VIEW_CODES = new Set(['EMBED_ACTION_FORBIDDEN', 'EMBED_WIDGET_MISMATCH', 'EMBED_ACTION_NOT_FOUND', 'EMBED_WRITE_FORBIDDEN']);

/** Reads only the error code; the body itself is never shown. */
async function errorCode(res: Response): Promise<string | null> {
  try {
    const body: unknown = JSON.parse(await res.text());
    if (typeof body === 'object' && body !== null && 'code' in body) {
      const code = (body as { code: unknown }).code;
      return typeof code === 'string' ? code : null;
    }
  } catch {
    // Plain-text bodies (the uniform 404) carry no code.
  }
  return null;
}

async function embedErrorMessage(res: Response): Promise<string> {
  const code = await errorCode(res);
  if (code !== null && VIEW_CODES.has(code)) {
    return EMBED_VIEW_FORBIDDEN_MESSAGE;
  }
  switch (res.status) {
    case 404:
      return EMBED_UNAVAILABLE_MESSAGE;
    case 429:
      return EMBED_RATE_LIMITED_MESSAGE;
    case 400:
      return EMBED_INVALID_FILTERS_MESSAGE;
    default:
      return EMBED_LOAD_FAILED_MESSAGE;
  }
}

export function useEmbedHost(cfg: EmbedHostConfig): WidgetHost {
  const [snapshot, setSnapshot] = useState<WidgetSnapshot | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const snapshotRef = useRef<WidgetSnapshot | null>(null);
  const callSeq = useRef(0);
  const started = useRef(false);

  const commit = useCallback((next: WidgetSnapshot | null, nextError: string | null) => {
    snapshotRef.current = next;
    setSnapshot(next);
    setError(nextError);
  }, []);

  const call = useCallback(
    async (ctx: WidgetContext) => {
      callSeq.current += 1;
      const seq = callSeq.current;
      setBusy(true);
      setError(null);
      let outcome: { snapshot: WidgetSnapshot | null; error: string | null };
      try {
        const res = await fetch(embedDataUrl(cfg, ctx), {
          method: 'GET',
          credentials: 'omit',
          cache: 'no-store',
          referrerPolicy: 'no-referrer',
          headers: { Accept: 'application/json' },
        });
        if (!res.ok) {
          outcome = { snapshot: snapshotRef.current, error: await embedErrorMessage(res) };
        } else {
          const data: unknown = await res.json();
          outcome = nextSnapshot(snapshotRef.current, { context: ctx, data, text: '' });
        }
      } catch {
        outcome = { snapshot: snapshotRef.current, error: EMBED_LOAD_FAILED_MESSAGE };
      }
      if (seq !== callSeq.current) {
        return;
      }
      setBusy(false);
      commit(outcome.snapshot, outcome.error);
    },
    [cfg, commit],
  );

  useEffect(() => {
    applyTheme('light');
    if (started.current) {
      return;
    }
    started.current = true;
    void call(initialEmbedContext(cfg));
  }, [cfg, call]);

  const restore = useCallback(
    (s: WidgetSnapshot) => {
      callSeq.current += 1;
      setBusy(false);
      commit(s, null);
    },
    [commit],
  );

  const openLink = useCallback((url: string) => {
    const safe = safeHttpUrl(url);
    if (safe !== null) {
      window.open(safe, '_blank', 'noopener,noreferrer');
    }
  }, []);

  return useMemo(
    () => ({ readOnly: true, snapshot, busy, error, call, restore, openLink }),
    [snapshot, busy, error, call, restore, openLink],
  );
}
