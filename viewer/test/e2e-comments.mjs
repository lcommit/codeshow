#!/usr/bin/env node
// End-to-end test of viewer comments (D210–D214) against a real, scratch `codeshow serve`
// (embedded viewer bundle) behind a /codeshow/ sub-path proxy: desktop Chromium, Firefox and
// WebKit, and emulated iPhone 13, iPhone SE and Pixel 7.
//
//   select lines → Comment → drafts survive a reload → Share (name, ≤ 1,800 characters) → the link
//   opened in a fresh browser context → the file with every comment in place, verified.
//   Also: a deleted throwaway session (excerpts), a tampered blob (warning), a changed file, a live
//   session whose manifest was pruned (verified through the current one), the length budget,
//   hostile links, XSS in names and text, and that no request or WebSocket frame carries the
//   payload, a comment or the name.
//
//   node viewer/test/e2e-comments.mjs [project …]      (after `node viewer/build.mjs`)
//
// Env: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright), SPORT / PPORT (default 7871 / 8871).
// Results: docs/screens/comments-results.json (full runs), screenshots docs/screens/comments-*.png.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import net from 'node:net';
import crypto from 'node:crypto';
import { spawn, execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';
import { decodePayload, encodePayload, payloadOf } from '../src/comments.ts';

const REPO = path.resolve(import.meta.dirname, '../..');
const SCREENS = path.join(REPO, 'docs/screens');
const SPORT = Number(process.env.SPORT || 7871);
const PPORT = Number(process.env.PPORT || 8871);
const ORIGIN = `http://127.0.0.1:${PPORT}`;
const BASE = `${ORIGIN}/codeshow/`;
const DIRECT = `http://127.0.0.1:${SPORT}`;
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, firefox, webkit, devices } = createRequire(path.join(PW, 'package.json'))('playwright');

const results = [];
const measures = {};
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 400) });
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
const shots = [];
async function shot(page, name) {
	const f = `comments-${name}.png`;
	await page.screenshot({ path: path.join(SCREENS, f) });
	shots.push(f);
}

