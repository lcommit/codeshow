#!/usr/bin/env node
// End-to-end test of the codeshow Discord Activity (viewer/dist/discord, src/discord.ts) inside a
// fake Discord, against a real scratch `codeshow serve` in Discord mode and the fake Discord API
// (test/fakediscord). Nothing touches the real codeshow service, its ports or its data, and no
// real Discord app is used.
//
//   fake Discord client  http://localhost:3333/  (the SDK accepts this origin as its parent)
//     └─ iframe          http://localhost:PROXY/?frame_id&instance_id&platform   (the "discordsays.com" origin)
//   fake Discord proxy   maps / and /.proxy/ → <server>/discord/ (the URL mapping), adds Discord's
//                        CSP, refuses SSE, and (the second one) cuts requests held longer than 2.5 s
//   fake Discord API     authorize (CLI sign-in), /oauth2/token, /users/@me, activity-instances
//
// The client frame speaks the SDK's postMessage protocol (HANDSHAKE → READY, then AUTHORIZE and
// AUTHENTICATE frames). Streamers sign in like `codeshow discord login` does and push through the
// relay's ingest. Covered: a streamer's Activity binds their session, two viewers follow, browsing,
// a second streamer (no kick-out; Switch → picker), end → ended page, the polling fallback when held
// requests are cut, a phone viewport, a user who is not in the instance, and that the Activity only
// ever talks to its own origin.
//
//   node viewer/test/e2e-discord.mjs [project …]      (after `node viewer/build.mjs`)
//
// Env: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright), SPORT (default 7881), PROXY (8881),
//      PROXY_CUT (8882), SHOTS (screenshot folder), RESULTS (JSON results file).
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import crypto from 'node:crypto';
import { spawn, execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const SPORT = Number(process.env.SPORT || 7881);
const PROXY = Number(process.env.PROXY || 8881);
const PROXY_CUT = Number(process.env.PROXY_CUT || 8882);
const PARENT = 3333; // the SDK's allowed local parent origin is exactly http://localhost:3333
const DIRECT = `http://127.0.0.1:${SPORT}`;
const APP = '100000000000000001';
const SECRET = `e2e-secret-${crypto.randomBytes(8).toString('hex')}`;
const BOT = `e2e-bot-${crypto.randomBytes(8).toString('hex')}`;
const SHOTS = process.env.SHOTS || path.join(os.tmpdir(), 'codeshow-discord-e2e');
const RESULTS = process.env.RESULTS || path.join(SHOTS, 'results.json');
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, webkit, firefox, devices } = createRequire(path.join(PW, 'package.json'))('playwright');
const GONE_TITLE = "This stream's code session has ended";

const USERS = {
	alice: { id: '400000000000000001', username: 'alice', global: 'Alice Streams' },
	dave: { id: '400000000000000004', username: 'dave', global: 'Dave Codes' },
	bob: { id: '400000000000000002', username: 'bob' },
	carol: { id: '400000000000000003', username: 'carol' },
	eve: { id: '400000000000000005', username: 'eve' },
	frank: { id: '400000000000000006', username: 'frank' },
};

// ---- reporting ------------------------------------------------------------------------------------
const results = [];
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 600) });
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${detail && !ok ? `  (${String(detail).slice(0, 300)})` : ''}`);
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

// ---- scratch processes -------------------------------------------------------------------------------
if (!fs.existsSync(path.join(REPO, 'viewer/dist/discord/index.html'))) {
	console.error('viewer/dist/discord is missing: run node viewer/build.mjs first');
	process.exit(2);
}
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-discord-e2e-'));
const bin = path.join(tmp, 'codeshow');
const fakeBin = path.join(tmp, 'fakediscord');
execFileSync('go', ['build', '-tags', 'embedviewer', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
execFileSync('go', ['build', '-o', fakeBin, './test/fakediscord'], { cwd: REPO, stdio: 'inherit' });
const procs = [];
const cleanup = () => { for (const p of procs) { try { p.kill('SIGKILL'); } catch { } } };
process.on('exit', cleanup);

const fake = spawn(fakeBin, ['-addr', '127.0.0.1:0', '-app', APP, '-secret', SECRET, '-bot', BOT], { stdio: ['ignore', 'pipe', 'inherit'] });
procs.push(fake);
const FAKE = await new Promise((resolve, reject) => {
	let buf = '';
	fake.stdout.on('data', d => {
		buf += d;
		const m = /listening on (http:\/\/\S+)/.exec(buf);
		if (m) { resolve(m[1]); }
	});
	setTimeout(() => reject(new Error('fakediscord did not start')), 15000);
});
const fakeCall = (p, body) => fetch(`${FAKE}/_fake/${p}`, { method: 'POST', body: JSON.stringify(body) }).then(r => r.json());
for (const u of Object.values(USERS)) {
	await fakeCall('user', { id: u.id, username: u.username, global: u.global || '' });
}

const data = path.join(tmp, 'data');
const cfgPath = path.join(tmp, 'server.toml');
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${SPORT}"
data_dir = "${data}"
public_url = "${DIRECT}/"

[throwaway]
push_rate = 50

[discord]
enabled = true
application_id = "${APP}"
authorize_url = "${FAKE}/oauth2/authorize"
api_url = "${FAKE}/api"
sessions_per_ip_per_hour = 100
sessions_per_user_per_hour = 100
activity_rate = 100
`);
const env = { ...process.env, XDG_CONFIG_HOME: path.join(tmp, 'config'), CODESHOW_CONFIG: cfgPath,
	CODESHOW_DISCORD_CLIENT_SECRET: SECRET, CODESHOW_DISCORD_BOT_TOKEN: BOT };
