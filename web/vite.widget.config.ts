import { resolve } from 'node:path';
import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig, type Plugin } from 'vite';

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function escapeInlineScript(code: string): string {
  return code.replace(/<\/script/gi, '<\\/script');
}

function escapeInlineStyle(css: string): string {
  return css.replace(/<\/style/gi, '<\\/style');
}

function inlineWidgetSingleFilePlugin(): Plugin {
  return {
    name: 'quasarank-inline-widget-singlefile',
    enforce: 'post',
    generateBundle(_options, bundle) {
      const htmlEntry = Object.entries(bundle).find(
        ([fileName, item]) => item.type === 'asset' && fileName.endsWith('.html'),
      );
      if (!htmlEntry) {
        return;
      }

      const [originalHtmlKey, htmlItem] = htmlEntry;
      if (htmlItem.type !== 'asset') {
        return;
      }

      let html =
        typeof htmlItem.source === 'string'
          ? htmlItem.source
          : new TextDecoder().decode(htmlItem.source);

      const keysToDelete: string[] = [];

      for (const [fileName, item] of Object.entries(bundle)) {
        if (item.type === 'asset' && fileName.endsWith('.css')) {
          const css =
            typeof item.source === 'string'
              ? item.source
              : new TextDecoder().decode(item.source);
          const escapedName = escapeRegExp(fileName);
          const linkPattern = new RegExp(
            `<link\\b[^>]*href=["'](?:\\.?\\/)?${escapedName}["'][^>]*>`,
            'gi',
          );
          const inlineStyle = `<style>${escapeInlineStyle(css)}</style>`;
          if (linkPattern.test(html)) {
            html = html.replace(linkPattern, () => inlineStyle);
          } else {
            html = html.replace('</head>', () => `${inlineStyle}\n</head>`);
          }
          keysToDelete.push(fileName);
        }
      }

      for (const [fileName, item] of Object.entries(bundle)) {
        if (item.type === 'chunk' && fileName.endsWith('.js')) {
          const escapedName = escapeRegExp(fileName);
          const preloadPattern = new RegExp(
            `<link\\b[^>]*rel=["']modulepreload["'][^>]*href=["'](?:\\.?\\/)?${escapedName}["'][^>]*>`,
            'gi',
          );
          html = html.replace(preloadPattern, '');

          const scriptPattern = new RegExp(
            `<script\\b[^>]*src=["'](?:\\.?\\/)?${escapedName}["'][^>]*>\\s*<\\/script>`,
            'gi',
          );
          const inlineScript = `<script type="module">${escapeInlineScript(item.code)}</script>`;
          if (scriptPattern.test(html)) {
            html = html.replace(scriptPattern, () => inlineScript);
          } else {
            html = html.replace('</body>', () => `${inlineScript}\n</body>`);
          }
          keysToDelete.push(fileName);
        }
      }

      for (const key of keysToDelete) {
        delete bundle[key];
      }

      delete bundle[originalHtmlKey];
      this.emitFile({
        type: 'asset',
        fileName: 'index.html',
        source: html,
      });
    },
  };
}

export default defineConfig({
  base: './',
  plugins: [react(), tailwindcss(), inlineWidgetSingleFilePlugin()],
  build: {
    outDir: '../internal/ui/widget',
    emptyOutDir: true,
    cssCodeSplit: false,
    assetsInlineLimit: 100_000_000,
    rolldownOptions: {
      input: resolve(import.meta.dirname, 'widget.html'),
      output: {
        codeSplitting: false,
      },
    },
  },
});
