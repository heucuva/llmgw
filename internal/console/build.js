import { copyFile, readFile, writeFile } from 'node:fs/promises';
import { build } from 'esbuild';

await build({ entryPoints: ['vendor.js'], bundle: true, minify: true, format: 'esm', outdir: 'assets' });
await copyFile('node_modules/@fontsource-variable/manrope/files/manrope-latin-wght-normal.woff2', 'assets/manrope.woff2');
const packages = ['lucide', 'eventsource-parser', '@fontsource-variable/manrope', 'chart.js', '@kurkle/color', 'marked', 'entities'];
const notices = await Promise.all(packages.map(async name =>
  `${name}\n\n${await readFile(`node_modules/${name}/LICENSE${name === 'chart.js' ? '.md' : ''}`, 'utf8')}`));
await writeFile('assets/notices.txt', notices.join('\n\n'));