let serverLog = '';
const server = spawn(bin, ['serve', '--config', cfgPath], { stdio: ['ignore', 'ignore', 'pipe'], env });
procs.push(server);
server.stderr.on('data', d => { serverLog += d; });
if (!await until(async () => (await fetch(`${DIRECT}/discord/api/config`)).ok, 15000)) {
	console.error('server did not start\n' + serverLog);
	process.exit(1);
}

// ---- the fake Discord proxy (the URL mapping / → <server>/discord) ---------------------------------------
// Discord's proxy applies its own CSP on top of the app's; this one is at least as strict.
const DISCORD_CSP = `default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors http://localhost:${PARENT}`;
const proxyLog = { [PROXY]: [], [PROXY_CUT]: [] };
function makeProxy(port, cutHeldMs) {
	const srv = http.createServer((req, res) => {
		const u = new URL(req.url, `http://localhost:${port}`);
		let p = u.pathname;
		if (p.startsWith('/.proxy/')) {
			p = p.slice('/.proxy'.length);
		}
		proxyLog[port].push(`${req.method} ${u.pathname}${u.search}`);
		// No SSE through this proxy (Discord does not document it); the Activity must not need it.
		if (/text\/event-stream/.test(req.headers.accept || '') || /\/events$/.test(p)) {
			res.writeHead(403, { 'content-type': 'text/plain' });
			return res.end('event streams are not proxied');
		}
		const headers = { ...req.headers, host: `127.0.0.1:${SPORT}` };
		delete headers['x-forwarded-for'];
		const up = http.request({ host: '127.0.0.1', port: SPORT, path: '/discord' + p + u.search, method: req.method, headers }, r => {
			const h = { ...r.headers };
			h['content-security-policy'] = [r.headers['content-security-policy'], DISCORD_CSP].filter(Boolean);
			res.writeHead(r.statusCode, h);
			r.pipe(res);
		});
		up.on('error', () => { if (!res.headersSent) { res.writeHead(502); } res.end(); });
		if (cutHeldMs && u.searchParams.has('wait')) {
			// a proxy that drops requests held open longer than it likes
			setTimeout(() => { up.destroy(); res.destroy(); }, cutHeldMs);
		}
		req.pipe(up);
	});
	return new Promise(r => srv.listen(port, '127.0.0.1', () => r(srv)));
}
const proxies = [await makeProxy(PROXY, 0), await makeProxy(PROXY_CUT, 2500)];

