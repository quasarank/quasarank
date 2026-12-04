import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  plugins: [react()],
  test: {
    environment: 'jsdom',
    globals: false,
    include: ['src/**/*.test.{ts,tsx}'],
    setupFiles: ['./src/test/setup.ts'],
    maxWorkers: 6,
    // The long userEvent suites (KeywordsWorkbench, ContextSettingsJobs) can pass
    // 5 s under full-suite load; 15 s keeps them from flaking.
    testTimeout: 15_000,
  },
});
