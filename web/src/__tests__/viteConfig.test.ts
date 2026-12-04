import { describe, expect, it } from 'vitest';
import viteConfig from '../../vite.config';
import viteWidgetConfig from '../../vite.widget.config';

function collectPluginNames(plugins: unknown): string[] {
  if (!plugins) {
    return [];
  }
  if (Array.isArray(plugins)) {
    return plugins.flatMap((entry) => collectPluginNames(entry));
  }
  if (typeof plugins === 'object' && 'name' in plugins && typeof plugins.name === 'string') {
    return [plugins.name];
  }
  return [];
}

describe('vite dev proxy configuration', () => {
  it('uses exact directory prefixes and avoids hijacking SPA routes', () => {
    const proxy = viteConfig.server?.proxy ?? {};
    const keys = Object.keys(proxy);

    expect(keys).toEqual([
      '/api',
      '/mcp',
      '/r/',
      '/e/',
      '/report-widgets/',
    ]);
    expect(keys).not.toContain('/report-map/');

    for (const key of keys) {
      expect(proxy[key]).toEqual({
        target: 'http://127.0.0.1:7810',
        changeOrigin: false,
      });
    }

    const spaRoutes = ['/rank-tracking', '/reports', '/embeds', '/report-builder'];
    for (const route of spaRoutes) {
      const matched = keys.some((prefix) => route.startsWith(prefix));
      expect(matched, `SPA route ${route} must not match any Vite proxy prefix`).toBe(false);
    }

    const backendRoutes = [
      '/api/v1/health',
      '/mcp',
      '/r/token-123',
      '/r/share/token-123',
      '/e/embed-123',
      '/e/embed-123/data',
      '/report-widgets/v1.js',
    ];
    for (const route of backendRoutes) {
      const matched = keys.some((prefix) => route.startsWith(prefix));
      expect(matched, `Backend route ${route} must match a Vite proxy prefix`).toBe(true);
    }

    const deadMapRoute = '/report-map/tile/1/2/3.png';
    expect(keys.some((prefix) => deadMapRoute.startsWith(prefix))).toBe(false);
  });
});

describe('vite widget build configuration', () => {
  it('uses Quasarank single-file inline plugin branding', () => {
    const names = collectPluginNames(viteWidgetConfig.plugins);
    expect(names).toContain('quasarank-inline-widget-singlefile');
    const legacyBrandRe = new RegExp('open' + 'seo|open' + 'quasar', 'i');
    expect(legacyBrandRe.test('Open' + 'SEO-inline')).toBe(true);
    expect(names.filter((name) => legacyBrandRe.test(name))).toEqual([]);
  });
});
