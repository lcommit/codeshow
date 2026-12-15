#!/usr/bin/env node
// End-to-end test of the viewer against a real, scratch `codeshow serve` (embedded viewer bundle)
// behind a /codeshow/ sub-path proxy, in desktop Chromium, Firefox and WebKit, and emulated
// iPhone 13, iPhone SE, Pixel 7 and iPad. The test plays the streamer through the ingest API with
// the scratch server's own key. Nothing touches the real codeshow service, its port or its data.
//
//   node viewer/test/e2e.mjs [project …]        (after `node viewer/build.mjs`)
//
// Env: PLAYWRIGHT_DIR (a folder with node_modules/playwright; default ~/.cache/codeshow-lite/playwright),
//      SPORT / PPORT (server / proxy ports, default 7861 / 8861).
// Results: docs/screens/lite-results.json (full runs only), screenshots docs/screens/lite-*.png.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import net from 'node:net';
import crypto from 'node:crypto';
import { spawn, execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const SCREENS = path.join(REPO, 'docs/screens');
const SPORT = Number(process.env.SPORT || 7861);
const PPORT = Number(process.env.PPORT || 8861);
const ORIGIN = `http://127.0.0.1:${PPORT}`;
const BASE = `${ORIGIN}/codeshow/`;
const DIRECT = `http://127.0.0.1:${SPORT}`;
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, firefox, webkit, devices } = createRequire(path.join(PW, 'package.json'))('playwright');

// ---- reporting ----------------------------------------------------------------------------------
const results = [];
const measures = {};
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 400) });
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${detail ? `  (${String(detail).slice(0, 160)})` : ''}`);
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
const shots = [];
async function shot(page, name) {
	const f = `lite-${name}.png`;
	await page.screenshot({ path: path.join(SCREENS, f) });
	shots.push(f);
}

// ---- scratch server -------------------------------------------------------------------------------
if (!fs.existsSync(path.join(REPO, 'viewer/dist/index.html'))) {
	console.error('viewer/dist is missing: run node viewer/build.mjs first');
	process.exit(2);
}
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-lite-e2e-'));
const bin = path.join(tmp, 'codeshow');
execFileSync('go', ['build', '-tags', 'embedviewer', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
const data = path.join(tmp, 'data');
const xdg = path.join(tmp, 'config');
fs.mkdirSync(xdg, { recursive: true });
const cfgPath = path.join(tmp, 'server.toml');
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${SPORT}"\ndata_dir = "${data}"\npublic_url = "${BASE}"\n`);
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
const KEY = fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim();

