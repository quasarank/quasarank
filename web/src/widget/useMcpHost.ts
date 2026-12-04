import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { CallToolResultSchema, WidgetSnapshotSchema } from './contracts';
import {
  CANCELLED_MESSAGE,
  MCP_APPS_PROTOCOL_VERSION,
  REFRESH_FAILED_MESSAGE,
  applyTheme,
  frameSelection,
  nextSnapshot,
  type WidgetContext,
  type WidgetHost,
  type WidgetSnapshot,
} from './host';
import { safeHttpUrl } from './safeUrl';

// Host B: the MCP Apps postMessage JSON-RPC 2.0 bridge (spec 5.3 D). Every
// message goes to window.parent and only messages whose source is
// window.parent are read. This host never calls fetch.

const APP_NAME = 'Quasarank';
const APP_VERSION = '1.0.0';
const DEFAULT_CLIENT_NAME = 'chat';

interface Pending {
  resolve(result: unknown): void;
  reject(error: Error): void;
}

type Json = Record<string, unknown>;

function isObject(value: unknown): value is Json {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function stringOr(value: unknown, fallback: string): string {
  return typeof value === 'string' && value.trim() !== '' ? value : fallback;
}

/** Reads the widget snapshot of a tool result: _meta.quasarankWidget, with _meta.url forwarded. */
function snapshotFromToolResult(params: unknown): WidgetSnapshot | null {
  if (!isObject(params) || !isObject(params._meta)) {
    return null;
  }
  const parsed = WidgetSnapshotSchema.safeParse(params._meta.quasarankWidget);
  if (!parsed.success) {
    return null;
  }
  const snap = parsed.data as WidgetSnapshot;
  const url = typeof params._meta.url === 'string' ? params._meta.url : snap.meta?.url;
  return { ...snap, meta: url === undefined ? undefined : { url } };
}

function textOf(content: unknown[] | undefined): string {
  if (!content) {
    return '';
  }
  return content
    .map((c) => (isObject(c) && c.type === 'text' && typeof c.text === 'string' ? c.text : ''))
    .filter((t) => t !== '')
    .join('\n');
}

export function useMcpHost(): WidgetHost {
  const [snapshot, setSnapshot] = useState<WidgetSnapshot | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [clientName, setClientName] = useState(DEFAULT_CLIENT_NAME);
  const snapshotRef = useRef<WidgetSnapshot | null>(null);
  const pending = useRef(new Map<number, Pending>());
  const nextId = useRef(1);
  const callSeq = useRef(0);

  const commit = useCallback((next: WidgetSnapshot | null, nextError: string | null) => {
    snapshotRef.current = next;
    setSnapshot(next);
    setError(nextError);
  }, []);

  const post = useCallback((message: Json) => {
    window.parent.postMessage({ jsonrpc: '2.0', ...message }, '*');
  }, []);

  const request = useCallback(
    (method: string, params: Json): Promise<unknown> =>
      new Promise((resolve, reject) => {
        const id = nextId.current;
        nextId.current += 1;
        pending.current.set(id, { resolve, reject });
        post({ id, method, params });
      }),
    [post],
  );

  useEffect(() => {
    const waiting = pending.current;
    applyTheme('light');

    function onMessage(event: MessageEvent) {
      if (event.source !== window.parent) {
        return;
      }
      const msg: unknown = event.data;
      if (!isObject(msg) || msg.jsonrpc !== '2.0') {
        return;
      }
      if (typeof msg.method !== 'string') {
        if (typeof msg.id !== 'number') {
          return;
        }
        const entry = waiting.get(msg.id);
        if (!entry) {
          return;
        }
        waiting.delete(msg.id);
        if ('error' in msg) {
          entry.reject(new Error('host request failed'));
        } else {
          entry.resolve(msg.result);
        }
        return;
      }
      const params = msg.params;
      switch (msg.method) {
        case 'ui/notifications/tool-result': {
          const snap = snapshotFromToolResult(params);
          if (snap) {
            callSeq.current += 1;
            setBusy(false);
            commit(snap, null);
          }
          return;
        }
        case 'ui/notifications/host-context-changed':
          if (isObject(params) && 'theme' in params) {
            applyTheme(params.theme);
          }
          return;
        case 'ui/notifications/tool-cancelled':
          callSeq.current += 1;
          setBusy(false);
          setError(CANCELLED_MESSAGE);
          return;
        case 'ui/resource-teardown':
        case 'ping':
          if (typeof msg.id === 'number' || typeof msg.id === 'string') {
            post({ id: msg.id, result: {} });
          }
          return;
        default:
          if (typeof msg.id === 'number' || typeof msg.id === 'string') {
            post({ id: msg.id, error: { code: -32601, message: 'Method not found' } });
          }
      }
    }

    window.addEventListener('message', onMessage);
    request('ui/initialize', {
      protocolVersion: MCP_APPS_PROTOCOL_VERSION,
      appInfo: { name: APP_NAME, version: APP_VERSION },
      appCapabilities: {},
    })
      .then((result) => {
        if (isObject(result)) {
          if (isObject(result.hostInfo)) {
            setClientName(stringOr(result.hostInfo.name, DEFAULT_CLIENT_NAME));
          }
          if (isObject(result.hostContext)) {
            applyTheme(result.hostContext.theme);
          }
        }
        post({ method: 'ui/notifications/initialized', params: {} });
      })
      .catch(() => {
        // A host that rejects initialize still gets a read-only view of any tool result.
      });

    return () => {
      window.removeEventListener('message', onMessage);
      waiting.clear();
    };
  }, [commit, post, request]);

  const call = useCallback(
    async (ctx: WidgetContext) => {
      callSeq.current += 1;
      const seq = callSeq.current;
      setBusy(true);
      setError(null);
      let outcome: { snapshot: WidgetSnapshot | null; error: string | null };
      try {
        const raw = await request('tools/call', { name: ctx.tool, arguments: ctx.arguments });
        const parsed = CallToolResultSchema.safeParse(raw);
        if (!parsed.success || parsed.data.isError === true || parsed.data.structuredContent === undefined) {
          outcome = { snapshot: snapshotRef.current, error: REFRESH_FAILED_MESSAGE };
        } else {
          const prev = snapshotRef.current;
          const metaUrl = parsed.data._meta?.url;
          const url = typeof metaUrl === 'string' ? metaUrl : prev?.meta?.url;
          outcome = nextSnapshot(prev, {
            context: ctx,
            data: parsed.data.structuredContent,
            text: textOf(parsed.data.content),
            meta: url === undefined ? undefined : { url },
          });
        }
      } catch {
        outcome = { snapshot: snapshotRef.current, error: REFRESH_FAILED_MESSAGE };
      }
      if (seq !== callSeq.current) {
        return;
      }
      setBusy(false);
      commit(outcome.snapshot, outcome.error);
    },
    [commit, request],
  );

  const restore = useCallback(
    (s: WidgetSnapshot) => {
      callSeq.current += 1;
      setBusy(false);
      commit(s, null);
    },
    [commit],
  );

  const openLink = useCallback(
    (url: string) => {
      const safe = safeHttpUrl(url);
      if (safe === null) {
        return;
      }
      request('ui/open-link', { url: safe }).catch(() => {
        // The host may refuse to open the link; nothing else to do.
      });
    },
    [request],
  );

  const ask = useCallback(
    async (prompt: string, selection: unknown) => {
      await request('ui/message', {
        role: 'user',
        content: [{ type: 'text', text: frameSelection(prompt, selection) }],
      });
    },
    [request],
  );

  const saveKeywords = useCallback(
    async (projectId: string, keywords: string[]) => {
      const raw = await request('tools/call', { name: 'save_keywords', arguments: { projectId, keywords } });
      const parsed = CallToolResultSchema.safeParse(raw);
      if (!parsed.success || parsed.data.isError === true) {
        throw new Error('save_keywords failed');
      }
    },
    [request],
  );

  const conversation = useMemo(() => ({ clientName, ask, saveKeywords }), [clientName, ask, saveKeywords]);

  return useMemo(
    () => ({ readOnly: false, snapshot, busy, error, call, restore, openLink, conversation }),
    [snapshot, busy, error, call, restore, openLink, conversation],
  );
}
