#!/usr/bin/env node
// End-to-end test of throwaway sessions in the viewer, against a real scratch `codeshow serve`
// (embedded viewer bundle, `[throwaway] anonymous = true`) behind a /codeshow/ sub-path proxy.
// The test plays an anonymous streamer: POST /api/v1/throwaway, then blobs + manifest + cursor
// with the session's cs_tmp_ token, then DELETE. It checks the throwaway badge, live follow,
// the "ended" page after the delete with nothing left in the DOM, that the manifest, blobs and
// live.json all answer 404, and that a dead link looks exactly like a link that never existed.
// Nothing touches the real codeshow service, its port or its data.
//
//   node viewer/test/e2e-throwaway.mjs [project …]      (after `node viewer/build.mjs`)
//
// Env: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright), SPORT / PPORT (default 7871 / 8871),
//      SHOTS (screenshot folder, default $TMPDIR/codeshow-throwaway-e2e), RESULTS (JSON results file).
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import net from 'node:net';
import crypto from 'node:crypto';
import { spawn, execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const SPORT = Number(process.env.SPORT || 7871);
const PPORT = Number(process.env.PPORT || 8871);
const ORIGIN = `http://127.0.0.1:${PPORT}`;
const BASE = `${ORIGIN}/codeshow/`;
const DIRECT = `http://127.0.0.1:${SPORT}`;
const SHOTS = process.env.SHOTS || path.join(os.tmpdir(), 'codeshow-throwaway-e2e');
const RESULTS = process.env.RESULTS || path.join(SHOTS, 'results.json');
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, firefox, webkit, devices } = createRequire(path.join(PW, 'package.json'))('playwright');

// The page every gone session shows (src/live.ts GONE_TITLE / GONE_TEXT).
const GONE_TITLE = "This stream's code session has ended";
const GONE_DOC_TITLE = `codeshow — ${GONE_TITLE}`;

// ---- reporting ----------------------------------------------------------------------------------
const results = [];
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 600) });
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${detail ? `  (${String(detail).slice(0, 200)})` : ''}`);
	return !!ok;
}
const sleep = ms => new Promise(r => setTimeout(r, ms));
async function until(fn, ms = 10000, step = 100) {
	const end = Date.now() + ms;
	while (Date.now() < end) {
		try { if (await fn()) { return true; } } catch { }
		await sleep(step);
	}
	return false;
}
fs.mkdirSync(SHOTS, { recursive: true });
const shot = (page, name) => page.screenshot({ path: path.join(SHOTS, `throwaway-${name}.png`) });

// ---- scratch server -------------------------------------------------------------------------------
if (!fs.existsSync(path.join(REPO, 'viewer/dist/index.html'))) {
	console.error('viewer/dist is missing: run node viewer/build.mjs first');
	process.exit(2);
}
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-throwaway-e2e-'));
const bin = path.join(tmp, 'codeshow');
execFileSync('go', ['build', '-tags', 'embedviewer', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
const data = path.join(tmp, 'data');
const xdg = path.join(tmp, 'config');
fs.mkdirSync(xdg, { recursive: true });
const cfgPath = path.join(tmp, 'server.toml');
// Per-IP limits raised: every test session comes from 127.0.0.1.
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${SPORT}"
data_dir = "${data}"
public_url = "${BASE}"

[throwaway]
anonymous = true
sessions_per_ip_per_hour = 100
concurrent_per_ip = 10
push_rate = 50
`);
const env = { ...process.env, XDG_CONFIG_HOME: xdg, CODESHOW_CONFIG: cfgPath };
let serverLog = '';
const server = spawn(bin, ['serve', '--config', cfgPath], { stdio: ['ignore', 'ignore', 'pipe'], env });
server.stderr.on('data', d => { serverLog += d; });
const cleanup = () => { try { server.kill('SIGKILL'); } catch { } };
process.on('exit', cleanup);
if (!await until(async () => (await fetch(`${DIRECT}/healthz`)).ok, 15000)) {
	console.error('server did not start\n' + serverLog);
	process.exit(1);
}
await until(async () => fs.existsSync(path.join(data, 'initial-key')), 5000);
const KEY = fs.existsSync(path.join(data, 'initial-key')) ? fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim() : '';