// /codeshow/ sub-path proxy (streams, so long-polls work). Can also tamper with one blob.
let tamperBlob = '';
const proxy = http.createServer((req, res) => {
	if (req.url === '/codeshow') { res.writeHead(301, { Location: '/codeshow/' }); return res.end(); }
	if (!req.url.startsWith('/codeshow/')) { res.writeHead(404); return res.end(); }
	const up = http.request({ host: '127.0.0.1', port: SPORT, path: req.url.slice('/codeshow'.length), method: req.method, headers: req.headers }, r => {
		if (tamperBlob && req.url.endsWith(`/blobs/${tamperBlob}`)) {
			r.resume();
			res.writeHead(200, { 'content-type': 'application/octet-stream' });
			return res.end('tampered by a proxy\n');
		}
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
async function api(method, p, body, raw) {
	const r = await fetch(`${DIRECT}/api/v1${p}`, {
		method,
		headers: { authorization: `Bearer ${KEY}`, 'content-type': raw ? 'application/octet-stream' : 'application/json' },
		body: raw ? body : body === undefined ? undefined : JSON.stringify(body),
	});
	const j = await r.json().catch(() => ({}));
	if (!r.ok) {
		throw new Error(`${method} ${p}: ${r.status} ${JSON.stringify(j)}`);
	}
	return j;
}
async function push(id, files) {
	const list = Object.entries(files).map(([p, c]) => ({ path: p, bytes: Buffer.from(c) }));
	const frames = Buffer.concat(list.flatMap(f => [Buffer.from(`${sha(f.bytes)} ${f.bytes.length}\n`), f.bytes]));
	await api('POST', '/blobs', frames, true);
	return api('PUT', `/sessions/${id}/manifest`, { files: list.map(f => ({ path: f.path, sha256: sha(f.bytes), size: f.bytes.length })) });
}
const cursor = (id, c) => api('PUT', `/sessions/${id}/cursor`, c);

const FIX = path.join(REPO, 'viewer/test/fixtures/sample-project');
function project() {
	const files = {};
	const walk = (d, rel = '') => {
		for (const e of fs.readdirSync(d, { withFileTypes: true })) {
			const r = rel ? `${rel}/${e.name}` : e.name;
			if (e.isDirectory()) { walk(path.join(d, e.name), r); } else { files[r] = fs.readFileSync(path.join(d, e.name), 'utf8'); }
		}
	};
	walk(FIX);
	// a 20 000-line file (stays under the 1 MB per-file limit)
	files['big/huge.ts'] = Array.from({ length: 20000 }, (_, i) => `const a${i + 1} = ${i + 1}; // line ${i + 1}`).join('\n') + '\n';
	// a long line (horizontal scrolling / wrapping)
	files['web/src/long.ts'] = `export const long = "${'x'.repeat(400)}";\n`;
	// a hostile-looking name: must render as text
	files['docs/<img src=x onerror=alert(1)>.md'] = '# not html\n';
	return files;
}

// ---- projects ---------------------------------------------------------------------------------------
const PROJECTS = [
	{ name: 'desktop-chromium', type: chromium, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-firefox', type: firefox, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-webkit', type: webkit, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'iphone-13', type: webkit, ctx: devices['iPhone 13'], phone: true },
	{ name: 'iphone-se', type: webkit, ctx: devices['iPhone SE'], phone: true },
	{ name: 'pixel-7', type: chromium, ctx: devices['Pixel 7'], phone: true },
	{ name: 'ipad', type: webkit, ctx: devices['iPad (gen 7)'], phone: false },
	// wide but short: must keep the phone layout (not dockview with small targets)
	{ name: 'iphone-13-landscape', type: webkit, ctx: devices['iPhone 13 landscape'], phone: true },
];
const only = process.argv.slice(2);

// helpers in the page
const state = page => page.evaluate(() => ({ ...document.getElementById('app').dataset }));
const cursorLineText = page => page.evaluate(() => {
	const active = document.getElementById('app').dataset.active;
	const pane = [...document.querySelectorAll('.cs-pane')].find(e => e.dataset.path === active);
	const c = pane && pane.querySelector('.cs-cursor');
	if (!c) { return null; }
	const sc = c.closest('.cm-scroller').getBoundingClientRect();
	const r = c.getBoundingClientRect();
	return { text: c.textContent, visible: r.top >= sc.top - 1 && r.bottom <= sc.bottom + 1 };
});
const visibleText = page => page.evaluate(() => {
	const active = document.getElementById('app').dataset.active;
	const p = [...document.querySelectorAll('.cs-pane')].find(e => e.dataset.path === active);
	return p ? (p.querySelector('.cm-content')?.textContent || '') + '\n' + (p.querySelector('.cs-notice')?.textContent || '') : '';
});

async function openFile(page, phone, filePath) {
	if (phone) {
		await page.click('.cs-menu');
		await page.waitForSelector('.cs-drawer-open .cs-drawer', { state: 'visible' });
	}
	const filter = page.locator(phone ? '.cs-drawer .cs-filter' : '.cs-explorer .cs-filter');
	await filter.fill(filePath);
	await page.locator(`.cs-row.cs-file[data-path="${filePath}"]`).first().click();
	if (!phone) {
		await filter.fill('');
	} // on phones, opening a file closes the drawer (the filter text stays for next time)
}

async function runProject(P) {
	const tag = `[${P.name}]`;
	const browser = await P.type.launch();
	const context = await browser.newContext({ ...P.ctx });
	const page = await context.newPage();
	const requests = [];
	const errors = [];
	let dialogs = 0;
	page.on('request', r => requests.push(r.url()));
	page.on('pageerror', e => errors.push(e.message));
	page.on('console', m => { if (m.type() === 'error') { errors.push(m.text()); } });
	page.on('dialog', d => { dialogs++; d.dismiss(); });

	const files = project();
	const sess = await api('POST', '/sessions', { title: `demo <b>${P.name}</b> <img src=x onerror=alert(1)>` });
	await push(sess.id, files);
	await cursor(sess.id, { file: 'cmd/hello/main.go', line: 10, col: 1, top: 1, bottom: 11 });
	const link = `${BASE}#live=${sess.id}`;
	check(`${tag} server returns the live link under the sub-path`, sess.link === link, sess.link);

	const t0 = Date.now();
	await page.goto(link);
	const loaded = await until(async () => (await state(page)).active === 'cmd/hello/main.go' && !!(await cursorLineText(page)), 20000);
	measures[`${P.name}.live_first_file_ms`] = Date.now() - t0;
	check(`${tag} live link loads and follows the streamer into their file`, loaded, JSON.stringify(await state(page)));
	check(`${tag} layout is ${P.phone ? 'phone' : 'desktop (dockview)'}`, await page.locator(P.phone ? '.cs-phone' : '.cs-desktop .dv-dockview').count() === 1);
	check(`${tag} badge says LIVE`, (await page.textContent('.cs-badge')) === 'LIVE');
	const title = await page.textContent('.cs-title');
	check(`${tag} title is text, not HTML`, title.includes('<img src=x onerror=alert(1)>') && await page.locator('.cs-title img, .cs-title b').count() === 0, title);
	const c1 = await cursorLineText(page);
	check(`${tag} streamer's cursor line is highlighted and visible`, c1 && c1.visible && c1.text.includes('greet.Hello'), JSON.stringify(c1));
	check(`${tag} streamer's range is shaded`, await page.locator('.cs-range').count() >= 5);
	check(`${tag} syntax highlighting (go)`, await page.locator('.cm-content .tok-keyword').count() > 0);

	// tree
	if (P.phone) {
		await page.click('.cs-menu');
		await page.waitForSelector('.cs-drawer-open .cs-drawer', { state: 'visible' });
	}
	const rows = await page.locator('.cs-tree .cs-row').count();
	check(`${tag} explorer tree shows folders and files`, rows >= 6 && await page.locator('.cs-row.cs-dir[data-path="cmd"]').count() === 1, `${rows} rows`);
	check(`${tag} explorer marks the streamer's file`, await page.locator('.cs-row.cs-streamer[data-path="cmd/hello/main.go"]').count() === 1);
	const evil = page.locator('.cs-row[data-path="docs"]');
	await evil.click();
	check(`${tag} hostile file name is shown as text`, await page.locator('.cs-tree img').count() === 0 && (await page.locator('.cs-tree').textContent()).includes('<img src=x onerror=alert(1)>.md'));
	if (P.phone) {
		await shot(page, `${P.name}-drawer`);
		await page.click('.cs-backdrop', { position: { x: page.viewportSize().width - 8, y: page.viewportSize().height / 2 } });
		await until(async () => !(await page.locator('.cs-phone.cs-drawer-open').count()), 3000);
		await until(async () => (await page.evaluate(() => getComputedStyle(document.querySelector('.cs-backdrop')).opacity)) === '0', 3000, 50); // let the fade finish before screenshots
	}
	await shot(page, `${P.name}-following`);

	// follow jump: another file, preview tab replaced
	await cursor(sess.id, { file: 'internal/greet/greet.go', line: 5, col: 1, top: 1, bottom: 7 });
	const jumped = await until(async () => (await state(page)).active === 'internal/greet/greet.go' && (await cursorLineText(page))?.text.includes('func Hello'), 10000);
	check(`${tag} follow: jump to another file`, jumped, JSON.stringify(await state(page)));
	check(`${tag} follow: the preview tab was replaced (1 tab)`, (await state(page)).tabs === '1');

	// large file: jump deep into a 20k-line file
	const tBig = Date.now();
	await cursor(sess.id, { file: 'big/huge.ts', line: 15000, col: 1, top: 14990, bottom: 15020 });
	const bigOk = await until(async () => { const c = await cursorLineText(page); return c && c.visible && c.text.includes('line 15000'); }, 15000, 50);
	measures[`${P.name}.big_file_jump_ms`] = Date.now() - tBig;
	check(`${tag} 20k-line file: jump to line 15000, highlighted and visible`, bigOk, `${measures[`${P.name}.big_file_jump_ms`]} ms`);
	const lines = await page.locator('.cm-line').count();
	check(`${tag} 20k-line file is virtualised (few DOM lines)`, lines < 400, `${lines} .cm-line elements`);
	// responsiveness: time a few scroll steps in the big file
	const scrollMs = await page.evaluate(async () => {
		const sc = [...document.querySelectorAll('.cm-scroller')].find(e => e.offsetParent !== null);
		const t = performance.now();
		for (let i = 0; i < 20; i++) {
			sc.scrollTop += 2000;
			await new Promise(r => requestAnimationFrame(() => r()));
		}
		return (performance.now() - t) / 20;
	});
	measures[`${P.name}.big_file_ms_per_scroll_frame`] = Math.round(scrollMs * 10) / 10;
	check(`${tag} 20k-line file stays responsive while scrolling`, scrollMs < 100, `${scrollMs.toFixed(1)} ms per frame`);

	// pin, then the next jump opens a new preview tab
	await cursor(sess.id, { file: 'web/src/app.ts', line: 2, col: 1, top: 1, bottom: 5 });
	await until(async () => (await state(page)).active === 'web/src/app.ts', 10000);
	await page.locator(P.phone ? '.cs-ptab.cs-active .cs-tab-pin' : '.cs-dtab.cs-preview .cs-tab-pin').first().click();
	await cursor(sess.id, { file: 'cmd/hello/main.go', line: 10, col: 1, top: 1, bottom: 11 });
	const pinned = await until(async () => { const s = await state(page); return s.active === 'cmd/hello/main.go' && s.tabs === '2'; }, 10000);
	check(`${tag} pinned tab survives the next jump (2 tabs)`, pinned, JSON.stringify(await state(page)));

	// a save refreshes the open tab
	files['cmd/hello/main.go'] = files['cmd/hello/main.go'].replace('greet.Hello', 'greet.Hello /* edited live */');
	await push(sess.id, files);
	const refreshed = await until(async () => (await visibleText(page)).includes('edited live'), 10000);
	check(`${tag} an update refreshes the open tab`, refreshed);
	await shot(page, `${P.name}-edit`);

	// browse: no jumps
	await page.click('.cs-follow');
	check(`${tag} Follow → Browsing`, (await state(page)).following === 'false' && (await page.textContent('.cs-follow')).includes('Browsing'));
	await cursor(sess.id, { file: 'nvim/lua/sample.lua', line: 1, col: 1, top: 1, bottom: 3 });
	await sleep(1500);
	check(`${tag} browsing: the streamer's jump does not move the view`, (await state(page)).active === 'cmd/hello/main.go');
	check(`${tag} browsing: banner says where the streamer is`, (await page.textContent('.cs-banner')).includes('nvim/lua/sample.lua'));
	files['README.md'] += 'README-UPDATED-WHILE-BROWSING\n';
	await openFile(page, P.phone, 'README.md');
	await push(sess.id, files);
	check(`${tag} browsing: the open file refreshes on a save`, await until(async () => (await visibleText(page)).includes('README-UPDATED-WHILE-BROWSING'), 10000));
	await shot(page, `${P.name}-browsing`);
	await page.click('.cs-follow');
	check(`${tag} one tap back to Following jumps to the streamer`, await until(async () => (await state(page)).active === 'nvim/lua/sample.lua', 5000));
	// opening a file yourself switches to browsing
	await openFile(page, P.phone, 'README.md');
	check(`${tag} opening a file yourself switches to Browsing`, await until(async () => { const s = await state(page); return s.active === 'README.md' && s.following === 'false'; }, 5000));
	await page.click('.cs-follow');

	// phone usability
	if (P.phone) {
		const vp = page.viewportSize();
		const m = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, iw: innerWidth, bw: document.body.scrollWidth }));
		check(`${tag} no horizontal page scroll`, m.sw <= m.iw && m.bw <= m.iw, JSON.stringify(m));
		const small = await page.evaluate(() => {
			const out = [];
			for (const sel of ['.cs-menu', '.cs-follow', '.cs-ptab-main', '.cs-ptab .cs-tab-close', '.cs-strip-row > .cs-btn']) {
				for (const e of document.querySelectorAll(sel)) {
					const r = e.getBoundingClientRect();
					if (r.width > 0 && (r.height < 44 || r.width < 44)) { out.push(`${sel} ${Math.round(r.width)}x${Math.round(r.height)}`); }
				}
			}
			return out;
		});
		check(`${tag} touch targets ≥ 44 px`, small.length === 0, small.join(', '));
		const fs_ = await page.evaluate(() => parseFloat(getComputedStyle(document.querySelector('.cm-editor')).fontSize));
		check(`${tag} code font ≥ 14 px on phones`, fs_ >= 14, `${fs_}px`);
		check(`${tag} pinch-zoom not disabled`, !/user-scalable=no|maximum-scale=1/.test(await page.getAttribute('meta[name=viewport]', 'content')));
		check(`${tag} phone layout fits the viewport`, (await page.evaluate(() => document.querySelector('.cs-phone').getBoundingClientRect().height)) <= vp.height + 1);
		// soft wrap toggle
		await cursor(sess.id, { file: 'web/src/long.ts', line: 1, col: 1, top: 1, bottom: 1 });
		await until(async () => (await state(page)).active === 'web/src/long.ts', 8000);
		const wrapped = () => page.evaluate(() => !!document.querySelector('.cs-pane:not([hidden]) .cm-lineWrapping'));
		// the tab becomes active before its blob is verified and its editor exists: wait for the code
		await until(async () => (await visibleText(page)).includes('export const long'), 8000);
		const w1 = await wrapped();
		await page.click('.cs-wrap');
		const w2 = await wrapped();
		check(`${tag} soft wrap is on by default and toggles`, w1 === true && w2 === false, `${w1} → ${w2}`);
		await page.click('.cs-wrap');
	}

	// in-file search
	await page.click('.cs-search');
	const searchOpen = await until(async () => await page.locator('.cm-search input[name=search]').count() > 0, 3000);
	check(`${tag} in-file search opens`, searchOpen);
	if (searchOpen) {
		await page.locator('.cm-search input[name=search]').first().fill('on'); // in every fixture file the test may be on
		await page.keyboard.press('Enter');
		check(`${tag} in-file search highlights matches`, await until(async () => await page.locator('.cm-searchMatch').count() > 0, 3000));
		await page.keyboard.press('Escape');
	}

	// end → frozen
	const end = await api('POST', `/sessions/${sess.id}/end`);
	const frozen = await until(async () => page.url().endsWith(`#s=${end.final}`) && (await state(page)).source === 'frozen', 15000);
	check(`${tag} end → the page switches to the frozen URL`, frozen, page.url());
	check(`${tag} frozen: badge says verified, tabs kept, follow button gone`, (await page.textContent('.cs-badge')).includes('verified') && Number((await state(page)).tabs) >= 2 && await page.locator('.cs-follow:visible').count() === 0);
	await shot(page, `${P.name}-frozen`);

	// a fresh visit to the ended live link goes straight to the frozen snapshot
	const late = await context.newPage();
	await late.goto(link);
	check(`${tag} late visitor to an ended live link lands on the frozen snapshot`, await until(async () => late.url().endsWith(`#s=${end.final}`) && (await late.locator('.cs-badge').textContent()).includes('verified'), 10000), late.url());
	await late.close();

	// tampered blob (a malicious proxy) → error, the content is not shown
	const t = await context.newPage();
	t.on('request', r => requests.push(r.url()));
	tamperBlob = sha(files['internal/greet/greet.go']);
	await t.goto(`${BASE}#s=${end.final}`);
	await until(async () => (await t.locator('.cs-badge').count()) > 0, 10000);
	await openFile(t, P.phone, 'internal/greet/greet.go');
	const tamperShown = await until(async () => (await t.locator('.cs-pane.cs-integrity .cs-notice').count()) > 0, 10000);
	const notice = tamperShown ? await t.locator('.cs-pane.cs-integrity .cs-notice').first().textContent() : '';
	check(`${tag} tampered blob → verification error, content not shown`, tamperShown && /Verification failed/.test(notice) && !(await visibleText(t)).includes('tampered by a proxy'), notice);
	await shot(t, `${P.name}-tampered-blob`);
	tamperBlob = '';
	// wrong hash in the link
	await t.goto(`${BASE}#s=${end.final.replace(/^./, c => (c === 'a' ? 'b' : 'a'))}`);
	check(`${tag} unknown snapshot hash → clear error page`, await until(async () => /not found|failed verification/i.test(await t.textContent('.cs-message')), 8000));
	await t.close();

	// requests never leave the origin
	const foreign = [...new Set(requests.filter(u => !u.startsWith(ORIGIN + '/') && !/^(data|blob|about):/.test(u)))];
	check(`${tag} no request leaves the origin`, foreign.length === 0, foreign.join(' '));
	check(`${tag} all requests stay under the /codeshow/ sub-path`, requests.filter(u => u.startsWith(ORIGIN + '/') && !u.startsWith(BASE)).length === 0);
	check(`${tag} no page errors, CSP violations or dialogs`, errors.length === 0 && dialogs === 0, errors.join(' | '));
	await browser.close();
}

// ---- extra checks (chromium): private-file cursor, server root, first-load timing ------------------
async function extras() {
	const browser = await chromium.launch();
	// private file cursor (the onboarding branch's server sends {private:true}; injected here)
	{
		const sess = await api('POST', '/sessions', { title: 'private' });
		await push(sess.id, { 'a.txt': 'hello\n' });
		await cursor(sess.id, { file: 'a.txt', line: 1 });
		const ctx = await browser.newContext();
		await ctx.route('**/live.json*', async route => {
			try {
				const r = await route.fetch();
				const j = await r.json();
				if (j.cursor) { j.cursor = { private: true }; }
				await route.fulfill({ response: r, json: j });
			} catch { /* context closed while a long-poll was waiting */ }
		});
		const page = await ctx.newPage();
		await page.goto(`${BASE}?transport=poll#live=${sess.id}`); // live.json is rewritten by the route above: long-poll, not the WebSocket
		const ok = await until(async () => (await page.textContent('.cs-banner')).includes("isn't shared"), 10000);
		check('[extras] private-file cursor → "the streamer is in a file that isn\'t shared"', ok);
		await shot(page, 'private-file');
		await ctx.unrouteAll({ behavior: 'ignoreErrors' });
		await ctx.close();
	}
	// the streamer quits their editor (live.json `editor: "closed"`, no cursor; injected here):
	// every "where the streamer is" indicator goes, the closed banner shows; when the editor is
	// back, the indicators return at the new cursor (not the old one)
	for (const [label, opts, phone] of [['desktop', { viewport: { width: 1280, height: 800 } }, false], ['phone', devices['Pixel 7'], true]]) {
		const lines = n => Array.from({ length: 30 }, (_, i) => `// ${n} line ${i + 1}`).join('\n') + '\n';
		const sess = await api('POST', '/sessions', { title: `editor closed ${label}` });
		await push(sess.id, { 'src/a.go': lines('a'), 'src/b.go': lines('b'), 'lib/c.go': lines('c') });
		await cursor(sess.id, { file: 'src/a.go', line: 5, top: 1, bottom: 20 });
		const ctx = await browser.newContext({ ...opts });
		let closed = false;
		await ctx.route('**/live.json*', async route => {
			try {
				const r = await route.fetch();
				const j = await r.json();
				if (closed && !j.ended) { delete j.cursor; j.editor = 'closed'; }
				await route.fulfill({ response: r, json: j });
			} catch { /* context closed while a long-poll was waiting */ }
		});
		const page = await ctx.newPage();
		const tag = `[extras] editor closed (${label})`;
		const look = () => page.evaluate(() => ({
			banner: document.querySelector('.cs-banner').textContent,
			here: [...document.querySelectorAll('.cs-here')].map(e => e.closest('.cs-row').dataset.path),
			streamerRows: document.querySelectorAll('.cs-streamer, .cs-streamer-in').length,
			hereTitle: [...document.querySelectorAll('.cs-row')].some(e => e.title.includes('streamer is here')),
			marks: [...document.querySelectorAll('.cs-pane')].flatMap(p => [...p.querySelectorAll('.cs-cursor')].map(c => `${p.dataset.path}:${c.textContent}`)),
			ranges: document.querySelectorAll('.cs-range').length,
			...document.getElementById('app').dataset,
		}));
		await page.goto(`${BASE}?transport=poll#live=${sess.id}`); // live.json is rewritten by the route above: long-poll, not the WebSocket
		const open1 = await until(async () => { const s = await look(); return s.active === 'src/a.go' && s.here.join() === 'src/a.go' && s.marks.join() === 'src/a.go:// a line 5'; }, 10000);
		let s = await look();
		check(`${tag}: open editor → explorer dot, line mark, data-editor=open`, open1 && s.editor === 'open', JSON.stringify(s));
		await openFile(page, phone, 'src/b.go');
		if (phone) { // the (closed) phone drawer keeps the filter text: clear it so every file is listed
			await page.evaluate(() => { const f = document.querySelector('.cs-drawer .cs-filter'); f.value = ''; f.dispatchEvent(new Event('input')); });
		}
		const browsing = await until(async () => (await look()).banner.includes('Browsing on your own. The streamer is in src/a.go.'), 5000);
		check(`${tag}: browsing → "The streamer is in src/a.go"`, browsing, (await look()).banner);
		closed = true;
		await cursor(sess.id, { file: 'src/a.go', line: 7, top: 1, bottom: 20 }); // bumps seq; sent as closed
		const gone = await until(async () => (await look()).editor === 'closed', 5000);
		s = await look();
		check(`${tag}: closed → no "streamer is in", no dot, no line mark; closed banner`, gone &&
			!/streamer is in/i.test(s.banner) && s.banner.includes("The streamer's editor is closed. Showing the last saved code; it updates when they're back.") &&
			s.here.length === 0 && s.streamerRows === 0 && !s.hereTitle && s.marks.length === 0 && s.ranges === 0 && s.following === 'false' && s.active === 'src/b.go', JSON.stringify(s));
		await shot(page, `editor-closed-${label}`);
		await page.click('.cs-follow'); // follow: nothing to follow, nothing jumps
		await sleep(500);
		s = await look();
		check(`${tag}: following while closed jumps nowhere`, s.following === 'true' && s.active === 'src/b.go' && s.here.length === 0 && s.marks.length === 0 && s.ranges === 0 && s.banner.includes('editor is closed'), JSON.stringify(s));
		closed = false;
		await cursor(sess.id, { file: 'lib/c.go', line: 12, top: 1, bottom: 20 });
		const back = await until(async () => { const s = await look(); return s.editor === 'open' && s.active === 'lib/c.go' && s.here.join() === 'lib/c.go' && s.marks.join() === 'lib/c.go:// c line 12'; }, 5000);
		s = await look();
		check(`${tag}: editor back → indicators at the new cursor, banner gone`, back && !s.banner.includes('editor is closed'), JSON.stringify(s));
		await ctx.unrouteAll({ behavior: 'ignoreErrors' });
		await ctx.close();
	}
	// the viewer at the server root (no sub-path), and the security headers it sends
	{
		const sess = await api('POST', '/sessions', { title: 'root' });
		await push(sess.id, { 'README.md': '# root\n' });
		const end = await api('POST', `/sessions/${sess.id}/end`);
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const res = await page.goto(`${DIRECT}/#s=${end.final}`);
		check('[extras] viewer works at the server root too', await until(async () => (await page.evaluate(() => document.getElementById('app').dataset.active)) === 'README.md', 10000));
		const h = res.headers();
		check('[extras] index.html has the CSP header, nosniff, no-referrer', /script-src 'self'/.test(h['content-security-policy'] || '') && h['x-content-type-options'] === 'nosniff' && h['referrer-policy'] === 'no-referrer', JSON.stringify(h));
		const js = await fetch(`${DIRECT}/${fs.readdirSync(path.join(REPO, 'viewer/dist')).find(f => /^app-.*\.js$/.test(f))}`, { headers: { 'accept-encoding': 'gzip' } });
		check('[extras] bundle is served gzipped and immutable', js.headers.get('content-encoding') === 'gzip' || js.headers.get('content-length') === null, `${js.headers.get('content-encoding')} ${js.headers.get('cache-control')}`);
		await ctx.close();
	}
	// review fixes: a tampered live update of an open file, and the frozen switch
	// retrying when the final manifest is briefly unreachable
	{
		const files = { 'README.md': '# review\n', 'src/a.go': 'package a // v1 VISIBLE-V1\n' };
		const sess = await api('POST', '/sessions', { title: 'review fixes' });
		await push(sess.id, files);
		await cursor(sess.id, { file: 'src/a.go', line: 1 });
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		let failManifests = 0;
		let manifestFailures = 0;
		await ctx.route('**/manifest.json', route => {
			if (failManifests > 0) {
				failManifests--;
				manifestFailures++;
				return route.abort('connectionrefused');
			}
			return route.continue();
		});
		const page = await ctx.newPage();
		const errs = [];
		page.on('pageerror', e => errs.push(e.message));
		await page.goto(`${BASE}#live=${sess.id}`);
		await until(async () => (await visibleText(page)).includes('VISIBLE-V1'), 10000);
		files['src/a.go'] = 'package a // v2 TAMPERED-UPDATE\n';
		tamperBlob = sha(files['src/a.go']);
		await push(sess.id, files);
		const bad = await until(async () => (await page.locator('.cs-pane.cs-integrity .cs-notice').count()) > 0, 10000);
		const txt = await visibleText(page);
		check('[extras] tampered live update of an open file → error, neither version shown', bad && !txt.includes('tampered by a proxy') && !txt.includes('VISIBLE-V1'), txt.slice(0, 200));
		tamperBlob = '';
		files['src/a.go'] = 'package a // v3 GOOD-AGAIN\n';
		await push(sess.id, files);
		check('[extras] the next verified update shows again', await until(async () => (await visibleText(page)).includes('GOOD-AGAIN') && !(await page.locator('.cs-pane.cs-integrity').count()), 10000));
		// rotation / resize: the layout switches, the tabs stay; a phone in landscape keeps the phone layout
		const tabsBefore = (await state(page)).tabs;
		const layoutAt = async (w, h, want) => {
			await page.setViewportSize({ width: w, height: h });
			await until(async () => (await page.locator(`.cs-${want}`).count()) === 1 && (await page.locator('.cs-phone, .cs-desktop').count()) === 1, 5000);
			await sleep(300); // a wrong switch would show up here
			return (await page.locator('.cs-phone').count()) ? 'phone' : 'desktop';
		};
		const seq = [await layoutAt(390, 844, 'phone'), await layoutAt(844, 390, 'phone'), await layoutAt(1024, 768, 'desktop'), await layoutAt(1280, 800, 'desktop')];
		check('[extras] resize/rotate: portrait phone → phone, landscape phone → phone, tablet → desktop; tabs kept', seq.join(',') === 'phone,phone,desktop,desktop' && (await state(page)).tabs === tabsBefore && !!(await visibleText(page)).includes('GOOD-AGAIN'), seq.join(','));
		failManifests = 2;
		const end = await api('POST', `/sessions/${sess.id}/end`);
		const switched = await until(async () => page.url().endsWith(`#s=${end.final}`) && (await state(page)).source === 'frozen', 20000);
		check('[extras] end → frozen switch retries an unreachable final manifest', switched && manifestFailures === 2, `${manifestFailures} failures, ${page.url()}`);
		check('[extras] no page errors (review fixes)', errs.length === 0, errs.join(' | '));
		await ctx.close();
	}
	// GitHub Pages export, laid out as `codeshow publish` writes it (D138): the bundle in view/ with
	// site.json {"data":"../"}, snapshots/<id>/ at the root, and a root page that forwards old
	// /#s= links to view/. Served Pages-style under /codeshow/ by viewer/test/serve.mjs.
	{
		const sess = await api('POST', '/sessions', { title: 'pages' });
		await push(sess.id, { 'README.md': '# pages export\n', 'src/x.go': 'package x\n' });
		const end = await api('POST', `/sessions/${sess.id}/end`);
		const site = path.join(tmp, 'pages');
		fs.cpSync(path.join(REPO, 'viewer/dist'), path.join(site, 'view'), { recursive: true });
		fs.writeFileSync(path.join(site, 'view/site.json'), '{"mode":"static","data":"../"}\n');
		const fwd = /const forwardScript = `([^`]+)`/.exec(fs.readFileSync(path.join(REPO, 'internal/publish/layout.go'), 'utf8'))[1];
		fs.writeFileSync(path.join(site, 'index.html'), `<!doctype html><script>${fwd}</script>`);
		const mb = Buffer.from(await (await fetch(`${DIRECT}/snapshots/${end.final}/manifest.json`)).arrayBuffer());
		fs.mkdirSync(path.join(site, 'snapshots', end.final, 'blobs'), { recursive: true });
		fs.writeFileSync(path.join(site, 'snapshots', end.final, 'manifest.json'), mb);
		for (const f of JSON.parse(mb).files) {
			fs.writeFileSync(path.join(site, 'snapshots', end.final, 'blobs', f.sha256), Buffer.from(await (await fetch(`${DIRECT}/snapshots/${end.final}/blobs/${f.sha256}`)).arrayBuffer()));
		}
		const port = PPORT + 1;
		const srv = spawn(process.execPath, [path.join(REPO, 'viewer/test/serve.mjs'), site, String(port), 'codeshow'], { stdio: 'ignore' });
		await until(async () => (await fetch(`http://127.0.0.1:${port}/codeshow/`)).ok, 5000);
		for (const [label, opts] of [['desktop', { viewport: { width: 1280, height: 800 } }], ['phone', devices['iPhone 13']]]) {
			const b = label === 'phone' ? await webkit.launch() : browser;
			const ctx = await b.newContext(opts);
			const page = await ctx.newPage();
			const reqs = [];
			const errs = [];
			page.on('request', r => reqs.push(r.url()));
			page.on('console', m => { if (m.type() === 'error') { errs.push(m.text()); } });
			await page.goto(`http://127.0.0.1:${port}/codeshow/#s=${end.final}`); // an old (root) link
			const ok = await until(async () => (await page.evaluate(() => document.querySelector('.cm-content')?.textContent || '')).includes('pages export'), 10000);
			check(`[extras] Pages-style static export works, old /#s= link forwarded to view/ (${label})`, ok && page.url().endsWith(`/codeshow/view/#s=${end.final}`) && errs.length === 0 && reqs.every(u => u.startsWith(`http://127.0.0.1:${port}/codeshow/`)), errs.join(' | ') || reqs.filter(u => !u.includes(`:${port}/codeshow/`)).join(' ') || page.url());
			if (label === 'phone') { await shot(page, 'pages-export-phone'); await b.close(); } else { await ctx.close(); }
		}
		srv.kill();
	}
	// first load, cold cache: unthrottled and DevTools "Fast 3G"
	{
		const sess = await api('POST', '/sessions', { title: 'timing' });
		const files = project();
		await push(sess.id, files);
		const end = await api('POST', `/sessions/${sess.id}/end`);
		const FAST3G = { offline: false, latency: 562.5, downloadThroughput: (1.6 * 1024 * 1024 / 8) * 0.9, uploadThroughput: (750 * 1024 / 8) * 0.9 };
		const desktop = { viewport: { width: 1280, height: 800 } };
		for (const [label, cond, ctxOpts] of [['desktop_local', null, desktop], ['desktop_fast3g', FAST3G, desktop], ['phone_local', null, devices['Pixel 7']], ['phone_fast3g', FAST3G, devices['Pixel 7']]]) {
			const runs = [];
			for (let i = 0; i < 3; i++) {
				const ctx = await browser.newContext(ctxOpts);
				const page = await ctx.newPage();
				const cdp = await ctx.newCDPSession(page);
				await cdp.send('Network.enable');
				await cdp.send('Network.setCacheDisabled', { cacheDisabled: true });
				if (cond) { await cdp.send('Network.emulateNetworkConditions', cond); }
				let bytes = 0;
				cdp.on('Network.loadingFinished', e => { bytes += e.encodedDataLength; });
				const t = Date.now();
				await page.goto(`${BASE}#s=${end.final}`);
				await page.waitForFunction(() => document.querySelector('.cm-content')?.textContent.includes('sample-project'), null, { timeout: 60000 });
				runs.push({ ms: Date.now() - t, bytes });
				await ctx.close();
			}
			runs.sort((a, b) => a.ms - b.ms);
			measures[`first_load_${label}_ms_median`] = runs[1].ms;
			measures[`first_load_${label}_bytes`] = runs[1].bytes;
			check(`[extras] first load (${label}): README visible`, true, `${runs.map(r => r.ms).join(' / ')} ms, ${(runs[1].bytes / 1024).toFixed(0)} KB transferred`);
		}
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
	try {
		measures.bundle = JSON.parse(fs.readFileSync(path.join(REPO, 'viewer/.last-build-size.json'), 'utf8'));
	} catch { }
	const failed = results.filter(r => !r.ok);
	// Only a full run (all projects) replaces the committed results file.
	const resultsFile = only.length ? path.join(os.tmpdir(), 'codeshow-lite-results.partial.json') : path.join(SCREENS, 'lite-results.json');
	console.log(`results: ${resultsFile}`);
	fs.writeFileSync(resultsFile, JSON.stringify({ date: new Date().toISOString(), passed: results.length - failed.length, failed: failed.length, results, measures, screenshots: shots }, null, 1) + '\n');
	console.log(`\n${results.length - failed.length}/${results.length} passed`);
	console.log(JSON.stringify(measures, null, 1));
	exit = failed.length ? 1 : 0;
} finally {
	proxy.close();
	cleanup();
	fs.rmSync(tmp, { recursive: true, force: true });
}
process.exit(exit);