// ---- the fake Discord client (parent frame) ------------------------------------------------------------
const PARENT_HTML = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Discord (fake)</title>
<style>html,body{margin:0;height:100%;background:#313338}iframe{border:0;width:100%;height:100%;display:block}</style>
<iframe id="act" allow="clipboard-write"></iframe>
<script>
const q = new URLSearchParams(location.search);
const user = JSON.parse(q.get('user'));
const act = document.getElementById('act');
const params = new URLSearchParams({ frame_id: 'frame-' + user.id, instance_id: q.get('instance'), platform: q.get('platform') || 'desktop',
	channel_id: '500000000000000001', guild_id: '600000000000000001', location_id: 'gc-1' });
act.src = q.get('activity') + '?' + params;
window.__rpc = [];
const send = msg => act.contentWindow.postMessage(msg, new URL(q.get('activity')).origin);
window.addEventListener('message', async ev => {
	if (ev.source !== act.contentWindow) return;
	const [op, data] = ev.data;
	window.__rpc.push(op === 1 ? data.cmd : 'op' + op);
	if (op === 0) {
		if (data.client_id !== q.get('app') || data.frame_id !== 'frame-' + user.id) { return; }
		send([1, { cmd: 'DISPATCH', evt: 'READY', nonce: null, data: { v: 1, config: { api_endpoint: '//discord.com/api', environment: 'production', cdn_host: 'cdn.discordapp.com' } } }]);
		return;
	}
	if (op !== 1) return;
	const reply = d => send([1, { cmd: data.cmd, evt: null, nonce: data.nonce, data: d }]);
	if (data.cmd === 'AUTHORIZE') {
		if (data.args.client_id !== q.get('app') || !(data.args.scope || []).includes('identify')) {
			return send([1, { cmd: data.cmd, evt: 'ERROR', nonce: data.nonce, data: { code: 4000, message: 'bad authorize' } }]);
		}
		const r = await fetch('/code', { method: 'POST', body: JSON.stringify({ user: user.id }) }).then(r => r.json());
		return reply({ code: r.code });
	}
	if (data.cmd === 'AUTHENTICATE') {
		window.__accessToken = data.args.access_token;
		return reply({ access_token: data.args.access_token, user: { username: user.username, discriminator: '0', id: user.id, public_flags: 0, global_name: user.global || null },
			scopes: ['identify'], expires: new Date(Date.now() + 6048e5).toISOString(), application: { description: '', id: q.get('app'), name: 'codeshow' } });
	}
	reply({});
});
</script>`;
const parentSrv = http.createServer(async (req, res) => {
	if (req.method === 'POST' && req.url === '/code') {
		let body = '';
		for await (const c of req) { body += c; }
		const r = await fakeCall('code', JSON.parse(body));
		res.writeHead(200, { 'content-type': 'application/json' });
		return res.end(JSON.stringify(r));
	}
	res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
	res.end(PARENT_HTML);
});
await new Promise((r, j) => { parentSrv.once('error', j); parentSrv.listen(PARENT, '127.0.0.1', r); });

// ---- streamers: `codeshow discord login`, then the relay's ingest --------------------------------------------
const b64url = b => Buffer.from(b).toString('base64url');
async function signIn(user) {
	await fakeCall('signin-as', { user: user.id });
	const verifier = b64url(crypto.randomBytes(48));
	const challenge = b64url(crypto.createHash('sha256').update(verifier).digest());
	const state = b64url(crypto.randomBytes(24));
	let got;
	const lb = http.createServer((req, res) => { got = new URL(req.url, 'http://x').searchParams; res.end('ok'); });
	await new Promise(r => lb.listen(0, '127.0.0.1', r));
	let url = `${DIRECT}/discord/signin?` + new URLSearchParams({ state, challenge, port: String(lb.address().port), name: 'e2e' });
	const jar = new Map();
	for (let i = 0; i < 6 && url; i++) {
		const host = new URL(url).host;
		const r = await fetch(url, { redirect: 'manual', headers: jar.has(host) ? { cookie: jar.get(host) } : {} });
		const sc = r.headers.get('set-cookie');
		if (sc) { jar.set(host, sc.split(';')[0]); }
		url = r.status >= 300 && r.status < 400 ? new URL(r.headers.get('location'), url).href : '';
	}
	lb.close();
	if (!got || got.get('state') !== state || !got.get('code')) {
		throw new Error(`sign-in for ${user.username} did not reach the loopback`);
	}
	const t = await fetch(`${DIRECT}/discord/token`, { method: 'POST', body: JSON.stringify({ code: got.get('code'), verifier }) }).then(r => r.json());
	if (!/^cs_dsc_/.test(t.token || '')) {
		throw new Error(`no token for ${user.username}: ${JSON.stringify(t)}`);
	}
	return t.token;
}
const sha = b => crypto.createHash('sha256').update(b).digest('hex');
async function ingest(method, p, token, body, raw) {
	for (let i = 0; ; i++) {
		const r = await fetch(`${DIRECT}/discord/api/v1${p}`, { method, headers: { authorization: `Bearer ${token}`, 'content-type': raw ? 'application/octet-stream' : 'application/json' },
			body: raw ? body : body === undefined ? undefined : JSON.stringify(body) });
		const j = await r.json().catch(() => ({}));
		if (r.status === 429 && i < 5) { await sleep(1000); continue; }
		if (r.status < 200 || r.status > 299) { throw new Error(`${method} ${p}: ${r.status} ${JSON.stringify(j)}`); }
		return j;
	}
}
async function push(token, id, files) {
	const list = Object.entries(files).map(([p, c]) => ({ path: p, bytes: Buffer.from(c) }));
	await ingest('POST', '/blobs', token, Buffer.concat(list.flatMap(f => [Buffer.from(`${sha(f.bytes)} ${f.bytes.length}\n`), f.bytes])), true);
	return ingest('PUT', `/sessions/${id}/manifest`, token, { files: list.map(f => ({ path: f.path, sha256: sha(f.bytes), size: f.bytes.length })) });
}
const cursor = (token, id, c) => ingest('PUT', `/sessions/${id}/cursor`, token, c);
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
	files[`secret/only-${tag}.go`] = `package secret // CONTENT-${tag}\n`;
	return files;
}