// /codeshow/ sub-path proxy (streams, so long-polls work).
const proxy = http.createServer((req, res) => {
	if (!req.url.startsWith('/codeshow/')) { res.writeHead(404); return res.end(); }
	const up = http.request({ host: '127.0.0.1', port: SPORT, path: req.url.slice('/codeshow'.length), method: req.method, headers: req.headers }, r => {
		res.writeHead(r.statusCode, r.headers);
		r.pipe(res);
	});
	up.on('error', () => { if (!res.headersSent) { res.writeHead(502); } res.end(); });
	req.pipe(up);
});
await new Promise(r => proxy.listen(PPORT, '127.0.0.1', r));

// WebSockets pass through like any proxy that supports them (Caddy does): the upgrade is piped.
proxy.on('upgrade', (req, sock, head) => {
	if (!req.url.startsWith('/codeshow/')) { return sock.destroy(); }
	const up = net.connect(SPORT, '127.0.0.1', () => {
		let h = `${req.method} ${req.url.slice('/codeshow'.length)} HTTP/1.1\r\n`;
		for (let i = 0; i < req.rawHeaders.length; i += 2) { h += `${req.rawHeaders[i]}: ${req.rawHeaders[i + 1]}\r\n`; }
		up.write(h + '\r\n');
		up.write(head);
		sock.pipe(up).pipe(sock);
	});
	up.on('error', () => sock.destroy());
	sock.on('error', () => up.destroy());
});

// ---- the streamer, through the ingest API -----------------------------------------------------------
const sha = b => crypto.createHash('sha256').update(b).digest('hex');
async function call(method, p, { token, body, raw } = {}) {
	for (let i = 0; ; i++) {
		const headers = { 'content-type': raw ? 'application/octet-stream' : 'application/json' };
		if (token) { headers.authorization = `Bearer ${token}`; }
		const r = await fetch(`${DIRECT}/api/v1${p}`, { method, headers, body: raw ? body : body === undefined ? undefined : JSON.stringify(body) });
		const j = await r.json().catch(() => ({}));
		if (r.status === 429 && i < 5) { // push rate: wait as told
			await sleep(1000 * Math.min(5, Number(r.headers.get('retry-after')) || 1));
			continue;
		}
		return { status: r.status, json: j, headers: r.headers };
	}
}
async function api(method, p, opts) {
	const r = await call(method, p, opts);
	if (r.status < 200 || r.status > 299) {
		throw new Error(`${method} ${p}: ${r.status} ${JSON.stringify(r.json)}`);
	}
	return r.json;
}
async function push(token, id, files) {
	const list = Object.entries(files).map(([p, c]) => ({ path: p, bytes: Buffer.from(c) }));
	const frames = Buffer.concat(list.flatMap(f => [Buffer.from(`${sha(f.bytes)} ${f.bytes.length}\n`), f.bytes]));
	await api('POST', '/blobs', { token, body: frames, raw: true });
	return api('PUT', `/sessions/${id}/manifest`, { token, body: { files: list.map(f => ({ path: f.path, sha256: sha(f.bytes), size: f.bytes.length })) } });
}
const setCursor = (token, id, c) => api('PUT', `/sessions/${id}/cursor`, { token, body: c });

const FIX = path.join(REPO, 'viewer/test/fixtures/sample-project');
function project(tag) {
	const files = {};
	const walk = (d, rel = '') => {
		for (const e of fs.readdirSync(d, { withFileTypes: true })) {
			const r = rel ? `${rel}/${e.name}` : e.name;
			if (e.isDirectory()) { walk(path.join(d, e.name), r); } else { files[r] = fs.readFileSync(path.join(d, e.name), 'utf8'); }
		}
	};
	walk(FIX);
	// unique, searchable content and names: none of it may survive in the DOM after the end
	files[`secret/only-${tag}.go`] = `package secret // SECRET-CONTENT-${tag}\n`;
	return files;
}
const randomLiveId = n => Array.from(crypto.randomBytes(n), b => 'abcdefghijklmnopqrstuvwxyz234567'[b & 31]).join('');