// ---- scratch server + proxy (as viewer/test/e2e.mjs) -------------------------------------------------
if (!fs.existsSync(path.join(REPO, 'viewer/dist/index.html'))) {
	console.error('viewer/dist is missing: run node viewer/build.mjs first');
	process.exit(2);
}
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-comments-e2e-'));
const bin = path.join(tmp, 'codeshow');
execFileSync('go', ['build', '-tags', 'embedviewer', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
const data = path.join(tmp, 'data');
const xdg = path.join(tmp, 'config');
fs.mkdirSync(xdg, { recursive: true });
const cfgPath = path.join(tmp, 'server.toml');
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${SPORT}"\ndata_dir = "${data}"\npublic_url = "${BASE}"\n`);
const env = { ...process.env, XDG_CONFIG_HOME: xdg, CODESHOW_CONFIG: cfgPath };
let serverLog = '';
const server = spawn(bin, ['serve', '--config', cfgPath], { stdio: ['ignore', 'pipe', 'pipe'], env });
server.stderr.on('data', d => { serverLog += d; });
server.stdout.on('data', d => { serverLog += d; });
const cleanup = () => { try { server.kill('SIGKILL'); } catch { } };
process.on('exit', cleanup);
if (!await until(async () => (await fetch(`${DIRECT}/healthz`)).ok, 15000)) {
	console.error('server did not start\n' + serverLog);
	process.exit(1);
}
await until(async () => fs.existsSync(path.join(data, 'initial-key')), 5000);
const KEY = fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim();

// Every request the proxy sees (URL, headers, body): the payload must never be among them.
const proxied = [];
let tamperBlob = '';
const proxy = http.createServer((req, res) => {
	const chunks = [];
	req.on('data', c => chunks.push(c));
	req.on('end', () => proxied.push({ url: req.url, headers: JSON.stringify(req.headers), body: Buffer.concat(chunks).toString('utf8') }));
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
proxy.on('upgrade', (req, sock, head) => {
	proxied.push({ url: req.url, headers: JSON.stringify(req.headers), body: '' });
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

// ---- the streamer ---------------------------------------------------------------------------------------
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
const MAIN = fs.readFileSync(path.join(REPO, 'viewer/test/fixtures/sample-project/cmd/hello/main.go'), 'utf8');
const GREET = fs.readFileSync(path.join(REPO, 'viewer/test/fixtures/sample-project/internal/greet/greet.go'), 'utf8');
const files = () => ({ 'README.md': '# sample\n\nA sample project.\nIt has a few files.\n', 'cmd/hello/main.go': MAIN, 'internal/greet/greet.go': GREET });

// ---- hostile strings ---------------------------------------------------------------------------------------
const XSS_TEXT = 'Look <img src=x onerror="window.__pwned=1"> <script>window.__pwned=2</script> [x](javascript:window.__pwned=3) <a href="javascript:window.__pwned=4">y</a> https://example.com/?q=<b>z</b>';
const XSS_NAME = '<img src=x onerror=window.__pwned=5>Mallory';
const PLAIN_TEXT = 'Second note: the greeting could take a name.';

const PROJECTS = [
	{ name: 'desktop-chromium', type: chromium, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-firefox', type: firefox, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'desktop-webkit', type: webkit, ctx: { viewport: { width: 1280, height: 800 } }, phone: false },
	{ name: 'iphone-13', type: webkit, ctx: devices['iPhone 13'], phone: true },
	{ name: 'iphone-se', type: webkit, ctx: devices['iPhone SE'], phone: true },
	{ name: 'pixel-7', type: chromium, ctx: devices['Pixel 7'], phone: true, longPress: true },
];
const only = process.argv.slice(2);

// ---- helpers in the page -------------------------------------------------------------------------------------
const ds = page => page.evaluate(() => ({ ...document.getElementById('app').dataset }));
const pane = (page, p) => page.locator(`.cs-pane[data-path="${p}"]`);
const gutterLine = (page, p, n) => pane(page, p).locator('.cm-lineNumbers .cm-gutterElement').filter({ hasText: new RegExp(`^${n}$`) }).first();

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
	}
	await until(async () => (await ds(page)).active === filePath && await pane(page, filePath).locator('.cm-content').count() > 0, 10000);
}

/** Selects lines from..to the way a person would: drag the line numbers (mouse), long-press and drag (Android), or tap two line numbers (iPhone). */
async function selectLines(page, P, ctx, file, from, to) {
	const a = gutterLine(page, file, from);
	const b = gutterLine(page, file, to);
	await a.waitFor({ state: 'visible' });
	if (!P.phone) {
		const ba = await a.boundingBox();
		const bb = await b.boundingBox();
		await page.mouse.move(ba.x + ba.width / 2, ba.y + ba.height / 2);
		await page.mouse.down();
		await page.mouse.move(bb.x + bb.width / 2, bb.y + bb.height / 2, { steps: 5 });
		await page.mouse.up();
		return 'drag';
	}
	if (P.longPress) {
		// A long press on the code of line `from`, then drag down to `to` (CDP touch events).
		const lineEl = pane(page, file).locator('.cm-line').nth(from - 1);
		const la = await lineEl.boundingBox();
		const lb = await pane(page, file).locator('.cm-line').nth(to - 1).boundingBox();
		const cdp = await ctx.newCDPSession(page);
		const x = la.x + 40;
		await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y: la.y + la.height / 2 }] });
		await sleep(650);
		await cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x, y: (la.y + lb.y) / 2 + lb.height / 2 }] });
		await cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x, y: lb.y + lb.height / 2 }] });
		await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
		await cdp.detach();
		return 'long-press + drag';
	}
	await a.tap();
	if (to !== from) {
		await b.tap();
	}
	return 'tap + tap';
}

async function comment(page, text) {
	await page.click('.cs-selbar-go');
	const ta = page.locator('.cs-compose textarea');
	await ta.waitFor({ state: 'visible' });
	await ta.fill(text);
	await page.click('.cs-compose .cs-primary');
	await page.locator('.cs-compose').waitFor({ state: 'detached' });
}

