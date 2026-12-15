#!/usr/bin/env node
// Full end-to-end verification with real software, in one of two modes:
//
//   node test/e2e/full.mjs single     single-user server (admin key from first run)
//   node test/e2e/full.mjs hosted     hosted server, two accounts signed up through the web UI
//
// Real pieces: the codeshow binary, headless Neovim instances running codeshow.nvim (driven over
// Neovim's RPC socket, so this script plays the streamer and measures from outside whether the
// editor ever blocks), the viewer bundle behind a /codeshow/ sub-path proxy (like GitHub Pages or a
// self-hoster's reverse proxy), headless Chromium (Playwright), a fake GitHub OAuth provider and
// file-captured email (hosted). Nothing leaves 127.0.0.1.
//
// Results: docs/screens/phase3-<mode>-results.json, screenshots docs/screens/phase3-<mode>-*.png.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import net from 'node:net';
import crypto from 'node:crypto';
import { spawn, execFile, execFileSync } from 'node:child_process';
import { promisify } from 'node:util';
import { createRequire } from 'node:module';

const MODE = process.argv[2];
if (!['single', 'hosted'].includes(MODE)) {
	console.error('usage: node test/e2e/full.mjs single|hosted');
	process.exit(2);
}
const HOSTED = MODE === 'hosted';
const REPO = path.resolve(import.meta.dirname, '../..');
// Playwright: $PLAYWRIGHT_DIR (a folder with node_modules/playwright and browsers/), else the
// first of these that exists.
const WORK = process.env.PLAYWRIGHT_DIR || [path.join(os.homedir(), '.cache/codeshow-lite/playwright'), path.join(os.homedir(), '.cache/codeshow-build/playwright')]
	.find(d => fs.existsSync(path.join(d, 'node_modules/playwright'))) || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
const SCREENS = path.join(REPO, 'docs/screens');
const SPORT = Number(process.env.SPORT || (HOSTED ? 7795 : 7794)); // codeshow serve
const PPORT = Number(process.env.PPORT || (HOSTED ? 8466 : 8465)); // /codeshow/ proxy
const FPORT = Number(process.env.FPORT || 8467); // fake GitHub
const OUTAGE_MS = Number(process.env.CS_OUTAGE_MS || 30000);
const BASE = `http://127.0.0.1:${PPORT}/codeshow/`;
const SERVER = `http://127.0.0.1:${PPORT}/codeshow`; // what the plugin is configured with
const run = promisify(execFile);

process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(WORK, 'browsers');
const { chromium } = createRequire(path.join(WORK, 'package.json'))('playwright');

// ---- reporting ------------------------------------------------------------------------------------
const results = [];
const measures = {};
const evidence = {};
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 600) });
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${detail ? `  (${String(detail).slice(0, 200)})` : ''}`);
	return !!ok;
}
const sleep = ms => new Promise(r => setTimeout(r, ms));
const until = async (fn, ms = 15000, step = 150) => {
	const end = Date.now() + ms;
	while (Date.now() < end) {
		try { if (await fn()) { return true; } } catch { }
		await sleep(step);
	}
	return false;
};
let shotN = 0;
const shot = async (page, name) => {
	shotN++;
	const f = `phase3-${MODE}-${String(shotN).padStart(2, '0')}-${name}.png`;
	await page.screenshot({ path: path.join(SCREENS, f) });
	return f;
};

// ---- scratch area, binary, config --------------------------------------------------------------------
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), `codeshow-e2e-${MODE}-`));
const bin = path.join(tmp, 'codeshow');
execFileSync('go', ['build', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
const data = path.join(tmp, 'data');
const mailDir = path.join(tmp, 'mail');
const cfgPath = path.join(tmp, 'server.toml');
const xdg = path.join(tmp, 'config'); // never the user's own ~/.config/codeshow
fs.mkdirSync(xdg, { recursive: true });
let cfg = `listen = "127.0.0.1:${SPORT}"
data_dir = "${data}"
viewer_dir = "${path.join(REPO, 'viewer/dist')}"
public_url = "${BASE}"
`;
if (HOSTED) {
	cfg += `hosted = true
[auth.github]
client_id = "e2e-client"
client_secret = "e2e-secret"
authorize_url = "http://127.0.0.1:${FPORT}/login/oauth/authorize"
token_url = "http://127.0.0.1:${FPORT}/login/oauth/access_token"
api_url = "http://127.0.0.1:${FPORT}"
[auth.email]
from = "codeshow <noreply@example.test>"
capture_dir = "${mailDir}"
`;
}
fs.writeFileSync(cfgPath, cfg);
const cliEnv = { ...process.env, XDG_CONFIG_HOME: xdg, CODESHOW_CONFIG: cfgPath };
const cli = async (...args) => (await run(bin, args, { env: cliEnv })).stdout.trim();

// ---- server (restartable) ------------------------------------------------------------------------------
let server;
let serverLog = '';
function startServer() {
	server = spawn(bin, ['serve', '--config', cfgPath], { stdio: ['ignore', 'ignore', 'pipe'], env: cliEnv });
	server.stderr.on('data', d => { serverLog += d; });
	return until(async () => (await fetch(`http://127.0.0.1:${SPORT}/healthz`)).ok, 15000, 100);
}
function killServer() {
	return new Promise(r => { server.once('exit', r); server.kill('SIGKILL'); });
}