// ---- page helpers ---------------------------------------------------------------------------------------
const state = page => page.evaluate(() => ({ ...document.getElementById('app').dataset }));
const visibleText = page => page.evaluate(() => {
	const active = document.getElementById('app').dataset.active;
	const p = [...document.querySelectorAll('.cs-pane')].find(e => e.dataset.path === active);
	return p ? (p.querySelector('.cm-content')?.textContent || '') : '';
});
const cursorLine = page => page.evaluate(() => document.querySelector('.cs-pane:not([hidden]) .cs-cursor, .dv-content-container .cs-cursor')?.textContent || null);
const pageSnapshot = page => page.evaluate(() => ({
	title: document.title,
	text: document.body.innerText.trim(),
	app: document.getElementById('app').outerHTML,
	html: document.documentElement.outerHTML,
}));
const isGonePage = async page => (await page.locator('.cs-message h1').count()) === 1 && (await page.textContent('.cs-message h1')) === GONE_TITLE;

function watch(page) {
	const w = { requests: [], errors: [], dialogs: 0, live: [] };
	page.on('request', r => w.requests.push(r.url()));
	page.on('pageerror', e => w.errors.push(e.message));
	// a 404 on live.json is how a dead link looks: browsers log the failed load; that is expected
	page.on('console', m => { if (m.type() === 'error' && !/status of 404|404 \(Not Found\)|Failed to load resource/i.test(m.text())) { w.errors.push(m.text()); } });
	page.on('dialog', d => { w.dialogs++; d.dismiss(); });
	page.on('response', async r => {
		if (r.url().includes('/live.json')) {
			let body = '';
			try { body = r.status() === 200 ? await r.text() : ''; } catch { }
			w.live.push({ status: r.status(), ended: /"ended":\s*true/.test(body), throwaway: /"throwaway":\s*true/.test(body) });
		}
	});
	// The same states over the live WebSocket (its first message, and every change).
	page.on('websocket', ws => {
		if (!ws.url().includes('/live/')) {
			return;
		}
		ws.on('framereceived', f => {
			const body = typeof f.payload === 'string' ? f.payload : '';
			if (body.startsWith('{"t":"state"')) {
				w.live.push({ status: 200, ws: true, ended: /"ended":\s*true/.test(body), throwaway: /"throwaway":\s*true/.test(body) });
			}
		});
	});
	return w;
}

// ---- projects ---------------------------------------------------------------------------------------
const PROJECTS = [
	{ name: 'desktop-chromium', type: chromium, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-firefox', type: firefox, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-webkit', type: webkit, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'iphone-13', type: webkit, ctx: devices['iPhone 13'], phone: true },
	{ name: 'pixel-7', type: chromium, ctx: devices['Pixel 7'], phone: true },
];
const only = process.argv.slice(2);