/** Opens Share, sets the name, waits for the link; returns { link, length, fits, excerpts }. */
async function share(page, name) {
	await page.click('.cs-comment-btn');
	await page.locator('.cs-share').waitFor({ state: 'visible' });
	if (name !== undefined) {
		await page.fill('.cs-share input', name);
	}
	await until(async () => (await page.locator('.cs-budget').getAttribute('data-length')) !== null, 10000);
	await sleep(300); // the name's re-render
	const length = Number(await page.locator('.cs-budget').getAttribute('data-length'));
	const fits = (await page.locator('.cs-budget').getAttribute('data-fits')) === 'true';
	const excerpts = await page.locator('.cs-budget').getAttribute('data-excerpts');
	const link = await page.inputValue('.cs-link-out');
	return { link, length, fits, excerpts };
}

/** Records everything a context sends: requests (URL, headers, body) and WebSocket frames. */
function recorder(ctx) {
	const sent = [];
	ctx.on('request', async r => {
		let headers = '';
		try { headers = JSON.stringify(await r.allHeaders()); } catch { }
		sent.push(`${r.url()}\n${headers}\n${r.postData() || ''}`);
	});
	ctx.on('page', p => p.on('websocket', ws => {
		sent.push(ws.url());
		ws.on('framesent', f => sent.push(String(f.payload)));
	}));
	return sent;
}

function leaks(sent, secrets) {
	const hits = [];
	for (const s of sent) {
		for (const [label, v] of Object.entries(secrets)) {
			if (v && s.includes(v)) {
				hits.push(`${label} in ${s.slice(0, 80)}`);
			}
		}
	}
	return hits;
}

async function inert(page) {
	return page.evaluate(() => ({
		pwned: window.__pwned,
		bad: document.querySelectorAll('#app img, #app script, #app iframe, #app a[href^="javascript"], #app b').length,
	}));
}