// ---- /codeshow/ sub-path proxy (streams, so long-polls work) -----------------------------------------
const proxy = http.createServer((req, res) => {
	if (req.url === '/codeshow') { res.writeHead(301, { Location: '/codeshow/' }); return res.end(); }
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

// ---- fake GitHub OAuth provider (hosted) ------------------------------------------------------------------
const gh = { codes: new Map(), tokens: new Map(), calls: [] };
const ghServer = http.createServer(async (req, res) => {
	const u = new URL(req.url, `http://127.0.0.1:${FPORT}`);
	const body = await new Promise(r => { let b = ''; req.on('data', d => { b += d; }); req.on('end', () => r(b)); });
	const form = new URLSearchParams(body);
	gh.calls.push(`${req.method} ${u.pathname}`);
	const esc = s => String(s).replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
	if (req.method === 'GET' && u.pathname === '/login/oauth/authorize') {
		const q = u.searchParams;
		if (q.get('client_id') !== 'e2e-client') { res.writeHead(400); return res.end('unknown client'); }
		res.writeHead(200, { 'Content-Type': 'text/html' });
		return res.end(`<!doctype html><title>Fake GitHub</title><body style="font:16px system-ui;margin:40px">
<h1>Fake GitHub (test double)</h1><p>Authorize <b>codeshow</b> (scope <code>${esc(q.get('scope'))}</code>) to read your profile?</p>
<form method="post" action="/login/oauth/authorize"><label>Sign in as <input id="login" name="login"></label>
<input type="hidden" name="redirect_uri" value="${esc(q.get('redirect_uri'))}"><input type="hidden" name="state" value="${esc(q.get('state'))}">
<button id="authorize">Authorize codeshow</button></form>`);
	}
	if (req.method === 'POST' && u.pathname === '/login/oauth/authorize') {
		const login = form.get('login');
		const code = crypto.randomBytes(10).toString('hex');
		gh.codes.set(code, { id: parseInt(crypto.createHash('sha256').update(login).digest('hex').slice(0, 8), 16), login, name: login });
		res.writeHead(302, { Location: `${form.get('redirect_uri')}?code=${code}&state=${encodeURIComponent(form.get('state'))}` });
		return res.end();
	}
	if (req.method === 'POST' && u.pathname === '/login/oauth/access_token') {
		const user = gh.codes.get(form.get('code'));
		gh.codes.delete(form.get('code'));
		res.writeHead(200, { 'Content-Type': 'application/json' });
		if (!user || form.get('client_secret') !== 'e2e-secret') { return res.end(JSON.stringify({ error: 'bad_verification_code' })); }
		const tok = 'gho_' + crypto.randomBytes(12).toString('hex');
		gh.tokens.set(tok, user);
		return res.end(JSON.stringify({ access_token: tok, token_type: 'bearer' }));
	}
	if (req.method === 'GET' && u.pathname === '/user') {
		const user = gh.tokens.get((req.headers.authorization || '').replace(/^Bearer /, ''));
		res.writeHead(user ? 200 : 401, { 'Content-Type': 'application/json' });
		return res.end(JSON.stringify(user || { message: 'Bad credentials' }));
	}
	res.writeHead(404); res.end();
});
if (HOSTED) { await new Promise(r => ghServer.listen(FPORT, '127.0.0.1', r)); }

// ---- scratch projects with things that must never leave the machine ----------------------------------------
const SECRET_MARKERS = [];
function makeProject(tag) {
	const P = path.join(tmp, `project-${tag}`);
	fs.mkdirSync(path.join(P, 'lib'), { recursive: true });
	fs.mkdirSync(path.join(P, 'certs'));
	fs.mkdirSync(path.join(P, 'build'));
	const lines = Array.from({ length: 60 }, (_, i) => `\tfmt.Println("${tag} line ${i + 1}")`).join('\n');
	fs.writeFileSync(path.join(P, 'main.go'), `package main\n\nimport "fmt"\n\nfunc main() {\n${lines}\n}\n`);
	fs.writeFileSync(path.join(P, 'lib/util.go'), 'package lib\n\n// Add adds.\nfunc Add(a, b int) int { return a + b }\n');
	fs.writeFileSync(path.join(P, 'README.md'), `# project ${tag}\n`);
	fs.writeFileSync(path.join(P, '.gitignore'), 'build/\n');
	const m = s => { const v = `${tag}-${s}-${crypto.randomBytes(4).toString('hex')}`; SECRET_MARKERS.push(v); return v; };
	fs.writeFileSync(path.join(P, '.env'), `API_TOKEN=${m('dotenv')}\n`);
	fs.writeFileSync(path.join(P, 'certs/server.key'), `-----BEGIN PRIVATE KEY-----\n${m('pem')}\n-----END PRIVATE KEY-----\n`);
	fs.writeFileSync(path.join(P, 'id_ed25519'), `-----BEGIN OPENSSH PRIVATE KEY-----\n${m('ssh')}\n-----END OPENSSH PRIVATE KEY-----\n`);
	fs.writeFileSync(path.join(P, 'notes.txt'), `notes\n-----BEGIN RSA PRIVATE KEY-----\n${m('hidden-rsa')}\n-----END RSA PRIVATE KEY-----\n`);
	fs.writeFileSync(path.join(P, 'build/out.log'), `${m('gitignored')}\n`);
	fs.writeFileSync(path.join(P, 'secrets.yaml'), `db_password: ${m('yaml')}\n`);
	fs.writeFileSync(path.join(P, 'tool.bin'), Buffer.concat([Buffer.from('\x7fELF\x00\x01'), Buffer.from(m('binary'))]));
	const git = (...a) => execFileSync('git', a, { cwd: P, stdio: 'ignore' });
	git('init', '-q'); git('config', 'user.email', 't@example.test'); git('config', 'user.name', 't');
	git('add', 'main.go', 'lib/util.go', 'README.md', '.gitignore'); git('commit', '-qm', 'init');
	fs.writeFileSync(path.join(P, 'new_untracked.go'), 'package main\n// untracked but not ignored\n');
	return P;
}
const SHARED = ['.gitignore', 'README.md', 'lib/util.go', 'main.go', 'new_untracked.go'];

// ---- Neovim instances driven over RPC ---------------------------------------------------------------------
const nvims = [];
const nvimTmp = name => { const d = path.join(tmp, `nvimtmp-${name}`); fs.mkdirSync(d, { recursive: true }); return d; };
// Files under a Neovim's private temp dir that contain any of the keys.
function keyFilesIn(dir, keys) {
	const hits = [];
	const walk = d => { for (const e of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, e.name); if (e.isDirectory()) { walk(p); } else { const b = fs.readFileSync(p, 'utf8'); if (keys.some(k => b.includes(k))) { hits.push(p.slice(dir.length)); } } } };
	if (fs.existsSync(dir)) { walk(dir); }
	return hits;
}
async function startNvim(name, key, cwd) {
	const sock = path.join(tmp, `${name}.sock`);
	const p = spawn('nvim', ['--headless', '--clean', '-n', '-i', 'NONE', '--listen', sock,
		'--cmd', `set rtp^=${REPO}`, '--cmd', 'runtime plugin/codeshow.lua', '-c', `luafile ${REPO}/test/e2e/rpc.lua`],
	{ cwd, stdio: ['ignore', 'ignore', 'pipe'], env: { ...process.env, CODESHOW_KEY: key, XDG_CONFIG_HOME: xdg, XDG_STATE_HOME: path.join(xdg, '..', 'state-' + name), TMPDIR: nvimTmp(name) } });
	let err = '';
	p.stderr.on('data', d => { err += d; });
	nvims.push(p);
	await until(async () => fs.existsSync(sock), 10000, 50);
	const nv = {
		name, sock, proc: p, stderr: () => err, maxRpcMs: 0,
		async call(fn, args = {}) {
			const b64 = Buffer.from(JSON.stringify(args)).toString('base64');
			const t0 = performance.now();
			const { stdout } = await run('nvim', ['--server', sock, '--remote-expr', `v:lua.CS_T.call('${fn}','${b64}')`], { timeout: 20000 });
			const ms = performance.now() - t0;
			nv.lastRpcMs = ms;
			const res = JSON.parse(stdout);
			if (!res.ok) { throw new Error(`${name}.${fn}: ${res.err}`); }
			return res.r;
		},
		status() { return nv.call('status'); },
		async synced() { const s = await nv.status(); return s.state === 'connected' && s.queued === 0 && s.in_flight === 0; },
	};
	await nv.call('setup', { opts: { server: SERVER, rescan_interval: 0, cursor_debounce: 50, copy_link_on_start: false, binary: bin } });
	return nv;
}

// ---- helpers: viewer, API --------------------------------------------------------------------------------------
// The viewer (viewer/): explorer rows carry data-path, #app carries the active file, the header
// carries the LIVE badge and the Following/Browsing toggle, the banner carries status messages.
const explorerRow = (page, label) => page.locator(`.cs-tree .cs-row[data-path="${label}"]`).first();
const explorerRows = async page => page.locator('.cs-tree .cs-row').evaluateAll(els => els.map(e => e.dataset.path)).catch(() => []);
const activeTab = page => page.evaluate(() => (document.getElementById('app').dataset.active || '').split('/').pop()).catch(() => '');
// The lines visible in the active editor, top to bottom (CodeMirror renders only around the viewport).
const editorText = page => page.evaluate(() => {
	const active = document.getElementById('app').dataset.active;
	const pane = [...document.querySelectorAll('.cs-pane')].find(p => p.dataset.path === active);
	const sc = pane && pane.querySelector('.cm-scroller');
	if (!sc) { return ''; }
	const box = sc.getBoundingClientRect();
	return [...sc.querySelectorAll('.cm-line')].filter(l => { const r = l.getBoundingClientRect(); return r.bottom > box.top + 1 && r.top < box.bottom - 1; })
		.map(l => l.textContent).join('\n');
}).catch(() => '');
const statusText = page => page.locator('.cs-header, .cs-banner').allInnerTexts().then(t => t.join(' ').replace(/\s+/g, ' '), () => '');
const liveJSON = async sid => (await fetch(`${BASE}live/${sid}/live.json`)).json();
async function api(method, p, key, body) {
	const res = await fetch(BASE + p.replace(/^\//, ''), {
		method, headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
		body: body === undefined ? undefined : JSON.stringify(body),
	});
	return { status: res.status, body: await res.json().catch(() => ({})) };
}
const sha256 = b => crypto.createHash('sha256').update(b).digest('hex');

// ---- browsers --------------------------------------------------------------------------------------------------
fs.mkdirSync(SCREENS, { recursive: true });
for (const f of fs.readdirSync(SCREENS)) { if (f.startsWith(`phase3-${MODE}-`) && f.endsWith('.png')) { fs.rmSync(path.join(SCREENS, f)); } }
const browser = await chromium.launch({ headless: true });
const external = new Set();
async function newContext() {
	const c = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 1 });
	c.on('request', req => {
		const u = new URL(req.url());
		if (!['127.0.0.1', 'localhost'].includes(u.hostname) && !['blob:', 'data:'].includes(u.protocol)) {
			external.add(`${u.protocol}//${u.host}${u.pathname}`);
		}
	});
	return c;
}
const consoleErrors = [];

