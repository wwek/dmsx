import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      '/api': 'http://127.0.0.1:8080',
    },
  },
  build: {
    outDir: '../internal/server/ui',
    // The output directory also holds the tracked placeholder that keeps
    // //go:embed all:ui compiling in a checkout that never built the console,
    // so vite must not empty it. `npm run build` clears what it wrote last time.
    emptyOutDir: false,
    assetsDir: 'assets',
  },
})