async function runProject(P) {
	const tag = `[${P.name}]`;
	const browser = await P.type.launch();
	const ctxOpts = { ...P.ctx };
	if (P.type === chromium) {
		ctxOpts.permissions = ['clipboard-read', 'clipboard-write'];
	}
	const ctx = await browser.newContext(ctxOpts);
	const sentA = recorder(ctx);
	const page = await ctx.newPage();
	const errors = [];
	let dialogs = 0;
	page.on('pageerror', e => errors.push(e.message));
	page.on('dialog', d => { dialogs++; d.dismiss(); });

	const sess = await api('POST', '/sessions', { title: `comments ${P.name}` });
	await push(sess.id, files());
	await api('PUT', `/sessions/${sess.id}/cursor`, { file: 'README.md', line: 1, col: 1, top: 1, bottom: 4 });
	await page.goto(`${BASE}#live=${sess.id}`);
	await until(async () => (await ds(page)).active === 'README.md', 20000);
	check(`${tag} live session loads (following the streamer)`, (await ds(page)).following === 'true');

	// 1. Select lines 9–11 of main.go → Comment.
	await openFile(page, P.phone, 'cmd/hello/main.go');
	const how = await selectLines(page, P, ctx, 'cmd/hello/main.go', 9, 11);
	const barOk = await until(async () => (await page.locator('.cs-selbar:not([hidden]) .cs-selbar-text').textContent()).includes('Lines 9–11'), 5000);
	check(`${tag} selecting lines 9–11 (${how}) shows the comment bar`, barOk, await page.locator('.cs-selbar').textContent().catch(() => ''));
	check(`${tag} selecting lines pauses following`, (await ds(page)).following === 'false');
	await comment(page, XSS_TEXT);
	await until(async () => (await ds(page)).comments === '1');
	const note = pane(page, 'cmd/hello/main.go').locator('.cs-note');
	check(`${tag} the draft appears under line 11 as text`, (await note.count()) === 1 && (await note.locator('.cs-note-text').textContent()) === XSS_TEXT);
	check(`${tag} the commented lines are highlighted`, (await pane(page, 'cmd/hello/main.go').locator('.cm-line.cs-cmt-line').count()) === 3);
	if (P.name === 'desktop-chromium' || P.name === 'iphone-13') {
		await shot(page, `${P.name}-draft`);
	}

	// 2. A second comment, in another file (one line).
	await openFile(page, P.phone, 'internal/greet/greet.go');
	await selectLines(page, P, ctx, 'internal/greet/greet.go', 3, 3);
	await until(async () => (await page.locator('.cs-selbar-text').textContent()).includes('Line 3'), 5000);
	await comment(page, PLAIN_TEXT);
	check(`${tag} two drafts in two files`, await until(async () => (await ds(page)).comments === '2'));

	// 3. Drafts survive a reload.
	await page.reload();
	await until(async () => (await ds(page)).comments === '2', 15000);
	check(`${tag} drafts survive a reload`, (await ds(page)).comments === '2');

	// 4. Share: the name (hostile), the length, the link.
	const sh = await share(page, XSS_NAME);
	measures[`${P.name}.link_chars`] = sh.length;
	check(`${tag} the link fits Discord (≤ 1,800 characters)`, sh.fits && sh.link.length === sh.length && sh.length <= 1800, `${sh.length} chars, excerpts ${sh.excerpts}`);
	check(`${tag} the link points at this viewer`, sh.link.startsWith(`${BASE}#c=`), sh.link.slice(0, 60));
	if (P.name === 'desktop-chromium' || P.name === 'iphone-13') {
		await shot(page, `${P.name}-share`);
	}
	await page.click('.cs-share .cs-primary');
	const status = page.locator('.cs-share p.cs-fine[role="status"]');
	await until(async () => (await status.textContent()) !== '', 5000);
	const after = await status.textContent();
	if (after.includes('Copied')) {
		check(`${tag} Copy link copies and clears the drafts`, await until(async () => (await ds(page)).comments === '0'), after);
	} else {
		check(`${tag} Copy link: blocked here, says so (the link is selectable)`, after.includes('blocked'), after);
		await page.click('.cs-share .cs-danger');
		await page.click('.cs-share .cs-danger');
	}
	await page.keyboard.press('Escape');

	// 5. The link in a fresh context (the streamer).
	const ctx2 = await browser.newContext({ ...P.ctx });
	const sentB = recorder(ctx2);
	const page2 = await ctx2.newPage();
	let dialogs2 = 0;
	page2.on('dialog', d => { dialogs2++; d.dismiss(); });
	page2.on('pageerror', e => errors.push(e.message));
	await page2.goto(sh.link);
	const shown = await until(async () => (await ds(page2)).status === 'verified', 15000);
	check(`${tag} the link opens: main.go verified`, shown, JSON.stringify(await ds(page2)));
	const banner = await page2.locator('.cs-cbanner').textContent();
	check(`${tag} banner: "Comments by <name> (name not verified) · written by a viewer"`, banner === `Comments by ${XSS_NAME} (name not verified) · written by a viewer`, banner);
	const n2 = page2.locator('.cs-pane .cs-note');
	check(`${tag} the comment is in place under line 11`, (await n2.count()) === 1 && (await n2.locator('.cs-note-text').textContent()) === XSS_TEXT &&
		(await page2.locator('.cs-pane .cm-line.cs-cmt-line').allTextContents()).join('\n').includes('greet.Hello'));
	check(`${tag} "verified" status says so, with the snapshot's own title`, (await page2.locator('.cs-cstatus').textContent()).includes('Verified') &&
		(await page2.locator('.cs-cstatus').textContent()).includes('from the shared code'));
	if (P.name === 'desktop-chromium' || P.name === 'iphone-13' || P.name === 'pixel-7') {
		await shot(page2, `${P.name}-link`);
	}
	await page2.click('.cs-cnav button[aria-label="Next comment"]');
	const second = await until(async () => (await ds(page2)).file === 'internal/greet/greet.go' && (await ds(page2)).status === 'verified', 10000);
	check(`${tag} Next jumps to the comment in the other file (verified)`, second && (await page2.locator('.cs-pane .cs-note-text').textContent()) === PLAIN_TEXT);
	const i1 = await inert(page);
	const i2 = await inert(page2);
	check(`${tag} hostile text and name render inert (no element, no script ran, no dialog)`,
		i1.pwned === undefined && i2.pwned === undefined && i1.bad === 0 && i2.bad === 0 && dialogs === 0 && dialogs2 === 0, JSON.stringify({ i1, i2, dialogs, dialogs2 }));

	// 6. Nothing sent carries the payload, a comment or the name.
	const payload = sh.link.split('#c=')[1];
	const secrets = { payload: payload.slice(0, 60), comment: 'window.__pwned=1', comment2: PLAIN_TEXT.slice(0, 30), name: 'Mallory' };
	const hits = [...leaks(sentA, secrets), ...leaks(sentB, secrets), ...leaks(proxied.map(p => `${p.url}\n${p.headers}\n${p.body}`), secrets)];
	check(`${tag} no request or WebSocket frame carries the payload, a comment or the name`, hits.length === 0, `${sentA.length + sentB.length} requests/frames checked; ${hits.join('; ')}`);
	check(`${tag} no page errors`, errors.length === 0, errors.join(' | '));
	await ctx2.close();
	await ctx.close();
	await browser.close();
}