// ---- hosted: sign-up flows -------------------------------------------------------------------------------------
async function signupGitHub(ctx, login) {
	const page = await ctx.newPage();
	await page.goto(BASE); // no snapshot in the link → the hosted home page (site.json)
	await page.waitForURL(/\/codeshow\/home$/, { timeout: 15000 });
	check(`[${login}] viewer root without a link redirects to the hosted home page`, page.url() === `${BASE}home`, page.url());
	if (login === 'alice') { await shot(page, 'home'); }
	await page.getByRole('link', { name: /Sign up or sign in/ }).click();
	if (login === 'alice') { await shot(page, 'signin'); }
	await page.locator('#github').click();
	await page.waitForURL(new RegExp(`127.0.0.1:${FPORT}/login/oauth/authorize`));
	await page.locator('#login').fill(login);
	if (login === 'alice') { await shot(page, 'fake-github'); }
	await page.locator('#authorize').click();
	await page.waitForURL(/\/codeshow\/dashboard$/, { timeout: 15000 });
	check(`[${login}] GitHub OAuth sign-up lands on the dashboard`, (await page.content()).includes(login));
	return page;
}

async function signupEmail(ctx, email) {
	const page = await ctx.newPage();
	await page.goto(`${BASE}signin`);
	await page.locator('#email').fill(email);
	await page.getByRole('button', { name: 'Send link' }).click();
	await page.waitForURL(/auth\/email\/sent$/);
	await shot(page, 'email-sent');
	let mail;
	await until(async () => {
		const files = fs.existsSync(mailDir) ? fs.readdirSync(mailDir) : [];
		mail = files.map(f => fs.readFileSync(path.join(mailDir, f), 'utf8')).find(m => m.includes(`To: ${email}`));
		return !!mail;
	}, 10000);
	const link = mail && (mail.match(/http:\/\/\S+\/auth\/email\/verify\?token=[a-z2-7]+/) || [])[0];
	check(`[${email}] magic-link email captured to a file`, !!link, mail ? mail.split('\r\n').slice(0, 3).join(' | ') : 'no mail');
	evidence.captured_mail = mail && mail.replace(/token=[a-z2-7]+/, 'token=<redacted>');
	await page.goto(link);
	await shot(page, 'email-confirm');
	await page.locator('#confirm').click();
	await page.waitForURL(/\/codeshow\/dashboard$/, { timeout: 15000 });
	check(`[${email}] magic-link sign-up lands on the dashboard`, (await page.content()).includes(email));
	// The link works once.
	const p2 = await ctx.browser().newContext().then(c => c.newPage());
	await p2.goto(link);
	check(`[${email}] a used magic link is refused`, p2.url().includes('e=link'), p2.url());
	await p2.context().close();
	return page;
}

