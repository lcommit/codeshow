#!/usr/bin/env node
// Makes the viewer screenshots for the landing page: a scratch `codeshow serve` (embedded viewer),
// the sample project pushed as a live session through the ingest API, the streamer's cursor in
// internal/chat/filter.go, then Playwright screenshots in the dark theme (desktop and iPhone 13).
// Nothing touches the real codeshow service, its port or its data.
//
//   node site/tools/screens.mjs        (after viewer/build.sh; needs Playwright and cwebp)
// Writes docs/screens/landing-viewer-{desktop,phone}.png and site/src/img/viewer-{desktop,phone}.webp.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import crypto from 'node:crypto';
import { spawn, execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, webkit, devices } = createRequire(path.join(PW, 'package.json'))('playwright');
const PORT = Number(process.env.SPORT || 7871);
const DIRECT = `http://127.0.0.1:${PORT}`;
const sleep = ms => new Promise(r => setTimeout(r, ms));

const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-landing-shots-'));
const bin = path.join(tmp, 'codeshow');
execFileSync('go', ['build', '-tags', 'embedviewer', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
const data = path.join(tmp, 'data');
const cfgPath = path.join(tmp, 'server.toml');
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${PORT}"\ndata_dir = "${data}"\npublic_url = "https://code.example.com/"\n`);
const server = spawn(bin, ['serve', '--config', cfgPath], { stdio: 'ignore', env: { ...process.env, XDG_CONFIG_HOME: path.join(tmp, 'cfg'), CODESHOW_CONFIG: cfgPath } });
process.on('exit', () => { try { server.kill('SIGKILL'); } catch { } fs.rmSync(tmp, { recursive: true, force: true }); });
for (let i = 0; i < 150 && !fs.existsSync(path.join(data, 'initial-key')); i++) {
	await sleep(100);
}
const KEY = fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim();
const sha = b => crypto.createHash('sha256').update(b).digest('hex');
async function api(method, p, body, raw) {
	const r = await fetch(`${DIRECT}/api/v1${p}`, { method, headers: { authorization: `Bearer ${KEY}`, 'content-type': raw ? 'application/octet-stream' : 'application/json' }, body: raw ? body : body === undefined ? undefined : JSON.stringify(body) });
	const j = await r.json().catch(() => ({}));
	if (!r.ok) {
		throw new Error(`${method} ${p}: ${r.status} ${JSON.stringify(j)}`);
	}
	return j;
}
const sample = path.join(REPO, 'site/sample');
const walk = (d, rel = '') => fs.readdirSync(d, { withFileTypes: true }).flatMap(e => {
	const r = rel ? `${rel}/${e.name}` : e.name;
	return e.isDirectory() ? walk(path.join(d, e.name), r) : [{ path: r, bytes: fs.readFileSync(path.join(d, e.name)) }];
});
const list = walk(sample);
const sess = await api('POST', '/sessions', { title: 'stream-overlay' });
await api('POST', '/blobs', Buffer.concat(list.flatMap(f => [Buffer.from(`${sha(f.bytes)} ${f.bytes.length}\n`), f.bytes])), true);
await api('PUT', `/sessions/${sess.id}/manifest`, { files: list.map(f => ({ path: f.path, sha256: sha(f.bytes), size: f.bytes.length })) });
await api('PUT', `/sessions/${sess.id}/cursor`, { file: 'internal/chat/filter.go', line: 22, col: 9, top: 17, bottom: 29 });

const shots = [
	['desktop', chromium, { viewport: { width: 1280, height: 800 }, deviceScaleFactor: 1 }, 1280],
	['phone', webkit, { ...devices['iPhone 13'], deviceScaleFactor: 2 }, 390 * 2],
];
for (const [name, type, ctxOpts, width] of shots) {
	const b = await type.launch();
	const ctx = await b.newContext({ ...ctxOpts, colorScheme: 'dark' });
	const page = await ctx.newPage();
	await page.goto(`${DIRECT}/#live=${sess.id}`);
	await page.waitForFunction(() => (document.querySelector('.cm-content')?.textContent || '').includes('Allowed'), null, { timeout: 15000 });
	await sleep(1200);
	const png = path.join(REPO, 'docs/screens', `landing-viewer-${name}.png`);
	await page.screenshot({ path: png });
	await b.close();
	const webp = path.join(REPO, 'site/src/img', `viewer-${name}.webp`);
	execFileSync('cwebp', ['-quiet', '-q', '78', '-m', '6', '-resize', String(width), '0', png, '-o', webp]);
	console.log(`${path.relative(REPO, png)} → ${path.relative(REPO, webp)} (${(fs.statSync(webp).size / 1024).toFixed(1)} KB)`);
}
process.exit(0);