// ---- one-off checks: gone, tampered, changed, pruned, budget, hostile links, Discord base ----------------
async function extras(P) {
	const tag = `[${P.name} extras]`;
	const browser = await P.type.launch();
	const fresh = async () => {
		const c = await browser.newContext({ ...P.ctx });
		return { c, p: await c.newPage() };
	};
	const makeLink = async (link, file, from, to, text) => {
		const { c, p } = await fresh();
		await p.goto(link);
		await until(async () => (await ds(p)).tabs !== undefined && Number((await ds(p)).tabs) >= 0, 15000);
		await openFile(p, P.phone, file);
		await selectLines(p, P, c, file, from, to);
		await until(async () => !(await p.locator('.cs-selbar').isHidden()), 5000);
		await comment(p, text);
		const sh = await share(p, 'tester');
		await c.close();
		return sh.link;
	};

	// A throwaway session, deleted when its stream ends: the excerpts are shown.
	{
		const tw = await api('POST', '/sessions', { title: 'throwaway', throwaway: true });
		await push(tw.id, files());
		const link = await makeLink(`${BASE}#live=${tw.id}`, 'cmd/hello/main.go', 9, 11, 'gone soon');
		await api('POST', `/sessions/${tw.id}/end`);
		const { c, p } = await fresh();
		await p.goto(link);
		const gone = await until(async () => (await ds(p)).status === 'gone', 15000);
		const ex = await p.locator('.cs-cexcerpt').textContent().catch(() => '');
		check(`${tag} throwaway deleted → "no longer available" + the excerpts`, gone && ex.includes('greet.Hello') &&
			(await p.locator('.cs-note-text').textContent()) === 'gone soon' && (await p.locator('.cm-content').count()) === 0, ex);
		check(`${tag} the excerpt keeps its line numbers`, (await p.locator('.cs-cx-num').first().textContent()) === '9');
		check(`${tag} the excerpt is labelled as not verified`, (await p.locator('.cs-cexcerpt-label').first().textContent()).includes('not verified') &&
			(await p.locator('.cs-cstatus').textContent()).includes('could not be checked'));
		await shot(p, `${P.name}-gone`);
		await c.close();
	}

	// A frozen snapshot, then a proxy that changes the blob: a warning, nothing unverified shown.
	{
		const s = await api('POST', '/sessions', { title: 'frozen' });
		await push(s.id, files());
		const end = await api('POST', `/sessions/${s.id}/end`);
		const link = await makeLink(`${BASE}#s=${end.final}`, 'cmd/hello/main.go', 3, 7, 'imports');
		check(`${tag} a link from a snapshot names it`, link.includes('#c='));
		const { c, p } = await fresh();
		await p.goto(link);
		check(`${tag} snapshot link: verified`, await until(async () => (await ds(p)).status === 'verified', 15000));
		await c.close();
		// The same link with a title of the writer's choosing: "verified" still shows the snapshot's
		// own title, and says what the link calls it.
		{
			const set = await decodePayload(payloadOf(link));
			set.title = 'the streamer’s real project';
			const spoof = `${link.split('#')[0]}#c=${await encodePayload(set)}`;
			const v = await fresh();
			await v.p.goto(spoof);
			const ok = await until(async () => (await ds(v.p)).status === 'verified', 15000);
			const st = await v.p.locator('.cs-cstatus').textContent();
			check(`${tag} a link that renames the snapshot: verified shows the real title and the link's as the viewer's`,
				ok && st.includes('“frozen”') && st.includes('The link names it “the streamer’s real project”'), st);
			await v.c.close();
		}
		tamperBlob = sha(Buffer.from(MAIN));
		const t = await fresh();
		await t.p.goto(link);
		const tampered = await until(async () => (await ds(t.p)).status === 'tampered', 15000);
		const st = await t.p.locator('.cs-cstatus').textContent();
		check(`${tag} tampered blob → warning, the file is not shown, the excerpts are`, tampered && st.includes('does not match') &&
			(await t.p.locator('.cm-content').count()) === 0 && (await t.p.locator('.cs-cexcerpt').textContent()).includes('import ('), st);
		check(`${tag} the tampered file is never marked verified`, !(await t.p.locator('.cs-cchip-verified').count()));
		await shot(t.p, `${P.name}-tampered`);
		tamperBlob = '';
		await t.c.close();
	}

	// A live session: the file changes after the comment (and the old manifests are pruned).
	{
		const s = await api('POST', '/sessions', { title: 'changing' });
		await push(s.id, files());
		const link = await makeLink(`${BASE}#live=${s.id}`, 'cmd/hello/main.go', 9, 11, 'on the old version');
		const link2 = await makeLink(`${BASE}#live=${s.id}`, 'internal/greet/greet.go', 3, 3, 'greet stays the same');
		for (let i = 0; i < 4; i++) {
			await push(s.id, { ...files(), 'cmd/hello/main.go': MAIN + `// edit ${i}\n` });
		}
		const { c, p } = await fresh();
		await p.goto(link);
		const changed = await until(async () => (await ds(p)).status === 'changed', 15000);
		check(`${tag} the file changed since → says so, shows the excerpts`, changed && (await p.locator('.cs-cstatus').textContent()).includes('changed'));
		await p.goto('about:blank');
		await p.goto(link2);
		check(`${tag} its manifest was pruned, the file did not change → verified through the current manifest`,
			await until(async () => (await ds(p)).status === 'verified', 15000));
		await c.close();
	}

	// Two comments on one file with a save by the streamer in between: the link takes the newest
	// version, says the older comment is left out, and keeps it as a draft after Copy.
	{
		const s = await api('POST', '/sessions', { title: 'two versions' });
		await push(s.id, files());
		const { c, p } = await fresh();
		await p.goto(`${BASE}#live=${s.id}`);
		await until(async () => (await ds(p)).tabs !== undefined, 15000);
		await openFile(p, P.phone, 'cmd/hello/main.go');
		await selectLines(p, P, c, 'cmd/hello/main.go', 9, 9);
		await until(async () => !(await p.locator('.cs-selbar').isHidden()), 5000);
		await comment(p, 'on version one');
		await push(s.id, { ...files(), 'cmd/hello/main.go': MAIN + '// saved again\n' });
		await until(async () => (await pane(p, 'cmd/hello/main.go').locator('.cs-note').count()) === 0, 15000); // the draft is on the old version
		await selectLines(p, P, c, 'cmd/hello/main.go', 10, 10);
		await until(async () => !(await p.locator('.cs-selbar').isHidden()), 5000);
		await comment(p, 'on version two');
		const sh = await share(p, 'tester');
		const older = await p.locator('.cs-budget').getAttribute('data-older');
		const set = sh.fits ? await decodePayload(payloadOf(sh.link)) : undefined;
		check(`${tag} two versions of one file: a link with the newest, the older comment named as left out`,
			sh.fits && older === '1' && set.files.length === 1 && set.files[0].comments[0].text === 'on version two' &&
			(await p.locator('.cs-budget').textContent()).includes('older version'), JSON.stringify({ older, set, budget: await p.locator('.cs-budget').textContent() }));
		await c.close();
	}

	// The length budget: too many long comments → told what to do, no link.
	{
		const s = await api('POST', '/sessions', { title: 'budget' });
		await push(s.id, files());
		const end = await api('POST', `/sessions/${s.id}/end`);
		const { c, p } = await fresh();
		await p.goto(`${BASE}#s=${end.final}`);
		await until(async () => (await ds(p)).source === 'frozen', 15000);
		const rnd = crypto.randomBytes(3000).toString('base64');
		await p.evaluate(({ id, sha256, rnd }) => {
			const comments = Array.from({ length: 12 }, (_, i) => ({ id: `x${i}`, line: 1 + i, end: 1 + i, time: 1765810800 + i, text: rnd.slice(i * 200, i * 200 + 200), lines: ['package main'] }));
			localStorage.setItem(`codeshow.comments.v1:s:${id}`, JSON.stringify({ v: 1, title: 'budget', updated: Date.now(), files: [{ path: 'cmd/hello/main.go', sha256, comments }] }));
		}, { id: end.final, sha256: sha(Buffer.from(MAIN)), rnd });
		await p.reload();
		await until(async () => (await ds(p)).comments === '12', 15000);
		const sh = await share(p);
		const msg = await p.locator('.cs-budget').textContent();
		check(`${tag} over 1,800 characters → "Too long … delete some comments", no link to copy`, !sh.fits && sh.excerpts === 'none' && msg.includes('Too long') &&
			msg.includes('Delete some comments') && await p.locator('.cs-share .cs-primary').isDisabled() && sh.link === '', `${sh.length}: ${msg}`);
		await shot(p, `${P.name}-too-long`);
		// Deleting comments brings it under.
		for (let i = 0; i < 6; i++) {
			await p.locator('.cs-share-item .cs-icon-btn').first().click();
		}
		const ok = await until(async () => (await p.locator('.cs-budget').getAttribute('data-fits')) === 'true', 5000);
		check(`${tag} deleting comments brings the link under the budget`, ok, await p.locator('.cs-budget').textContent());
		await c.close();
	}

	// Hostile links: refused with a page that says why; nothing is fetched but the viewer itself.
	{
		const fx = JSON.parse(fs.readFileSync(path.join(REPO, 'internal/comments/testdata/fixtures.json'), 'utf8'));
		for (const h of fx.hostile.filter(x => ['characters a link cannot have', 'zip bomb (1 MiB of zeros)', 'name with a right-to-left override', 'unknown format version', 'payload over the character cap'].includes(x.name))) {
			const { c, p } = await fresh();
			const sent = recorder(c);
			await p.goto(`${BASE}#c=${h.link}`);
			const shown = await until(async () => (await ds(p)).comments === 'error', 10000);
			const text = await p.locator('.cs-message').textContent();
			const fetched = sent.filter(s => /\/(snapshots|live)\//.test(s.split('\n')[0]));
			check(`${tag} hostile link "${h.name}" → an error page, no snapshot or session fetched`, shown && text.includes('cannot be opened') && fetched.length === 0, text.slice(0, 120));
			await c.close();
		}
		// A markup-laden valid link (from the shared fixtures) renders inert.
		const mk = fx.valid.find(v => v.name === 'markup stays text');
		const { c, p } = await fresh();
		await p.goto(`${BASE}#c=${mk.link_ts}`);
		await until(async () => (await ds(p)).status && (await ds(p)).status !== 'loading', 15000);
		const i = await inert(p);
		check(`${tag} the markup fixture (name, title, path, text, excerpt) renders as text`, i.pwned === undefined && i.bad === 0 &&
			(await p.locator('.cs-cbanner').textContent()).includes('<img src=x onerror=alert(1)>') && (await p.locator('.cs-title').textContent()) === '<b>title</b>');
		await c.close();
	}
	await browser.close();
}

let exit = 1;
try {
	for (const P of PROJECTS) {
		if (only.length && !only.includes(P.name) && !only.includes(`${P.name}-extras`)) {
			continue;
		}
		if (!only.length || only.includes(P.name)) {
			try { await runProject(P); } catch (err) { check(`[${P.name}] ran to completion`, false, err.stack || err); }
		}
		if ((!only.length && (P.name === 'desktop-chromium' || P.name === 'iphone-13')) || only.includes(`${P.name}-extras`)) {
			try { await extras(P); } catch (err) { check(`[${P.name} extras] ran to completion`, false, err.stack || err); }
		}
	}
	const failed = results.filter(r => !r.ok);
	const resultsFile = only.length ? path.join(os.tmpdir(), 'codeshow-comments-results.partial.json') : path.join(SCREENS, 'comments-results.json');
	fs.writeFileSync(resultsFile, JSON.stringify({ date: new Date().toISOString(), passed: results.length - failed.length, failed: failed.length, results, measures, screenshots: shots }, null, 1) + '\n');
	console.log(`results: ${resultsFile}\n\n${results.length - failed.length}/${results.length} passed`);
	console.log(JSON.stringify(measures));
	exit = failed.length ? 1 : 0;
} finally {
	proxy.close();
	cleanup();
	fs.rmSync(tmp, { recursive: true, force: true });
}
process.exit(exit);