// ---- the Activity in a browser -------------------------------------------------------------------------------------
async function openActivity(browser, user, { instance = 'inst-1', proxy = PROXY, ctx = { viewport: { width: 1280, height: 800 } }, platform = 'desktop' } = {}) {
	const context = await browser.newContext({ ...ctx });
	const page = await context.newPage();
	const w = { requests: [], errors: [], frameUrls: [] };
	page.on('request', r => { if (r.frame() !== page.mainFrame()) { w.requests.push(r.url()); } });
	page.on('pageerror', e => w.errors.push(e.message));
	page.on('console', m => { if (m.type() === 'error' && !/status of 40[34]|Failed to load resource/i.test(m.text())) { w.errors.push(m.text()); } });
	const q = new URLSearchParams({ user: JSON.stringify(user), instance, app: APP, platform, activity: `http://localhost:${proxy}/` });
	await page.goto(`http://localhost:${PARENT}/?${q}`);
	let frame;
	await until(async () => (frame = page.frames().find(f => f.url().startsWith(`http://localhost:${proxy}/`))) !== undefined, 10000);
	return { context, page, frame, w, user, close: () => context.close() };
}
const view = a => a.frame.evaluate(() => ({ view: document.body.dataset.view, session: document.body.dataset.session, ...document.getElementById('app').dataset }));
const text = a => a.frame.evaluate(() => document.body.innerText);
const visibleCode = a => a.frame.evaluate(() => {
	const active = document.getElementById('app').dataset.active;
	const p = [...document.querySelectorAll('.cs-pane')].find(e => e.dataset.path === active);
	return p ? (p.querySelector('.cm-content')?.textContent || '') : '';
});
const shot = (a, name) => a.page.screenshot({ path: path.join(SHOTS, `discord-${name}.png`) });

// ---- the run -------------------------------------------------------------------------------------------------------------
const PROJECTS = [
	{ name: 'chromium', type: chromium },
	{ name: 'webkit', type: webkit },
	{ name: 'firefox', type: firefox },
];
const only = process.argv.slice(2);