async function runProject(P) {
	const tag = `[${P.name}]`;
	const browser = await P.type.launch();
	const context = await browser.newContext({ ...P.ctx });
	const page = await context.newPage();
	const w = watch(page);

	// 1. an anonymous throwaway session, no key
	const files = project(P.name.replace(/[^a-z0-9]/g, ''));
	const title = `stream ${P.name} TITLE-${P.name}`;
	const created = await call('POST', '/throwaway', { body: { title } });
	const sess = created.json;
	check(`${tag} POST /api/v1/throwaway (no key) → 201 with a cs_tmp_ token`, created.status === 201 && /^cs_tmp_[a-z2-7]{52}$/.test(sess.token || '') && sess.throwaway === true && sess.anonymous === true, `${created.status} ${JSON.stringify({ ...sess, token: sess.token ? `${String(sess.token).slice(0, 7)}…` : sess.token })}`);
	const TOKEN = sess.token;
	const link = `${BASE}#live=${sess.id}`;
	check(`${tag} the link is under the sub-path`, sess.link === link, sess.link);
	const m1 = await push(TOKEN, sess.id, files);
	await setCursor(TOKEN, sess.id, { file: 'cmd/hello/main.go', line: 10, col: 1, top: 1, bottom: 11 });

	// 2. viewer: badge + live follow
	await page.goto(link);
	const loaded = await until(async () => (await state(page)).active === 'cmd/hello/main.go' && !!(await cursorLine(page)), 20000);
	check(`${tag} live link loads and follows the streamer`, loaded, JSON.stringify(await state(page)));
	check(`${tag} layout is ${P.phone ? 'phone' : 'desktop'}`, await page.locator(P.phone ? '.cs-phone' : '.cs-desktop .dv-dockview').count() === 1);
	const badge = page.locator('.cs-throwaway');
	const badgeVisible = await until(async () => badge.isVisible(), 5000);
	const badgeText = (await badge.textContent()) || '';
	const badgeTip = (await badge.getAttribute('title')) || '';
	const shownText = (await badge.innerText()) || '';
	check(`${tag} throwaway badge visible next to LIVE`, badgeVisible && (await page.textContent('.cs-badge')) === 'LIVE' && /throwaway/i.test(shownText), shownText);
	check(`${tag} badge says "disappears when the stream ends" (text for screen readers, and the tooltip)`, badgeText.includes('disappears when the stream ends') && badgeTip.includes('disappears when the stream ends'), `${badgeText} | ${badgeTip}`);
	const noteWidth = await page.evaluate(() => document.querySelector('.cs-throwaway-note').getBoundingClientRect().width);
	check(`${tag} badge note ${P.phone ? 'is screen-reader text on phones (clipped)' : 'is visible on desktop'}`, P.phone ? noteWidth <= 1 : noteWidth > 100, `${noteWidth}px`);
	const live1 = await (await fetch(`${DIRECT}/live/${sess.id}/live.json`)).json();
	check(`${tag} live.json says throwaway: true`, live1.throwaway === true, JSON.stringify(live1).slice(0, 200));
	await shot(page, `${P.name}-live`);

	await setCursor(TOKEN, sess.id, { file: 'internal/greet/greet.go', line: 5, col: 1, top: 1, bottom: 7 });
	check(`${tag} follow: the streamer's cursor jump moves the view`, await until(async () => (await state(page)).active === 'internal/greet/greet.go' && (await cursorLine(page) || '').includes('func Hello'), 10000), JSON.stringify(await state(page)));
	files['internal/greet/greet.go'] = files['internal/greet/greet.go'].replace('func Hello', 'func Hello /* SAVED-LIVE */');
	const m2 = await push(TOKEN, sess.id, files);
	check(`${tag} a save shows up in the open file`, await until(async () => (await visibleText(page)).includes('SAVED-LIVE'), 10000));
	await setCursor(TOKEN, sess.id, { file: Object.keys(files).find(f => f.startsWith('secret/')), line: 1, col: 1, top: 1, bottom: 1 });
	// The tab switches first; the file's text follows once its blob is fetched and verified.
	await until(async () => (await state(page)).active.startsWith('secret/') && (await visibleText(page)).includes('SECRET-CONTENT'), 10000);
	check(`${tag} the throwaway session's content is on screen before the end`, (await visibleText(page)).includes('SECRET-CONTENT'),
		JSON.stringify({ state: await state(page), text: (await visibleText(page)).slice(0, 160) }));

	if (P.phone) {
		const m = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, iw: innerWidth }));
		check(`${tag} no horizontal page scroll with the badge`, m.sw <= m.iw, JSON.stringify(m));
		const hb = await page.evaluate(() => document.querySelector('.cs-header').getBoundingClientRect().height);
		check(`${tag} header stays compact with the badge`, hb <= 80, `${hb}px`);
	}

	// what is live right now (all of it must 404 after the end)
	const manifests = [m1.manifest, m2.manifest].filter(Boolean);
	const blobs = [...new Set(Object.values(files).map(c => sha(Buffer.from(c))))];
	blobs.push(sha(Buffer.from(project('x')['internal/greet/greet.go']))); // the pre-save version
	const mres = await fetch(`${DIRECT}/snapshots/${manifests[1]}/manifest.json`);
	const bres = await fetch(`${DIRECT}/snapshots/${manifests[1]}/blobs/${blobs[0]}`);
	check(`${tag} while live: manifest and blob are served (200)`, mres.ok && bres.ok, `${mres.status} ${bres.status}`);
	check(`${tag} while live: manifest and blob are Cache-Control: no-store`, /no-store/.test(mres.headers.get('cache-control') || '') && /no-store/.test(bres.headers.get('cache-control') || ''), `${mres.headers.get('cache-control')} | ${bres.headers.get('cache-control')}`);

	// 3. the streamer stops: DELETE with the token
	const del = await call('DELETE', `/sessions/${sess.id}`, { token: TOKEN });
	check(`${tag} DELETE /api/v1/sessions/<id> with the token → 200 {deleted}`, del.status === 200 && del.json.deleted === sess.id, `${del.status} ${JSON.stringify(del.json)}`);
	const gone = await until(() => isGonePage(page), 15000);
	check(`${tag} the open page switches to "${GONE_TITLE}"`, gone, await page.textContent('#app').catch(() => ''));
	const after = await pageSnapshot(page);
	check(`${tag} ended page: document.title`, after.title === GONE_DOC_TITLE, after.title);
	const leaks = [title, 'TITLE-', 'SECRET-CONTENT', 'SAVED-LIVE', 'secret/only', 'greet.go', 'main.go', 'README', sess.id]
		.filter(s => after.html.includes(s));
	check(`${tag} ended page: no title, file name or code left in the DOM`, leaks.length === 0, leaks.join(', '));
	const leftovers = await page.evaluate(() => document.querySelectorAll('.cs-pane, .cm-editor, .cs-tree, .cs-row, .cs-ptab, .cs-dtab, .cs-header, .cs-badge, .cs-throwaway, .cs-explorer, .dv-dockview').length);
	check(`${tag} ended page: tree, tabs, editors and header are torn down`, leftovers === 0, `${leftovers} elements`);
	check(`${tag} ended page: no state left on #app`, Object.keys(await state(page)).length === 0, JSON.stringify(await state(page)));
	check(`${tag} the waiting viewer got the end (ended+throwaway event or live.json 404)`, w.live.some(r => (r.status === 200 && r.ended && r.throwaway) || r.status === 404), JSON.stringify(w.live.slice(-3)));
	await shot(page, `${P.name}-ended`);

	// 4. nothing is reachable any more
	const urls = [
		`live/${sess.id}/live.json`, `live/${sess.id}/live.json?after=1&wait=1`, `live/${sess.id}/events`,
		...manifests.map(m => `snapshots/${m}/manifest.json`),
		...manifests.flatMap(m => blobs.map(b => `snapshots/${m}/blobs/${b}`)),
	];
	const statuses = [];
	for (const u of urls) {
		for (const base of [`${DIRECT}/`, BASE]) {
			const r = await fetch(base + u, { signal: AbortSignal.timeout(5000) }).catch(e => ({ status: `error ${e.message}` }));
			statuses.push(`${r.status} ${base === BASE ? 'proxy' : 'direct'} ${u.replace(/[0-9a-f]{64}/g, h => h.slice(0, 8))}`);
		}
	}
	const not404 = statuses.filter(s => !s.startsWith('404 '));
	check(`${tag} after the end: live.json, events, every manifest and blob URL answer 404 (${statuses.length} requests)`, not404.length === 0, not404.join('; '));
	const again = await call('PUT', `/sessions/${sess.id}/cursor`, { token: TOKEN, body: { file: 'x', line: 1 } });
	check(`${tag} after the end: the token answers 401 "this throwaway session has ended"`, again.status === 401 && /ended/.test(again.json.error || ''), `${again.status} ${JSON.stringify(again.json)}`);

	// 5. a dead link looks exactly like a link that never existed
	const dead = await context.newPage();
	const wd = watch(dead);
	await dead.goto(link);
	await until(() => isGonePage(dead), 10000);
	const deadSnap = await pageSnapshot(dead);
	const never = await context.newPage();
	const wn = watch(never);
	const neverId = randomLiveId(sess.id.length);
	await never.goto(`${BASE}#live=${neverId}`);
	await until(() => isGonePage(never), 10000);
	const neverSnap = await pageSnapshot(never);
	check(`${tag} dead link shows the ended page`, deadSnap.text.startsWith(GONE_TITLE), deadSnap.text);
	check(`${tag} dead link and never-existing link: same visible text`, deadSnap.text === neverSnap.text && neverSnap.text === after.text, JSON.stringify([deadSnap.text, neverSnap.text, after.text]));
	check(`${tag} dead link and never-existing link: same document.title`, deadSnap.title === neverSnap.title && neverSnap.title === after.title, JSON.stringify([deadSnap.title, neverSnap.title]));
	check(`${tag} dead link and never-existing link: identical #app DOM (also the page that watched the end)`, deadSnap.app === neverSnap.app && neverSnap.app === after.app, `${deadSnap.app}\n${neverSnap.app}\n${after.app}`);
	const dl = wd.live.map(r => r.status).join(','), nl = wn.live.map(r => r.status).join(',');
	check(`${tag} dead and never-existing ids get the same live.json answers`, dl === nl && dl === '404', `${dl} | ${nl}`);
	if (P.phone) {
		await shot(never, `${P.name}-never-existed`);
	}
	await dead.close();
	await never.close();

	const all = [...w.requests, ...wd.requests, ...wn.requests];
	const foreign = [...new Set(all.filter(u => !u.startsWith(BASE) && !/^(data|blob|about):/.test(u)))];
	check(`${tag} every request stays under the /codeshow/ sub-path`, foreign.length === 0, foreign.join(' '));
	const errs = [...w.errors, ...wd.errors, ...wn.errors];
	check(`${tag} no page errors or dialogs`, errs.length === 0 && w.dialogs + wd.dialogs + wn.dialogs === 0, errs.join(' | '));
	await browser.close();
}

