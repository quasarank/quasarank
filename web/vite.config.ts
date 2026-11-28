import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

const backendTarget = 'http://127.0.0.1:7810';

export default defineConfig({
  plugins: [react(), tailwindcss()],
  server: {
    host: '127.0.0.1',
    port: 7811,
    strictPort: true,
    proxy: {
      '/api': { target: backendTarget, changeOrigin: false },
      '/mcp': { target: backendTarget, changeOrigin: false },
      '/r/': { target: backendTarget, changeOrigin: false },
      '/e/': { target: backendTarget, changeOrigin: false },
      '/report-map/': { target: backendTarget, changeOrigin: false },
      '/report-widgets/': { target: backendTarget, changeOrigin: false },
    },
  },
  build: {
    outDir: '../internal/ui/dist',
    emptyOutDir: true,
  },
});
