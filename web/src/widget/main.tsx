import { StrictMode, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import '../index.css';
import './widget.css';
import { EmbedHostConfigSchema, type EmbedHostConfig } from './contracts';
import { applyTheme } from './host';
import { useEmbedHost } from './useEmbedHost';
import { useMcpHost } from './useMcpHost';
import { Notice } from './widgetParts';
import { WidgetBody } from './WidgetBody';

// Dual-host entry (spec 5.1). The non-executable
// <script id="quasarank-embed" type="application/json"> block selects the
// read-only /e/{token} embed host; without it the widget is an MCP Apps view.
// A present but malformed block never falls back to MCP mode.

const EMBED_DATA_BLOCK_ID = 'quasarank-embed';

type HostMode = { kind: 'embed'; config: EmbedHostConfig } | { kind: 'invalid-embed' } | { kind: 'mcp' };

function readHostMode(doc: Document): HostMode {
  const block = doc.getElementById(EMBED_DATA_BLOCK_ID);
  if (block === null) {
    return { kind: 'mcp' };
  }
  if (block.getAttribute('type') !== 'application/json') {
    return { kind: 'invalid-embed' };
  }
  let raw: unknown;
  try {
    raw = JSON.parse(block.textContent ?? '');
  } catch {
    return { kind: 'invalid-embed' };
  }
  const parsed = EmbedHostConfigSchema.safeParse(raw);
  return parsed.success ? { kind: 'embed', config: parsed.data } : { kind: 'invalid-embed' };
}

function EmbedApp({ config }: { config: EmbedHostConfig }) {
  const host = useEmbedHost(config);
  return <WidgetBody host={host} title={config.title} />;
}

function McpApp() {
  const host = useMcpHost();
  return <WidgetBody host={host} />;
}

function InvalidEmbed() {
  useEffect(() => applyTheme('light'), []);
  return (
    <main className="min-h-screen p-3">
      <Notice tone="warn">This embed could not be loaded.</Notice>
    </main>
  );
}

export function WidgetApp() {
  const [mode] = useState(() => readHostMode(document));
  switch (mode.kind) {
    case 'embed':
      return <EmbedApp config={mode.config} />;
    case 'invalid-embed':
      return <InvalidEmbed />;
    default:
      return <McpApp />;
  }
}

const mountNode = document.getElementById('widget-root');
if (mountNode) {
  createRoot(mountNode).render(
    <StrictMode>
      <WidgetApp />
    </StrictMode>,
  );
}