async function createKeyInDashboard(page, name, shotName) {
	await page.goto(`${BASE}dashboard`);
	await page.locator('#new-key input[name=name]').fill(name);
	await page.locator('#new-key select[name=expires]').selectOption('90');
	await page.getByRole('button', { name: 'Create key' }).click();
	const token = (await page.locator('#new-key-token').innerText()).trim();
	if (shotName) { await shot(page, shotName); }
	check(`[${name}] key created in the dashboard and shown once`, /^cs_live_[a-z2-7]{52}$/.test(token), token.slice(0, 14) + '…');
	await page.goto(`${BASE}dashboard`);
	const html = await page.content();
	check(`[${name}] dashboard lists the key by prefix only`, html.includes(token.slice(0, 14)) && !html.includes(token));
	return token;
}

// =================================================================================================================
let exitCode = 1;
try {
	check('server starts', await startServer(), MODE);
	const projA = makeProject('alpha');
	const projB = makeProject('bravo');
	let keyA, keyB, pageA, pageB;
	const ctxA = await newContext();
	const ctxB = await newContext();

	if (HOSTED) {
		pageA = await signupGitHub(ctxA, 'alice');
		keyA = await createKeyInDashboard(pageA, 'alice-laptop', 'key-created');
		pageB = await signupEmail(ctxB, 'bob@example.test');
		keyB = await createKeyInDashboard(pageB, 'bob-laptop');
		check('fake GitHub saw the full OAuth round trip', ['GET /login/oauth/authorize', 'POST /login/oauth/access_token', 'GET /user'].every(c => gh.calls.includes(c)), gh.calls.join(', '));
	} else {
		await until(async () => fs.existsSync(path.join(data, 'initial-key')), 5000);
		keyA = fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim();
		keyB = await cli('keys', 'new', '--name', 'second-laptop');
		check('single-user: admin key from first run + a second key from the CLI', keyA.startsWith('cs_live_') && keyB.startsWith('cs_live_'));
		const page = await (await newContext()).newPage();
		await page.goto(BASE);
		check('single-user: viewer root without a link explains itself (no hosted home)', await until(async () => (await page.content()).includes('does not name a snapshot'), 10000));
		await page.close();
	}

	// ---- streamer A goes live -----------------------------------------------------------------------------
	const nvA = await startNvim('A', keyA, projA);
	await nvA.call('monitor_reset');
	const t0 = Date.now();
	await nvA.call('start', { dir: projA, file: 'main.go' });
	check('A: :Codeshow start uploads the project', await until(() => nvA.synced(), 20000), `${Date.now() - t0} ms`);
	let stA = await nvA.status();
	measures.initial_sync_ms = Date.now() - t0;
	const sidA = stA.session;
	check('A: live link is under the public sub-path', stA.live_link === `${BASE}#live=${sidA}`, stA.live_link);
	check('A: excluded files counted, not shared', stA.files === SHARED.length && stA.excluded >= 6, `files ${stA.files}, excluded ${stA.excluded}`);

	// ---- viewer follows A -----------------------------------------------------------------------------------
	const vctx = await newContext();
	const viewer = await vctx.newPage();
	viewer.on('console', m => { if (m.type() === 'error') { consoleErrors.push(m.text()); } });
	await nvA.call('goto', { file: 'main.go', line: 50, top: 30 });
	await until(async () => (await liveJSON(sidA)).cursor?.line === 50, 5000);
	const tv = Date.now();
	await viewer.goto(stA.live_link);
	await viewer.waitForSelector('.cs-header', { timeout: 60000 });
	await explorerRow(viewer, 'README.md').waitFor({ timeout: 30000 });
	check('viewer: live viewer loads from the /codeshow/ sub-path', true, `${Date.now() - tv} ms`);
	const rows = await explorerRows(viewer);
	check('viewer: explorer shows exactly the shared top-level entries', ['lib', 'README.md', 'main.go', 'new_untracked.go', '.gitignore'].every(n => rows.includes(n)) &&
		!rows.some(r => /^(\.env|certs|id_ed25519|notes\.txt|build|secrets\.yaml|tool\.bin)$/.test(r)), rows.join(', '));
	check('viewer: follow mode opens the file Neovim is on', await until(async () => (await activeTab(viewer)).startsWith('main.go')), await activeTab(viewer));
	check('viewer: follow mode mirrors Neovim\'s scroll position', await until(async () => (await editorText(viewer)).split('\n').slice(0, 6).some(l => l.includes('alpha line 25"'))), (await editorText(viewer)).split('\n')[0]);
	check('viewer: header shows LIVE · Following', await until(async () => { const s = await statusText(viewer); return s.includes('LIVE') && s.includes('Following'); }), (await statusText(viewer)).slice(0, 120));
	if (HOSTED) { check('viewer: header has the Report link (from site.json)', await viewer.locator('.cs-links a', { hasText: 'Report' }).count() > 0); }
	await shot(viewer, 'viewer-following');

	// Edit + :w in Neovim appears in the viewer.
	const w1 = await nvA.call('append_write', { text: `// EDITED-LIVE-${MODE}` });
	check('A: edit + :w reaches the viewer', await until(async () => (await editorText(viewer)).includes(`EDITED-LIVE-${MODE}`)), `:w took ${w1.write_ms.toFixed(1)} ms`);
	await shot(viewer, 'viewer-edit');
	// Buffer change is followed.
	await nvA.call('goto', { file: 'lib/util.go', line: 4 });
	check('A: buffer change is followed by the viewer', await until(async () => (await activeTab(viewer)).startsWith('util.go')), await activeTab(viewer));
	// Writing an excluded file shares nothing and hides the cursor.
	await nvA.call('write_file', { file: '.env.local', lines: ['SECRET_TOKEN=' + (() => { const v = `alpha-nvim-wrote-${crypto.randomBytes(4).toString('hex')}`; SECRET_MARKERS.push(v); return v; })()] });
	check('A: cursor in an excluded file is not revealed', await until(async () => { const c = (await liveJSON(sidA)).cursor; return !!c && c.private === true && !c.file && !c.line; }, 5000));
	await until(() => nvA.synced(), 5000);
	check('viewer: .env.local never appears', !(await explorerRows(viewer)).includes('.env.local'));

	// Browse toggle: jumps stop, updates still refresh, one click resumes.
	await nvA.call('goto', { file: 'main.go', line: 10 });
	await until(async () => (await activeTab(viewer)).startsWith('main.go'));
	await viewer.locator('.cs-follow', { hasText: 'Following' }).first().click();
	check('viewer: toggle switches to Browsing', await until(async () => (await statusText(viewer)).includes('Browsing')));
	await explorerRow(viewer, 'README.md').click();
	await until(async () => (await activeTab(viewer)).startsWith('README.md'));
	await nvA.call('goto', { file: 'lib/util.go', line: 2 });
	await sleep(2500);
	check('viewer: Browsing stops auto-jumps', (await activeTab(viewer)).startsWith('README.md'), await activeTab(viewer));
	await nvA.call('goto', { file: 'README.md', line: 1 });
	await nvA.call('append_write', { text: 'README-UPDATED-WHILE-BROWSING' });
	check('viewer: open file refreshes while Browsing', await until(async () => (await editorText(viewer)).includes('README-UPDATED-WHILE-BROWSING')));
	await shot(viewer, 'viewer-browsing');
	await nvA.call('goto', { file: 'main.go', line: 20 });
	await viewer.locator('.cs-follow', { hasText: 'Browsing' }).first().click();
	check('viewer: one click resumes Following and jumps to Neovim\'s file', await until(async () => (await activeTab(viewer)).startsWith('main.go')), await activeTab(viewer));

	// ---- streamer B (second key / second account) -------------------------------------------------------------------
	const nvB = await startNvim('B', keyB, projB);
	await nvB.call('start', { dir: projB, file: 'main.go' });
	check('B: second streamer goes live', await until(() => nvB.synced(), 20000));
	const stB = await nvB.status();
	const sidB = stB.session;

	if (HOSTED) {
		// ---- isolation between the two signed-up accounts ----------------------------------------------------------
		const iso = {};
		for (const [m, p, body] of [['PUT', `api/v1/sessions/${sidA}/cursor`, { file: 'main.go', line: 1 }], ['PUT', `api/v1/sessions/${sidA}/manifest`, { files: [] }],
			['PATCH', `api/v1/sessions/${sidA}/manifest`, { base: 'x' }], ['POST', `api/v1/sessions/${sidA}/end`, {}]]) {
			iso[`${m} ${p.replace(sidA, '<A>')}`] = (await api(m, p, keyB, body)).status;
		}
		check('isolation: B\'s key gets 404 on every write to A\'s session', Object.values(iso).every(s => s === 404), JSON.stringify(iso));
		evidence.isolation_api = iso;
		const listB = await api('GET', 'api/v1/sessions', keyB);
		check('isolation: B\'s session list does not include A\'s session', listB.status === 200 && !JSON.stringify(listB.body).includes(sidA) && JSON.stringify(listB.body).includes(sidB));
		const aMain = fs.readFileSync(path.join(projA, 'main.go'));
		const miss = await api('POST', 'api/v1/blobs/missing', keyB, { hashes: [sha256(aMain)] });
		check('isolation: B cannot probe whether A uploaded some content (no dedup oracle)', (miss.body.missing || []).includes(sha256(aMain)));
		const steal = await api('PUT', `api/v1/sessions/${sidB}/manifest`, keyB, { files: [{ path: 'stolen.go', sha256: sha256(aMain), size: aMain.length }] });
		check('isolation: B cannot reference A\'s file in its own snapshot without uploading it', steal.status === 409, `HTTP ${steal.status}`);
		await pageB.goto(`${BASE}dashboard`);
		const dashB = await pageB.content();
		check('isolation: B\'s dashboard shows B\'s session and nothing of A', dashB.includes(sidB) && !dashB.includes(sidA) && !dashB.includes(keyA.slice(0, 14)));
		await pageA.goto(`${BASE}dashboard`);
		const keyIdA = (await pageA.content()).match(/dashboard\/keys\/(\d+)\/revoke/)[1];
		const csrfB = await pageB.locator('input[name=csrf]').first().inputValue();
		const r1 = await pageB.request.post(`${BASE}dashboard/keys/${keyIdA}/revoke`, { form: { csrf: csrfB }, maxRedirects: 0 });
		const r2 = await pageB.request.post(`${BASE}dashboard/sessions/${sidA}/delete`, { form: { csrf: csrfB }, maxRedirects: 0 });
		check('isolation: B\'s signed-in browser cannot revoke A\'s key or delete A\'s session', r1.status() === 404 && r2.status() === 404, `${r1.status()} ${r2.status()}`);
		check('isolation: A unaffected (key works, session live)', (await api('GET', 'api/v1/whoami', keyA)).status === 200 && !(await liveJSON(sidA)).ended);
		await shot(pageA, 'dashboard-alice');
	}

	// ---- revoke B's key mid-session ---------------------------------------------------------------------------------
	const beforeRevoke = (await liveJSON(sidB)).manifest;
	if (HOSTED) {
		await pageB.goto(`${BASE}dashboard`);
		await pageB.locator(`tr[data-key="${keyB.slice(0, 14)}"] button`, { hasText: 'Revoke' }).click();
		await pageB.waitForURL(/m=key-revoked/);
		await shot(pageB, 'dashboard-bob-key-revoked');
	} else {
		const out = await cli('keys', 'revoke', keyB.slice(0, 14));
		check('single-user: codeshow keys revoke (CLI) while the server runs', out === 'revoked', out);
	}
	const tRevoke = Date.now();
	const wB = await nvB.call('append_write', { text: '// edit after the key was revoked' });
	const noticed = await until(async () => (await nvB.status()).state === 'unauthorized', 15000);
	const stBr = await nvB.status();
	const msgs = (await nvB.call('messages')).map(m => m.msg);
	const errMsg = msgs.find(m => m.includes('rejected key')) || '';
	const statusOut = (await nvB.call('exec', { cmd: 'Codeshow status' })).out;
	check('revoked key: the plugin notices on the next push', noticed, `${Date.now() - tRevoke} ms; state ${stBr.state}`);
	check('revoked key: the message is clear (names the key prefix and the reason)', errMsg.includes(keyB.slice(0, 14)) && errMsg.includes('key has been revoked') && !errMsg.includes(keyB), errMsg);
	check(':Codeshow status shows "unauthorized" and the reason', statusOut.includes('codeshow: unauthorized') && statusOut.includes('key has been revoked') && !statusOut.includes(keyB), statusOut.split('\n').filter(l => /unauthorized|error/.test(l)).join(' / '));
	check('revoked key: the post-revoke edit never reached the server', (await liveJSON(sidB)).manifest === beforeRevoke);
	check('revoked key: Neovim kept working (:w fast)', wB.write_ms < 100, `${wB.write_ms.toFixed(1)} ms`);
	evidence.revoked_key = { notify: errMsg.replace(/cs_live_[a-z2-7]+/g, m => m.slice(0, 14) + '…'), status: statusOut };

	// ---- flaky network: server down for 30 s while A keeps editing ----------------------------------------------------------
	await until(() => nvA.synced(), 10000);
	await until(async () => (await activeTab(viewer)).startsWith('main.go'));
	await killServer();
	const down = Date.now();
	await nvA.call('monitor_reset');
	let writes = 0, maxWrite = 0, maxRpc = 0, last = '';
	let offlineShot = false;
	while (Date.now() - down < OUTAGE_MS) {
		const t = performance.now();
		await nvA.call('goto', { file: 'main.go', line: 30 + (writes % 20) });
		last = `// offline edit ${++writes} ${crypto.randomBytes(3).toString('hex')}`;
		const w = await nvA.call('append_write', { text: last });
		maxWrite = Math.max(maxWrite, w.write_ms);
		maxRpc = Math.max(maxRpc, performance.now() - t);
		if (!offlineShot && Date.now() - down > 12000) {
			offlineShot = true;
			check('viewer: shows reconnecting while the server is down', /reconnecting/i.test(await statusText(viewer)), (await statusText(viewer)).slice(0, 80));
			await shot(viewer, 'viewer-server-down');
		}
		await sleep(700);
	}
	const off = await nvA.status();
	const mon = await nvA.call('monitor');
	measures.outage = { ms: OUTAGE_MS, writes, max_write_ms: +maxWrite.toFixed(2), max_rpc_roundtrip_ms: +maxRpc.toFixed(1), max_event_loop_gap_ms: +mon.max_gap_ms.toFixed(1), gaps_over_100ms: mon.gaps_over_100ms, state: off.state, queued: off.queued, last_error: off.last_error };
	check('outage: plugin state is "offline" with changes queued', off.state === 'offline' && off.queued > 0, `queued ${off.queued} after ${writes} saves`);
	check('outage: :w never blocked', maxWrite < 100, `max ${maxWrite.toFixed(1)} ms over ${writes} writes`);
	check('outage: Neovim\'s event loop never stalled', mon.max_gap_ms < 150 && mon.gaps_over_100ms === 0, `max gap ${mon.max_gap_ms.toFixed(1)} ms`);
	check('outage: Neovim answered RPC promptly the whole time', maxRpc < 500, `max round trip ${maxRpc.toFixed(0)} ms (includes spawning the client)`);
	const up = Date.now();
	await startServer();
	const caught = await until(() => nvA.synced(), 60000, 100);
	measures.catchup_ms = Date.now() - up;
	check('outage: plugin catches up after the server returns (default max_backoff 10 s)', caught, `${(measures.catchup_ms / 1000).toFixed(1)} s`);
	const lastTail = last.split(' ').pop();
	check('outage: the viewer gets the last offline edit', await until(async () => (await editorText(viewer)).includes(lastTail), 30000), last);
	measures.viewer_recovered_ms = Date.now() - up;
	await shot(viewer, 'viewer-caught-up');

	// ---- freeze ---------------------------------------------------------------------------------------------------------
	await nvA.call('stop');
	check('A: :Codeshow stop freezes the session', await until(async () => (await nvA.status()).state === 'ended', 15000));
	stA = await nvA.status();
	const final = stA.frozen_link.split('#s=')[1];
	check('frozen link is under the sub-path', stA.frozen_link === `${BASE}#s=${final}`, stA.frozen_link);
	check('viewer: open tab switches to the frozen URL', await until(async () => viewer.url().endsWith(`#s=${final}`), 20000), viewer.url());
	await viewer.waitForSelector('.cs-header', { timeout: 60000 });
	check('viewer: frozen snapshot verified in the browser', await until(async () => { const s = await statusText(viewer); return (await viewer.evaluate(() => document.getElementById('app').dataset.source)) === 'frozen' && s.includes('verified'); }, 30000), (await statusText(viewer)).slice(0, 100));
	await explorerRow(viewer, 'main.go').click();
	await until(async () => (await activeTab(viewer)).startsWith('main.go'));
	await viewer.evaluate(() => { const sc = [...document.querySelectorAll('.cm-scroller')].find(e => e.offsetParent !== null); sc.scrollTop = sc.scrollHeight; });
	await sleep(300);
	check('frozen snapshot shows the last offline edit in the viewer', await until(async () => (await editorText(viewer)).includes(lastTail)));
	await shot(viewer, 'viewer-frozen');
	const mbytes = Buffer.from(await (await fetch(`${BASE}snapshots/${final}/manifest.json`)).arrayBuffer());
	check('frozen URL hash check: sha256(manifest) equals the id in the link', sha256(mbytes) === final, final.slice(0, 16));
	const manifest = JSON.parse(mbytes);
	check('frozen manifest has exactly the shared files', JSON.stringify(manifest.files.map(f => f.path).sort()) === JSON.stringify([...SHARED].sort()), manifest.files.map(f => f.path).join(', '));
	let blobsOk = true;
	for (const f of manifest.files) {
		const b = Buffer.from(await (await fetch(`${BASE}snapshots/${final}/blobs/${f.sha256}`)).arrayBuffer());
		blobsOk &&= sha256(b) === f.sha256;
	}
	check('every frozen blob matches its sha256', blobsOk);
	const mainEntry = manifest.files.find(f => f.path === 'main.go');
	const mainBody = await (await fetch(`${BASE}snapshots/${final}/blobs/${mainEntry.sha256}`)).text();
	check('frozen main.go has the online edit and the last offline edit', mainBody.includes(`EDITED-LIVE-${MODE}`) && mainBody.includes(last), last);
	const tampered = final.slice(0, -1) + (final.endsWith('0') ? '1' : '0');
	const tp = await vctx.newPage();
	await tp.goto(`${BASE}#s=${tampered}`);
	check('a link with a wrong hash is refused with a clear page', await until(async () => /not found|failed verification/i.test(await tp.locator('.cs-message').innerText().catch(() => '')), 10000));
	await shot(tp, 'frozen-wrong-hash');
	await tp.close();
	const late = await vctx.newPage();
	await late.goto(stA.live_link);
	check('a late visitor to the live link lands on the frozen snapshot', await until(async () => late.url().endsWith(`#s=${final}`), 15000), late.url());
	await late.close();

	if (HOSTED) {
		// ---- abuse report → admin (CLI login link + web) → takedown → restore (CLI) ----------------------------------------
		const anon = await (await newContext()).newPage();
		await anon.goto(`${BASE}abuse?s=${final}`);
		await anon.locator('select[name=reason]').selectOption('secrets');
		await anon.locator('textarea[name=details]').fill('e2e: pretend this snapshot leaks a secret');
		await shot(anon, 'abuse-form');
		await anon.getByRole('button', { name: 'Send report' }).click();
		check('abuse: anyone can file a report', await until(async () => (await anon.content()).includes('Thanks'), 5000));
		const link = await cli('admin', 'login-link', 'admin');
		check('admin CLI: login-link prints a one-time sign-in URL', link.startsWith(`${BASE}auth/email/verify?token=`), link.replace(/token=.*/, 'token=<redacted>'));
		const adminCtx = await newContext();
		const adm = await adminCtx.newPage();
		await adm.goto(link);
		await adm.locator('#confirm').click();
		await adm.goto(`${BASE}admin`);
		const adminHtml = await adm.content();
		check('admin web: lists both accounts and the open report', adminHtml.includes('alice') && adminHtml.includes('bob@example.test') && adminHtml.includes('pretend this snapshot leaks'));
		await shot(adm, 'admin');
		await adm.locator('#reports button', { hasText: 'Take down' }).first().click();
		await adm.waitForURL(/m=done/);
		const td = await vctx.newPage();
		await td.goto(`${BASE}#s=${final}`);
		check('takedown: the frozen link shows "taken down" (HTTP 451)', await until(async () => /taken down/i.test(await td.locator('.cs-message').innerText().catch(() => '')), 10000));
		await shot(td, 'frozen-taken-down');
		await pageA.goto(`${BASE}dashboard`);
		check('takedown: the owner sees it in the dashboard', (await pageA.content()).includes('taken down'));
		const users = await cli('admin', 'users');
		evidence.admin_users = users;
		check('admin CLI: users lists both accounts with usage', users.includes('alice') && users.includes('bob@example.test'), users.split('\n').length + ' lines');
		const restored = await cli('admin', 'restore', final);
		await td.reload();
		check('admin CLI: restore brings the snapshot back', restored.includes('restored') && await until(async () => (await explorerRows(td)).includes('main.go'), 30000));
		await td.close();

		// ---- B deletes the account -------------------------------------------------------------------------------------
		await pageB.goto(`${BASE}dashboard/delete-account`);
		await pageB.locator('input[name=confirm]').fill('bob');
		await shot(pageB, 'delete-account');
		await pageB.getByRole('button', { name: 'Delete everything' }).click();
		await pageB.waitForURL(/home\?m=deleted/);
		check('account deletion: B\'s live link is gone', (await fetch(`${BASE}live/${sidB}/live.json`)).status === 404);
		check('account deletion: B\'s key is gone', (await api('GET', 'api/v1/whoami', keyB)).status === 401);
		check('account deletion: A\'s frozen snapshot still works', (await fetch(`${BASE}snapshots/${final}/manifest.json`)).status === 200);
	}

	// ---- the key is on disk only while a request is in flight ------------------------------------------------------
	check('Neovim A (idle) has no key file on disk', keyFilesIn(nvimTmp('A'), [keyA, keyB]).length === 0, keyFilesIn(nvimTmp('A'), [keyA, keyB]).join(', '));
	if (!HOSTED) { // in hosted mode B's account was deleted above; kill B the hard way here instead
		nvB.proc.kill('SIGKILL');
		await sleep(300);
		check('Neovim B killed with SIGKILL leaves no key file behind', keyFilesIn(nvimTmp('B'), [keyA, keyB]).length === 0, keyFilesIn(nvimTmp('B'), [keyA, keyB]).join(', '));
	} else {
		nvA.proc.kill('SIGKILL');
		await sleep(300);
		check('Neovim A killed with SIGKILL leaves no key file behind', keyFilesIn(nvimTmp('A'), [keyA, keyB]).length === 0);
	}

	// ---- secrets never reached the server --------------------------------------------------------------------------------------
	const leaks = [];
	const walk = d => { for (const e of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, e.name); if (e.isDirectory()) { walk(p); } else if (e.name !== 'initial-key') { const b = fs.readFileSync(p); for (const s of SECRET_MARKERS) { if (b.includes(s)) { leaks.push(`${e.name}: ${s}`); } } } } };
	walk(data);
	check(`no secret content anywhere in the server data dir (${SECRET_MARKERS.length} markers)`, leaks.length === 0, leaks.join(', '));
	const keysInLog = [keyA, keyB].filter(k => serverLog.includes(k) || serverLog.includes(k.slice(8)));
	check('server log never contains a key', keysInLog.length === 0);
	const noErrors = consoleErrors.filter(e => !/favicon|Long running operations during shutdown|Failed to load resource|ERR_CONNECTION_REFUSED|net::ERR|WebSocket connection to .* failed/.test(e));
	check('viewer: no unexpected console errors', noErrors.length === 0, noErrors.slice(0, 3).join(' || '));
	check('no requests to any host but 127.0.0.1', external.size === 0, [...external].join(', '));
	exitCode = results.every(r => r.ok) ? 0 : 1;
} catch (err) {
	check('unexpected error', false, String(err && err.stack || err).slice(0, 1500));
} finally {
	for (const p of nvims) { p.kill(); }
	await browser.close().catch(() => { });
	server?.kill();
	proxy.close();
	ghServer.close();
	if (!process.env.KEEP) { fs.rmSync(tmp, { recursive: true, force: true }); } else { console.log('kept', tmp); }
}

const bad = results.filter(r => !r.ok).length;
fs.writeFileSync(path.join(SCREENS, `phase3-${MODE}-results.json`), JSON.stringify({ when: new Date().toISOString(), mode: MODE, passed: results.length - bad, failed: bad, measures, evidence, results }, null, 2) + '\n');
console.log(`\n${MODE}: ${results.length - bad}/${results.length} checks passed`);
console.log(JSON.stringify(measures));
process.exit(bad ? 1 : exitCode);