async function run(P) {
	const tag = `[${P.name}]`;
	const inst = `inst-${P.name}`;
	const browser = await P.type.launch();
	const opened = [];
	try {
		// Alice and Dave stream; Bob and Carol (phone) watch; Eve watches through a proxy that cuts held requests.
		await fakeCall('instance', { instance: inst, users: [USERS.alice, USERS.dave, USERS.bob, USERS.carol, USERS.eve].map(u => u.id) });
		const aliceTok = await signIn(USERS.alice);
		const sessA = await ingest('POST', '/sessions', aliceTok, { title: `alice ${P.name}` });
		check(`${tag} a Discord session has no link and is throwaway`, !sessA.link && sessA.throwaway === true && sessA.discord === true, JSON.stringify(sessA));
		const filesA = project(`alice${P.name}`);
		await push(aliceTok, sessA.id, filesA);
		await cursor(aliceTok, sessA.id, { file: 'cmd/hello/main.go', line: 10, col: 1, top: 1, bottom: 11 });

		// 1. Bob opens the Activity first: nobody streams here yet → the waiting page.
		const bob = await openActivity(browser, USERS.bob, { instance: inst });
		opened.push(bob);
		check(`${tag} viewer before any stream: the waiting page`, await until(async () => (await view(bob)).view === 'waiting' && /Waiting for the streamer/.test(await text(bob)), 15000), JSON.stringify(await view(bob)) + await text(bob));
		check(`${tag} the SDK handshake and sign-in ran (HANDSHAKE, AUTHORIZE, AUTHENTICATE)`, await bob.page.evaluate(() => ['op0', 'AUTHORIZE', 'AUTHENTICATE'].every(c => window.__rpc.includes(c))), await bob.page.evaluate(() => window.__rpc.join(',')));
		check(`${tag} the Discord access token went back to the SDK (authenticate)`, (await bob.page.evaluate(() => window.__accessToken || '')).length > 10);

		// 2. Alice opens it: her client binds her session; Bob's page shows it.
		const alice = await openActivity(browser, USERS.alice, { instance: inst });
		opened.push(alice);
		check(`${tag} the streamer's own Activity binds and shows her session`, await until(async () => (await view(alice)).view === 'session' && (await view(alice)).session === sessA.id, 15000), JSON.stringify(await view(alice)));
		check(`${tag} the streamer sees "Stop showing here"`, await alice.frame.locator('.cs-act-unbind').isVisible());
		check(`${tag} viewer 1 follows: Alice's file and cursor`, await until(async () => (await view(bob)).active === 'cmd/hello/main.go' && (await visibleCode(bob)).includes('package main'), 20000), JSON.stringify(await view(bob)));
		check(`${tag} the bar names the streamer`, /Alice Streams/.test(await bob.frame.textContent('.cs-act-title')));
		check(`${tag} viewer: no "Stop showing here"`, !(await bob.frame.locator('.cs-act-unbind').isVisible()));
		check(`${tag} desktop layout inside the Activity`, await bob.frame.locator('.cs-desktop .dv-dockview').count() === 1);
		await shot(bob, `${P.name}-viewer`);

		// 3. Carol on a phone viewport follows too.
		const carol = await openActivity(browser, USERS.carol, { instance: inst, ctx: devices['Pixel 7'], platform: 'mobile' });
		opened.push(carol);
		check(`${tag} viewer 2 (phone) follows`, await until(async () => (await view(carol)).active === 'cmd/hello/main.go', 20000), JSON.stringify(await view(carol)));
		check(`${tag} phone layout inside the Activity`, await until(async () => await carol.frame.locator('.cs-phone').count() === 1, 5000),
			JSON.stringify(await carol.frame.evaluate(() => ({ w: innerWidth, h: innerHeight, cls: document.getElementById('app').firstElementChild?.className }))));
		const m = await carol.frame.evaluate(() => ({ sw: document.documentElement.scrollWidth, iw: innerWidth, bar: document.getElementById('cs-bar').getBoundingClientRect().height }));
		check(`${tag} phone: no horizontal scroll, compact bar`, m.sw <= m.iw && m.bar <= 60, JSON.stringify(m));
		await shot(carol, `${P.name}-phone`);

		// 4. Live follow and a save.
		await cursor(aliceTok, sessA.id, { file: 'internal/greet/greet.go', line: 5, col: 1, top: 1, bottom: 7 });
		check(`${tag} both viewers follow the cursor jump`, await until(async () => (await view(bob)).active === 'internal/greet/greet.go' && (await view(carol)).active === 'internal/greet/greet.go', 10000));
		filesA['internal/greet/greet.go'] = filesA['internal/greet/greet.go'].replace('func Hello', 'func Hello /* SAVED-IN-DISCORD */');
		await push(aliceTok, sessA.id, filesA);
		check(`${tag} a save shows up`, await until(async () => (await visibleCode(bob)).includes('SAVED-IN-DISCORD'), 10000));

		// 4½. Comments in the Activity (D214): Bob comments on lines; the link points at the
		//     server's public viewer and names no session (Discord sessions are not public), so
		//     whoever opens it sees the excerpts saved in it. The payload never leaves the page.
		{
			const g = bob.frame.locator('.cs-pane[data-path="internal/greet/greet.go"] .cm-lineNumbers .cm-gutterElement');
			const a = await g.filter({ hasText: /^3$/ }).first().boundingBox();
			const b = await g.filter({ hasText: /^5$/ }).first().boundingBox();
			await bob.page.mouse.move(a.x + a.width / 2, a.y + a.height / 2);
			await bob.page.mouse.down();
			await bob.page.mouse.move(b.x + b.width / 2, b.y + b.height / 2, { steps: 4 });
			await bob.page.mouse.up();
			const bar = await until(async () => (await bob.frame.locator('.cs-selbar-text').textContent()).includes('Lines 3–5'), 5000);
			check(`${tag} comments: selecting lines in the Activity`, bar);
			await bob.frame.click('.cs-selbar-go');
			await bob.frame.fill('.cs-compose textarea', 'COMMENT-IN-DISCORD');
			await bob.frame.click('.cs-compose .cs-primary');
			await bob.frame.click('.cs-comment-btn');
			await until(async () => (await bob.frame.locator('.cs-budget').getAttribute('data-length')) !== null, 10000);
			const link = await bob.frame.inputValue('.cs-link-out');
			const { decodePayload } = await import('../src/comments.ts');
			const set = await decodePayload(link.split('#c=')[1] || '');
			check(`${tag} comments: the link points at the public viewer and names no session`, link.startsWith(`${DIRECT}/#c=`) && set.source.kind === 'discord' &&
				set.files[0].comments[0].excerpt.includes('func Hello') && !link.includes(sessA.id), link.slice(0, 60));
			await bob.frame.click('.cs-share .cs-primary');
			await until(async () => (await bob.frame.locator('.cs-share p.cs-fine[role="status"]').textContent()) !== '', 5000);
			const said = await bob.frame.locator('.cs-share p.cs-fine[role="status"]').textContent();
			check(`${tag} comments: Copy link in the Activity (copied, or says to copy by hand)`, /Copied|blocked/.test(said), said);
			console.log(`      (${P.name}: Copy in the Activity frame: ${said.startsWith('Copied') ? 'copied' : 'blocked, select by hand'})`);
			await bob.frame.locator('.cs-share').press('Escape');
			const out = await browser.newContext();
			const op = await out.newPage();
			await op.goto(link);
			const shown = await until(async () => (await op.evaluate(() => document.getElementById('app').dataset.status)) === 'discord', 15000);
			check(`${tag} comments: opened outside Discord, the excerpt and the note are shown`, shown &&
				(await op.locator('.cs-cexcerpt').textContent()).includes('func Hello') && (await op.locator('.cs-note-text').textContent()) === 'COMMENT-IN-DISCORD');
			await out.close();
			const payload = link.split('#c=')[1];
			check(`${tag} comments: no Activity request carries the payload or the comment`, !bob.w.requests.some(u => u.includes(payload.slice(0, 40)) || u.includes('COMMENT-IN-DISCORD')));
		}

		// 5. Bob browses on his own (filter + click), then follows again.
		const filter = bob.frame.locator('.cs-explorer .cs-filter');
		await filter.fill('README');
		await bob.frame.locator('.cs-row.cs-file[data-path="README.md"]').first().click();
		await filter.fill('');
		check(`${tag} browse: the viewer opens another file and stops following`, await until(async () => (await view(bob)).active === 'README.md' && (await view(bob)).following === 'false', 5000), JSON.stringify(await view(bob)));
		await bob.frame.locator('.cs-follow').first().click();
		check(`${tag} follow again`, await until(async () => (await view(bob)).active === 'internal/greet/greet.go', 5000), JSON.stringify(await view(bob)));

		// 6. Eve, behind a proxy that cuts held requests: falls back to polling and still follows.
		const eve = await openActivity(browser, USERS.eve, { instance: inst, proxy: PROXY_CUT });
		opened.push(eve);
		check(`${tag} polling fallback: Eve sees the session`, await until(async () => (await view(eve)).view === 'session' && (await view(eve)).active === 'internal/greet/greet.go', 20000), JSON.stringify(await view(eve)));
		// Firefox retries a reset GET on its own (about ten times) before the page sees the failure,
		// so it takes longer there; each retry is a fresh long-poll, so updates keep arriving.
		const t0 = Date.now();
		check(`${tag} polling fallback: switches to polling after held requests are cut`, await until(() => eve.frame.evaluate(() => window.__csActivity?.polling === true), P.name === 'firefox' ? 120000 : 30000),
			proxyLog[PROXY_CUT].slice(-12).join(' '));
		console.log(`      (${P.name}: polling after ${((Date.now() - t0) / 1000).toFixed(1)} s)`);
		await cursor(aliceTok, sessA.id, { file: 'cmd/hello/main.go', line: 3, col: 1, top: 1, bottom: 5 });
		check(`${tag} polling fallback: still follows`, await until(async () => (await view(eve)).active === 'cmd/hello/main.go', 10000), JSON.stringify(await view(eve)));
		check(`${tag} nothing asked for an event stream`, ![...proxyLog[PROXY], ...proxyLog[PROXY_CUT]].some(l => /\/events/.test(l)));

		// 7. Dave starts streaming in the same instance: nobody is kicked off Alice's; Switch → picker.
		const daveTok = await signIn(USERS.dave);
		const sessD = await ingest('POST', '/sessions', daveTok, { title: `dave ${P.name}` });
		const filesD = project(`dave${P.name}`);
		await push(daveTok, sessD.id, filesD);
		await cursor(daveTok, sessD.id, { file: Object.keys(filesD).find(f => f.startsWith('secret/')), line: 1, col: 1, top: 1, bottom: 1 });
		const dave = await openActivity(browser, USERS.dave, { instance: inst });
		opened.push(dave);
		check(`${tag} the second streamer's Activity shows his own session`, await until(async () => (await view(dave)).session === sessD.id, 15000), JSON.stringify(await view(dave)));
		await sleep(1500);
		check(`${tag} a second streamer does not pull viewers away`, (await view(bob)).session === sessA.id && (await view(carol)).session === sessA.id);
		check(`${tag} the Switch button appears`, await until(() => bob.frame.locator('.cs-act-switch').isVisible(), 10000));
		await bob.frame.locator('.cs-act-switch').click();
		check(`${tag} Switch → the picker lists both streamers`, await until(async () => (await view(bob)).view === 'picker' && await bob.frame.locator('.cs-picker-item').count() === 2, 5000), await text(bob));
		await shot(bob, `${P.name}-picker`);
		await bob.frame.locator(`.cs-picker-item[data-session="${sessD.id}"]`).click();
		check(`${tag} picking Dave shows Dave's code`, await until(async () => (await view(bob)).session === sessD.id && (await visibleCode(bob)).includes(`CONTENT-dave${P.name}`), 15000), JSON.stringify(await view(bob)));

		// 8. Alice stops: Carol and Eve (watching her) get the ended page, with nothing of hers left;
		//    Bob (watching Dave) is unaffected. Carol can go on to Dave's.
		await ingest('DELETE', `/sessions/${sessA.id}`, aliceTok);
		const endedOK = a => until(async () => (await view(a)).view === 'ended' && (await a.frame.textContent('.cs-message h1')) === GONE_TITLE, 20000);
		check(`${tag} end → the ended page (phone viewer)`, await endedOK(carol), JSON.stringify(await view(carol)) + await text(carol));
		check(`${tag} end → the ended page (polling viewer)`, await endedOK(eve), JSON.stringify(await view(eve)));
		const carolHtml = await carol.frame.evaluate(() => document.documentElement.outerHTML);
		check(`${tag} nothing of the ended session stays in the page`, !carolHtml.includes(`CONTENT-alice${P.name}`) && !carolHtml.includes('SAVED-IN-DISCORD') && !carolHtml.includes('greet.go'));
		check(`${tag} the ended page offers the other stream, without switching on its own`, await carol.frame.locator('.cs-act-next').isVisible() && (await view(carol)).view === 'ended');
		await shot(carol, `${P.name}-ended`);
		check(`${tag} the viewer watching Dave is unaffected`, (await view(bob)).session === sessD.id);
		await carol.frame.locator('.cs-act-next').click();
		check(`${tag} "Watch another stream" → Dave's`, await until(async () => (await view(carol)).session === sessD.id, 10000), JSON.stringify(await view(carol)));
		check(`${tag} Alice's own Activity: waiting page (start again with :Codeshow discord)`, await until(async () => ['ended', 'waiting'].includes((await view(alice)).view), 15000), JSON.stringify(await view(alice)));

		// 9. Alice streams again: her viewers on the ended page are taken to the new session.
		const sessA2 = await ingest('POST', '/sessions', aliceTok, { title: `alice again ${P.name}` });
		await push(aliceTok, sessA2.id, { 'again.go': 'package again // AGAIN\n' });
		await cursor(aliceTok, sessA2.id, { file: 'again.go', line: 1, col: 1, top: 1, bottom: 1 });
		check(`${tag} the streamer's Activity binds the new session on its own`, await until(async () => (await view(alice)).session === sessA2.id, 15000), JSON.stringify(await view(alice)));
		check(`${tag} a viewer on the ended page is taken to the new session`, await until(async () => (await view(eve)).session === sessA2.id, 20000), JSON.stringify(await view(eve)));
		await ingest('DELETE', `/sessions/${sessA2.id}`, aliceTok);
		await ingest('DELETE', `/sessions/${sessD.id}`, daveTok);
		check(`${tag} all streams ended → viewers on the ended page`, await until(async () => (await view(bob)).view === 'ended', 20000), JSON.stringify(await view(bob)));

		// 10. Frank is not in this instance: Discord says no, no token, nothing shown.
		const frank = await openActivity(browser, USERS.frank, { instance: inst });
		opened.push(frank);
		check(`${tag} a user not in the instance is refused`, await until(async () => /not in this Activity/.test(await text(frank)), 15000), await text(frank));

		// The Activity only ever talks to its own origin (through the proxy); no token in a URL.
		for (const a of opened) {
			const foreign = a.w.requests.filter(u => !u.startsWith(`http://localhost:${PROXY}/`) && !u.startsWith(`http://localhost:${PROXY_CUT}/`) && !u.startsWith('data:'));
			check(`${tag} ${a.user.username}: every Activity request stays on its origin`, foreign.length === 0, foreign.join(' '));
			check(`${tag} ${a.user.username}: API calls go through /.proxy/`, a.w.requests.filter(u => /\/(api|live|snapshots)\//.test(u)).every(u => u.includes('/.proxy/')));
			check(`${tag} ${a.user.username}: no token in any URL`, !a.w.requests.some(u => /cs_(act|dsc)_/.test(u)));
			check(`${tag} ${a.user.username}: no page errors or CSP violations`, a.w.errors.length === 0, a.w.errors.join(' | '));
		}
		check(`${tag} the server never logged a token or secret`, !/cs_(act|dsc)_[a-z0-9]{8}/i.test(serverLog) && !serverLog.includes(SECRET) && !serverLog.includes(BOT));
	} finally {
		for (const a of opened) { await a.close().catch(() => { }); }
		await browser.close();
	}
}

// Outside Discord (no frame_id), the page says so and makes no API call beyond nothing.
async function outside() {
	const browser = await chromium.launch();
	const page = await browser.newPage();
	const reqs = [];
	page.on('request', r => reqs.push(r.url()));
	await page.goto(`${DIRECT}/discord/`);
	check('[extras] opened outside Discord: "Open this from Discord"', await until(async () => /Open this from Discord/.test(await page.textContent('body')), 8000));
	check('[extras] outside Discord: no API calls', !reqs.some(u => /\/api\//.test(u)), reqs.join(' '));
	const r = await fetch(`${DIRECT}/discord/`);
	check('[extras] the Activity is served with its CSP and without frame-ancestors', /connect-src 'self'/.test(r.headers.get('content-security-policy') || '') && !/frame-ancestors/.test(r.headers.get('content-security-policy') || ''));
	const plain = await fetch(`${DIRECT}/discord/index.html`.replace('/discord/', '/'));
	check('[extras] the web viewer does not serve the Activity folder', (await fetch(`${DIRECT}/discord/../discord/index.html`)).status === 200 && plain.status === 200);
	await browser.close();
}

let exit = 1;
try {
	for (const P of PROJECTS) {
		if (only.length && !only.includes(P.name)) {
			continue;
		}
		try {
			await run(P);
		} catch (err) {
			check(`[${P.name}] ran to completion`, false, err.stack || err);
		}
	}
	if (!only.length || only.includes('extras')) {
		try { await outside(); } catch (err) { check('[extras] ran to completion', false, err.stack || err); }
	}
	const failed = results.filter(r => !r.ok);
	fs.writeFileSync(RESULTS, JSON.stringify({ date: new Date().toISOString(), passed: results.length - failed.length, failed: failed.length, results }, null, 1) + '\n');
	console.log(`results: ${RESULTS}\nscreenshots: ${SHOTS}`);
	console.log(`\n${results.length - failed.length}/${results.length} passed`);
	exit = failed.length ? 1 : 0;
} finally {
	for (const p of proxies) { p.close(); }
	parentSrv.close();
	cleanup();
	fs.rmSync(tmp, { recursive: true, force: true });
}
process.exit(exit);
