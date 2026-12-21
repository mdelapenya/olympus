// Publish only the static browser bundle. No private mapping or runtime server.
import { mkdir, copyFile, readFile, writeFile } from 'node:fs/promises';
const source = new URL('../observatory/web/', import.meta.url);
const out = new URL('../dist/olympus/', import.meta.url);
await mkdir(out, { recursive: true });
for (const file of ['app.js', 'browse.js', 'demo.js', 'style.css', 'islands.png', 'sky.png']) {
  await copyFile(new URL(file, source), new URL(file, out));
}
const html = await readFile(new URL('index.html', source), 'utf8');
await writeFile(
  new URL('index.html', out),
  html
    .replace('<html lang="en">', '<html lang="en" data-demo>')
    .replace(
      '<head>',
      `<head><meta http-equiv="Content-Security-Policy" content="default-src 'self'; connect-src 'none'; object-src 'none'; base-uri 'none'">`,
    ),
);
await writeFile(new URL('.nojekyll', out), '');
