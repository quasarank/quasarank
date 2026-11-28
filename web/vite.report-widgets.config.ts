import { resolve } from 'node:path';
import { defineConfig } from 'vite';

export default defineConfig({
  define: {
    'process.env.NODE_ENV': JSON.stringify('production'),
  },
  build: {
    outDir: '../internal/ui/report-widgets',
    emptyOutDir: true,
    cssCodeSplit: false,
    lib: {
      entry: resolve(import.meta.dirname, 'src/report-widgets/index.ts'),
      name: 'LabReportWidgets',
      formats: ['iife'],
      fileName: () => 'v1.js',
    },
  },
});