// ---- extras (chromium): keyed throwaway, ended+throwaway on first load, resize after the end, normal 404s
async function extras() {
	const browser = await chromium.launch();
	const site = await (await fetch(`${DIRECT}/site.json`)).json();
	check('[extras] site.json says throwaway: "anonymous"', site.throwaway === 'anonymous', JSON.stringify(site));

	// keyed throwaway: POST /sessions {throwaway:true}, then /end deletes (no final)
	if (KEY) {
		const sess = await api('POST', '/sessions', { token: KEY, body: { title: 'keyed TITLE-KEYED', throwaway: true } });
		check('[extras] keyed: POST /sessions {throwaway:true} → throwaway session', sess.throwaway === true, JSON.stringify(sess));
		const f = { 'README.md': '# KEYED-CONTENT\n', 'src/k.go': 'package k\n' };
		const m = await push(KEY, sess.id, f);
		await setCursor(KEY, sess.id, { file: 'src/k.go', line: 1, col: 1, top: 1, bottom: 1 });
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const page = await ctx.newPage();
		const w = watch(page);
		await page.goto(sess.link);
		check('[extras] keyed: badge visible', await until(async () => page.locator('.cs-throwaway').isVisible(), 10000));
		await until(async () => (await state(page)).active === 'src/k.go', 10000);
		const end = await call('POST', `/sessions/${sess.id}/end`, { token: KEY });
		check('[extras] keyed: POST /end → 200 {deleted, throwaway:true}, no final', end.status === 200 && end.json.deleted === sess.id && end.json.throwaway === true && !end.json.final, `${end.status} ${JSON.stringify(end.json)}`);
		check('[extras] keyed: viewer shows the ended page', await until(() => isGonePage(page), 15000));
		const html = (await pageSnapshot(page)).html;
		check('[extras] keyed: nothing left in the DOM', !/KEYED|k\.go|README/.test(html));
		check('[extras] keyed: the URL is not switched to a #s= link', page.url().endsWith(`#live=${sess.id}`), page.url());
		const r = await fetch(`${DIRECT}/snapshots/${m.manifest}/manifest.json`);
		check('[extras] keyed: manifest 404 after the end', r.status === 404, String(r.status));
		// a resize after the end must not mount the layout again
		await page.setViewportSize({ width: 390, height: 844 });
		await sleep(500);
		await page.setViewportSize({ width: 1280, height: 800 });
		await sleep(500);
		check('[extras] resize/rotate after the end: still only the ended page', await isGonePage(page) && await page.locator('.cs-phone, .cs-desktop').count() === 0);
		check('[extras] keyed: no page errors', w.errors.length === 0, w.errors.join(' | '));
		await ctx.close();
	} else {
		check('[extras] keyed: initial key available', false, 'no initial-key in the scratch data dir');
	}

	// live.json says {ended, throwaway} on the very first load (a race with the delete): the ended page
	{
		const sess = await api('POST', '/throwaway', { body: { title: 'race' } });
		await push(sess.token, sess.id, { 'a.txt': 'RACE-CONTENT\n' });
		const ctx = await browser.newContext();
		await ctx.route('**/live.json*', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ version: 1, session: sess.id, seq: 9, ended: true, throwaway: true }) }));
		const page = await ctx.newPage();
		await page.goto(`${BASE}#live=${sess.id}`);
		check('[extras] first live.json already {ended, throwaway} → the ended page', await until(() => isGonePage(page), 10000));
		const ref = await browser.newContext();
		const p2 = await ref.newPage();
		await p2.goto(`${BASE}#live=${randomLiveId(sess.id.length)}`);
		await until(() => isGonePage(p2), 10000);
		const a = await pageSnapshot(page), b = await pageSnapshot(p2);
		check('[extras] …identical to a never-existing link', a.app === b.app && a.title === b.title && a.text === b.text);
		await ctx.close();
		await ref.close();
		await call('DELETE', `/sessions/${sess.id}`, { token: sess.token });
	}

	// a frozen #s=<hash> that does not exist keeps its own page (unchanged); a malformed #live= too
	{
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		await page.goto(`${BASE}#s=${'0'.repeat(64)}`);
		check('[extras] unknown #s=<hash> → "Could not load snapshot … not found" (unchanged)', await until(async () => /Could not load snapshot/.test(await page.textContent('.cs-message h1')) && /not found/.test(await page.textContent('.cs-message')), 8000), await page.textContent('#app'));
		const p2 = await ctx.newPage();
		await p2.goto(`${BASE}#live=NOT-VALID`);
		check('[extras] malformed #live= → "This live link is not valid." (unchanged)', await until(async () => /not valid/.test(await p2.textContent('.cs-message')), 8000));
		await ctx.close();
	}
	await browser.close();
}

let exit = 1;
try {
	for (const P of PROJECTS) {
		if (only.length && !only.includes(P.name)) {
			continue;
		}
		try {
			await runProject(P);
		} catch (err) {
			check(`[${P.name}] ran to completion`, false, err.stack || err);
		}
	}
	if (!only.length || only.includes('extras')) {
		try { await extras(); } catch (err) { check('[extras] ran to completion', false, err.stack || err); }
	}
	const failed = results.filter(r => !r.ok);
	fs.writeFileSync(RESULTS, JSON.stringify({ date: new Date().toISOString(), passed: results.length - failed.length, failed: failed.length, results }, null, 1) + '\n');
	console.log(`results: ${RESULTS}\nscreenshots: ${SHOTS}`);
	console.log(`\n${results.length - failed.length}/${results.length} passed`);
	exit = failed.length ? 1 : 0;
} finally {
	proxy.close();
	cleanup();
	fs.rmSync(tmp, { recursive: true, force: true });
}
process.exit(exit);
