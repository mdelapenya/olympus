// Publish only the static browser bundle. No private mapping or runtime server.
import { createHash } from 'node:crypto';
import { mkdir, copyFile, readFile, writeFile } from 'node:fs/promises';
const source = new URL('../observatory/web/', import.meta.url);
const out = new URL('../dist/olympus/', import.meta.url);
await mkdir(out, { recursive: true });
// A cached dependency from an earlier release can prevent module initialization.
const modules = ['app.js', 'browse.js', 'demo.js'];
const hash = createHash('sha256');
for (const file of modules) hash.update(await readFile(new URL(file, source)));
const version = hash.digest('hex').slice(0, 16);
const app = await readFile(new URL('app.js', source), 'utf8');
await writeFile(new URL('app.js', out), app.replaceAll(".js'", ".js?v=" + version + "'"));
for (const file of ['browse.js', 'demo.js', 'style.css', 'islands.png', 'sky.png']) {
  await copyFile(new URL(file, source), new URL(file, out));
}
const html = await readFile(new URL('index.html', source), 'utf8');
await writeFile(
  new URL('index.html', out),
  html
    .replace('./app.js', './app.js?v=' + version)
    .replace('>Connecting</span>', '>Starting village…</span>')
    .replace('<html lang="en">', '<html lang="en" data-demo>')
    .replace(
      '<head>',
      `<head><meta http-equiv="Content-Security-Policy" content="default-src 'self'; connect-src 'none'; object-src 'none'; base-uri 'none'">`,
    ),
);
await writeFile(new URL('.nojekyll', out), '');
