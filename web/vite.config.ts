/// <reference types="vitest/config" />
import { createHash } from 'node:crypto';
import { readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { defineConfig, type Plugin } from 'vitest/config';
import react from '@vitejs/plugin-react';

// dist/.gitkeep is TRACKED: the Go `//go:embed all:dist` directive needs the
// directory to exist in a fresh clone, before any web build has run. Vite's
// emptyOutDir wipes it on every build, and a subsequent stage-everything
// commit then silently deletes it from git — which is exactly how the
// fresh-clone build broke before. Restore it after every build.
const GITKEEP = `# Keeps web/dist/ present in fresh clones so the \`//go:embed all:dist\`
# directive in web/embed.go resolves before \`make web\` produces the bundle.
# Do not delete. See .gitignore carve-out \`!web/dist/.gitkeep\`.
`;

function keepGitkeep(): Plugin {
  return {
    name: 'janus-restore-dist-gitkeep',
    closeBundle() {
      writeFileSync(new URL('dist/.gitkeep', import.meta.url), GITKEEP);
    },
  };
}

// The service worker (src/sw/sw.ts) is built as its own entry into dist/sw.js
// (the root, so it may control every page). After the build, this writes the
// build's own file list and a build id into it: the files the installed app
// keeps so it opens without a connection, and the cache name that lets a new
// deploy replace the old one. Only the app shell is listed: the page, the
// fingerprinted scripts and styles it loads, the icons and the manifest.
const SW_PLACEHOLDER = /(["'`])__JANUS_SW_MANIFEST__\1/;

function listFiles(dir: URL, prefix = ''): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) =>
    entry.isDirectory() ? listFiles(new URL(`${entry.name}/`, dir), `${prefix}${entry.name}/`) : [`${prefix}${entry.name}`],
  );
}

function serviceWorkerManifest(): Plugin {
  return {
    name: 'janus-service-worker-manifest',
    apply: 'build',
    closeBundle() {
      const dist = new URL('dist/', import.meta.url);
      // The page and what it loads up front. Lazily loaded parts (Chat,
      // diagrams, code highlighting: megabytes) are kept the first time
      // they are used instead of on install.
      const index = readFileSync(new URL('index.html', dist), 'utf8');
      const entry = [...index.matchAll(/(?:src|href)="\/(assets\/[^"]+)"/g)].map((m) => m[1] as string);
      const files = [
        'index.html',
        ...entry,
        ...listFiles(dist).filter((f) => /^(manifest\.webmanifest|favicon\.svg|icons\/.+\.png)$/.test(f)),
      ].sort();
      const hash = createHash('sha256');
      for (const f of files)
        hash
          .update(f)
          .update('\0')
          .update(readFileSync(new URL(f, dist)));
      const manifest = { build: hash.digest('hex').slice(0, 16), precache: files.map((f) => `/${f}`) };
      const swPath = new URL('sw.js', dist);
      const sw = readFileSync(swPath, 'utf8');
      if (!SW_PLACEHOLDER.test(sw)) throw new Error('dist/sw.js: build manifest placeholder not found');
      // A classic worker script cannot import: the build must have inlined everything.
      if (/^\s*(import|export)[\s{*"']/m.test(sw)) throw new Error('dist/sw.js must be self-contained (no import/export)');
      writeFileSync(
        swPath,
        sw.replace(SW_PLACEHOLDER, () => JSON.stringify(JSON.stringify(manifest))),
      );
    },
  };
}

// The dev server proxies the gateway API so `npm run dev` behaves exactly like
// the production single-binary deployment, where Go serves the built bundle.
export default defineConfig({
  plugins: [react(), keepGitkeep(), serviceWorkerManifest()],
  server: {
    host: '127.0.0.1',
    port: 5173,
    proxy: {
      '/api': 'http://127.0.0.1:8080',
      '/auth': 'http://127.0.0.1:8080',
      '/v1': 'http://127.0.0.1:8080',
      '/healthz': 'http://127.0.0.1:8080',
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      input: {
        index: fileURLToPath(new URL('index.html', import.meta.url)),
        sw: fileURLToPath(new URL('src/sw/sw.ts', import.meta.url)),
      },
      output: {
        entryFileNames: (chunk) => (chunk.name === 'sw' ? 'sw.js' : 'assets/[name]-[hash].js'),
      },
    },
  },
  test: {
    environment: 'jsdom',
    globals: true,
    // CI runs the web suite next to two race-enabled Go jobs on shared
    // runners; heavy render tests (chat, markdown) passed in 1-2s alone but
    // crossed vitest's 5s default under that load. A hung test still fails.
    testTimeout: 20_000,
    setupFiles: ['./src/test-setup.ts'],
  },
});
