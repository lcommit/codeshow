#!/usr/bin/env node
// Live typing and the live cursor, end to end with real software (D190–D199):
//
//   node test/e2e/realtime.mjs direct   viewer and plugin talk to `codeshow serve` itself
//   node test/e2e/realtime.mjs caddy    through Caddy running deploy/site/Caddyfile (path-routed
//                                       like code.latecommit.com: viewer under /session/, the
//                                       plugin on the root). Needs `caddy` ($CADDY or on PATH).
//
// A headless Neovim (driven over RPC, test/e2e/rpc.lua) runs codeshow.nvim with the freshly built
// codeshow program (so `codeshow agent` carries live typing over a WebSocket); headless Chromium
// (Playwright) is the viewer. Measured: typed text and cursor moves, from the moment Neovim gets
// the keys to the moment the viewer's DOM shows them (wall clock, same machine), p50/p95/max; the
// longest event-loop gap in Neovim while typing fast in a big file. Checked: saving still yields a
// hash-verified snapshot; a typed token is held back and never reaches the server (its data and
// log are searched); the network going away (Caddy stopped) and coming back; a Neovim without the
// codeshow program still shares over curl. Nothing leaves 127.0.0.1.
//
// Results: docs/screens/realtime-<mode>-results.json.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import crypto from 'node:crypto';
import { spawn, execFile, execFileSync } from 'node:child_process';
import { promisify } from 'node:util';
import { createRequire } from 'node:module';

const MODE = process.argv[2] || 'direct';
if (!['direct', 'caddy'].includes(MODE)) {
	console.error('usage: node test/e2e/realtime.mjs direct|caddy');
	process.exit(2);
}
const REPO = path.resolve(import.meta.dirname, '../..');
const WORK = process.env.PLAYWRIGHT_DIR || [path.join(os.homedir(), '.cache/codeshow-lite/playwright'), path.join(os.homedir(), '.cache/codeshow-build/playwright')]
	.find(d => fs.existsSync(path.join(d, 'node_modules/playwright'))) || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(WORK, 'browsers');
const { chromium } = createRequire(path.join(WORK, 'package.json'))('playwright');
const run = promisify(execFile);
const SPORT = Number(process.env.SPORT || 7841);
const CPORT = Number(process.env.CPORT || 7842);
const SAMPLES = Number(process.env.CS_SAMPLES || 60);

const results = [];
const measures = {};
function check(name, ok, detail = '') {
	results.push({ name, ok: !!ok, detail: String(detail).slice(0, 600) });
	console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${detail !== '' ? `  (${String(detail).slice(0, 240)})` : ''}`);
	return !!ok;
}
const sleep = ms => new Promise(r => setTimeout(r, ms));
const until = async (fn, ms = 15000, step = 50) => {
	const end = Date.now() + ms;
	while (Date.now() < end) {
		try { if (await fn()) { return true; } } catch { }
		await sleep(step);
	}
	return false;
};
const pct = (xs, p) => { const s = [...xs].sort((a, b) => a - b); return s.length ? s[Math.min(s.length - 1, Math.ceil(p / 100 * s.length) - 1)] : NaN; };
const stats = xs => ({ n: xs.length, p50: Math.round(pct(xs, 50)), p95: Math.round(pct(xs, 95)), max: Math.round(Math.max(...xs)) });

// ---- scratch world --------------------------------------------------------------------------------
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), `codeshow-rt-${MODE}-`));
const bin = path.join(tmp, 'bin', 'codeshow');
execFileSync('go', ['build', '-o', bin, './cmd/codeshow'], { cwd: REPO, stdio: 'inherit' });
if (!fs.existsSync(path.join(REPO, 'viewer/dist/index.html'))) {
	execFileSync('node', ['build.mjs'], { cwd: path.join(REPO, 'viewer'), stdio: 'inherit' });
}
const data = path.join(tmp, 'data');
const xdg = path.join(tmp, 'config');
fs.mkdirSync(xdg, { recursive: true });
const PUBLIC = MODE === 'caddy' ? `http://127.0.0.1:${CPORT}/session/` : `http://127.0.0.1:${SPORT}/`;
const SERVER = MODE === 'caddy' ? `http://127.0.0.1:${CPORT}` : `http://127.0.0.1:${SPORT}`; // the plugin's server address
const cfgPath = path.join(tmp, 'server.toml');
fs.writeFileSync(cfgPath, `listen = "127.0.0.1:${SPORT}"
data_dir = "${data}"
viewer_dir = "${path.join(REPO, 'viewer/dist')}"
public_url = "${PUBLIC}"
`);
const env = { ...process.env, XDG_CONFIG_HOME: xdg, CODESHOW_CONFIG: cfgPath };
let server, serverLog = '';
function startServer() {
	server = spawn(bin, ['serve', '--config', cfgPath], { stdio: ['ignore', 'ignore', 'pipe'], env });
	server.stderr.on('data', d => { serverLog += d; });
	return until(async () => (await fetch(`http://127.0.0.1:${SPORT}/healthz`)).ok, 15000, 100);
}

// Caddy with the deployment's own Caddyfile: only the site address, the upstream port and the
// landing page folder are changed.
let caddy, caddyLog = '';
const caddyBin = process.env.CADDY || 'caddy';
const caddyfile = path.join(tmp, 'Caddyfile');
if (MODE === 'caddy') {
	const site = path.join(tmp, 'site');
	fs.mkdirSync(site);
	fs.writeFileSync(path.join(site, 'index.html'), '<!doctype html><title>landing</title><p>landing page');
	let cf = fs.readFileSync(path.join(REPO, 'deploy/site/Caddyfile'), 'utf8');
	if (!/^code\.latecommit\.com \{/m.test(cf) || !cf.includes('127.0.0.1:7773') || !cf.includes('/srv/codeshow/site')) {
		throw new Error('deploy/site/Caddyfile changed shape; update this test');
	}
	cf = cf.replace(/^code\.latecommit\.com \{/m, `{\n\tadmin off\n\tauto_https off\n}\nhttp://127.0.0.1:${CPORT} {`)
		.replaceAll('127.0.0.1:7773', `127.0.0.1:${SPORT}`).replaceAll('/srv/codeshow/site', site);
	fs.writeFileSync(caddyfile, cf);
}
function startCaddy() {
	const home = path.join(tmp, 'caddy-home'); // Caddy keeps storage under HOME/XDG: scratch only
	caddy = spawn(caddyBin, ['run', '--config', caddyfile, '--adapter', 'caddyfile'], { stdio: ['ignore', 'pipe', 'pipe'],
		env: { ...process.env, HOME: home, XDG_DATA_HOME: path.join(home, 'data'), XDG_CONFIG_HOME: path.join(home, 'config') } });
	caddy.stderr.on('data', d => { caddyLog += d; });
	caddy.stdout.on('data', d => { caddyLog += d; });
	return until(async () => (await fetch(`${SERVER}/healthz`)).ok, 15000, 100);
}
function stopCaddy() {
	return new Promise(r => { caddy.once('exit', r); caddy.kill('SIGKILL'); });
}

// A project with a big file and a file for the token test.
const proj = path.join(tmp, 'project');
fs.mkdirSync(proj);
fs.writeFileSync(path.join(proj, 'main.go'), 'package main\n\nimport "fmt"\n\nfunc main() {\n\tfmt.Println("hello")\n}\n' + Array.from({ length: 80 }, (_, i) => `// line ${i + 9}`).join('\n') + '\n');
fs.writeFileSync(path.join(proj, 'config.py'), 'DEBUG = True\nNAME = "demo"\n');
fs.writeFileSync(path.join(proj, 'big.txt'), Array.from({ length: 20000 }, (_, i) => `line ${i + 1}: ${'lorem ipsum dolor sit amet '.repeat(1)}`).join('\n') + '\n');
fs.writeFileSync(path.join(proj, '.env'), 'NEVER=shared\n');
execFileSync('git', ['init', '-q'], { cwd: proj });

// ---- Neovim ------------------------------------------------------------------------------------------
const nvims = [];
async function startNvim(name, key, opts) {
	const sock = path.join(tmp, `${name}.sock`);
	const ntmp = path.join(tmp, `nvimtmp-${name}`);
	fs.mkdirSync(ntmp, { recursive: true });
	const p = spawn('nvim', ['--headless', '--clean', '-n', '-i', 'NONE', '--listen', sock,
		'--cmd', `set rtp^=${REPO}`, '--cmd', 'runtime plugin/codeshow.lua', '-c', `luafile ${REPO}/test/e2e/rpc.lua`, '-c', `luafile ${REPO}/test/e2e/rt_driver.lua`],
	{ cwd: proj, stdio: ['ignore', 'ignore', 'pipe'], env: { ...process.env, CODESHOW_KEY: key, XDG_CONFIG_HOME: xdg, XDG_STATE_HOME: path.join(tmp, 'state-' + name), TMPDIR: ntmp } });
	let err = '';
	p.stderr.on('data', d => { err += d; });
	nvims.push(p);
	await until(async () => fs.existsSync(sock), 10000, 50);
	const nv = {
		name, stderr: () => err,
		async call(fn, args = {}) {
			const b64 = Buffer.from(JSON.stringify(args)).toString('base64');
			const { stdout } = await run('nvim', ['--server', sock, '--remote-expr', `v:lua.CS_T.call('${fn}','${b64}')`], { timeout: 30000 });
			const res = JSON.parse(stdout);
			if (!res.ok) { throw new Error(`${name}.${fn}: ${res.err}`); }
			return res.r;
		},
		status() { return nv.call('status'); },
		async synced() { const s = await nv.status(); return s.state === 'connected' && s.queued === 0 && s.in_flight === 0; },
	};
	await nv.call('setup', { opts: { server: SERVER, rescan_interval: 0, copy_link_on_start: false, use_config_file: false, ...opts } });
	return nv;
}

// ---- go ------------------------------------------------------------------------------------------------
let browser;
const cleanup = async () => {
	for (const p of nvims) { try { p.kill('SIGKILL'); } catch { } }
	try { await browser?.close(); } catch { }
	try { caddy?.kill('SIGKILL'); } catch { }
	try { server?.kill('SIGKILL'); } catch { }
};
try {
	check('server starts', await startServer());
	if (MODE === 'caddy') {
		check('caddy starts with deploy/site/Caddyfile', await startCaddy());
	}
	await until(async () => fs.existsSync(path.join(data, 'initial-key')), 5000);
	const key = fs.readFileSync(path.join(data, 'initial-key'), 'utf8').trim();
	const nv = await startNvim('A', key, { binary: bin });
	await nv.call('start', { dir: proj, file: 'main.go' });
	check('Neovim: live', await until(() => nv.synced(), 20000));
	check('Neovim: the agent is on the WebSocket', await until(async () => (await nv.status()).live === 'ws', 10000), JSON.stringify((await nv.status()).live));
	const st = await nv.status();
	const sid = st.session;
	check('the live link is under the public URL', st.live_link === `${PUBLIC}#live=${sid}`, st.live_link);

	browser = await chromium.launch();
	const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
	const page = await ctx.newPage();
	const consoleErrors = [];
	// The outage makes the browser log refused connections itself; anything else is an error.
	page.on('console', m => { if (m.type() === 'error' && !/ERR_CONNECTION_REFUSED|status of 50[234]/.test(m.text())) { consoleErrors.push(m.text()); } });
	await page.goto(`${PUBLIC}#live=${sid}`);
	check('viewer: live over the WebSocket', await until(async () => (await page.getAttribute('#app', 'data-transport')) === 'ws', 15000),
		await page.getAttribute('#app', 'data-transport'));
	check('viewer: follows the streamer into main.go', await until(async () => (await page.getAttribute('#app', 'data-active')) === 'main.go', 10000));
	// The page records, with its own clock (Date.now, the same wall clock as Neovim's), when each
	// awaited text or cursor appears in the DOM.
	await page.evaluate(() => {
		const w = window;
		w.__want = new Map(); // marker → null | ms
		w.__cur = new Map(); // "file:line:col" → ms
		const app = document.querySelector('#app');
		const look = () => {
			const now = Date.now();
			const txt = document.querySelector('.dv-active-group .cs-pane .cm-content, .cs-pane .cm-content')?.textContent || '';
			for (const [m, t] of w.__want) {
				if (t === null && txt.includes(m)) { w.__want.set(m, now); }
			}
			const c = app.dataset.cursor;
			if (c && w.__cur.has(c) && w.__cur.get(c) === null) { w.__cur.set(c, now); }
		};
		new MutationObserver(look).observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ['data-cursor'] });
		w.__look = look;
	});
	const want = m => page.evaluate(m => window.__want.set(m, null), m);
	const seenAt = m => page.evaluate(m => window.__want.get(m), m);
	const wantCur = c => page.evaluate(c => window.__cur.set(c, null), c);
	const curAt = c => page.evaluate(c => window.__cur.get(c), c);

	// ---- typing latency -------------------------------------------------------------------------------
	await nv.call('goto', { file: 'main.go', line: 6 });
	await nv.call('insert_start', { line: 6 });
	const lat = [];
	for (let i = 0; i < SAMPLES; i++) {
		const marker = `k${i}x${crypto.randomBytes(2).toString('hex')}`;
		await want(marker);
		const r = await nv.call('type', { text: ` ${marker}` });
		const ok = await until(async () => (await seenAt(marker)) !== null, 5000, 10);
		if (!ok) { lat.push(5000); continue; }
		lat.push((await seenAt(marker)) - r.at);
		await sleep(20 + Math.random() * 180); // keystrokes at varied pace: leading edge and coalesced
	}
	measures.typing_ms = stats(lat);
	check(`typed text appears in the viewer within 300 ms (p95 of ${SAMPLES})`, measures.typing_ms.p95 <= 300, JSON.stringify(measures.typing_ms));
	check('viewer: the tab says unsaved', await until(async () => (await page.getAttribute('#app', 'data-unsaved')) === 'main.go', 3000) &&
		await page.locator('.cs-dtab.cs-unsaved').count() > 0);
	check('viewer: the pane says unsaved (not verified until saved)', await page.locator('.cs-pane[data-unsaved="true"] .cs-unsaved-note:not([hidden])').count() > 0);
	await nv.call('insert_stop');

	// ---- cursor latency -------------------------------------------------------------------------------
	const clat = [];
	for (let i = 0; i < SAMPLES; i++) {
		const line = 10 + (i % 60);
		const col = 1 + (i % 5);
		const target = `main.go:${line}:${col}`;
		await wantCur(target);
		const r = await nv.call('move', { line, col });
		const ok = await until(async () => (await curAt(target)) !== null, 5000, 10);
		clat.push(ok ? (await curAt(target)) - r.at : 5000);
		await sleep(20 + Math.random() * 120);
	}
	measures.cursor_ms = stats(clat);
	check(`cursor moves appear in the viewer within 200 ms (p95 of ${SAMPLES})`, measures.cursor_ms.p95 <= 200, JSON.stringify(measures.cursor_ms));
	check('viewer: a caret is drawn', await page.locator('.cs-caret').count() > 0);
	await nv.call('select', { from: 12, to: 14 });
	check('viewer: the visual selection is shown', await until(async () => (await page.getAttribute('#app', 'data-sel')) === '12:1-14:1' && await page.locator('.cs-sel').count() > 0, 3000),
		await page.getAttribute('#app', 'data-sel'));
	await nv.call('exec', { cmd: 'execute "normal! \\<Esc>"' });

	// ---- follow: scrolling away pauses; one click resumes ------------------------------------------------
	await page.mouse.move(700, 450);
	await page.mouse.wheel(0, 600);
	check('viewer: scrolling away pauses following', await until(async () => (await page.getAttribute('#app', 'data-following')) === 'false', 3000));
	await page.locator('.cs-follow').first().click();
	check('viewer: one click resumes following', await until(async () => (await page.getAttribute('#app', 'data-following')) === 'true', 3000));

	// ---- save: the saved content is the file's version; the snapshot still verifies -------------------------
	const w = await nv.call('write');
	check('save: the unsaved mark goes once the save is shared', await until(async () => (await page.getAttribute('#app', 'data-unsaved')) === '', 5000));
	check('Neovim: synced after :w', await until(() => nv.synced(), 10000));
	const lj = await (await fetch(`${PUBLIC}live/${sid}/live.json`)).json();
	const mb = Buffer.from(await (await fetch(`${PUBLIC}snapshots/${lj.manifest}/manifest.json`)).arrayBuffer());
	const man = JSON.parse(mb);
	const saved = fs.readFileSync(path.join(proj, 'main.go'));
	const entry = man.files.find(f => f.path === 'main.go');
	check('save: manifest sha256 matches its hash', crypto.createHash('sha256').update(mb).digest('hex') === lj.manifest);
	check('save: the manifest has the saved bytes (sha256)', entry && entry.sha256 === crypto.createHash('sha256').update(saved).digest('hex'), w.lines);
	const blob = Buffer.from(await (await fetch(`${PUBLIC}snapshots/${lj.manifest}/blobs/${entry.sha256}`)).arrayBuffer());
	check('save: the blob verifies and is the saved file', blob.equals(saved));
	check('viewer: no verification error', (await page.locator('.cs-badge-error').count()) === 0);
	const buffersAfter = await (await fetch(`${PUBLIC}live/${sid}/buffers.json`)).json();
	check('save: no unsaved buffer left on the server', Object.keys(buffersAfter.buffers || {}).length === 0, JSON.stringify(buffersAfter).slice(0, 100));

	// ---- a typed token is held back, never reaches the server ------------------------------------------------
	const token = 'ghp_' + crypto.randomBytes(18).toString('base64').replace(/[^A-Za-z0-9]/g, 'q').slice(0, 36).padEnd(36, 'Z');
	await nv.call('edit', { file: 'config.py' });
	check('viewer: follows into config.py', await until(async () => (await page.getAttribute('#app', 'data-active')) === 'config.py', 5000));
	await nv.call('insert_start', { line: 2 });
	const before = `SAFE_${crypto.randomBytes(3).toString('hex')}`;
	await want(before);
	await nv.call('type', { text: ` # ${before}` });
	check('typing in config.py is live', await until(async () => (await seenAt(before)) !== null, 3000));
	await nv.call('type_line', { text: `TOKEN = "${token}"` });
	check('Neovim says the typing is held back (file:line + kind, no value)', await until(async () => {
		const ms = await nv.call('messages');
		return ms.some(m => m.msg.includes('held back your typing in config.py: line 3 looks like a GitHub token'));
	}, 5000));
	const after = `AFTER_${crypto.randomBytes(3).toString('hex')}`;
	await nv.call('type_line', { text: `X = "${after}"` });
	await sleep(1500);
	const pageText = await page.content();
	check('viewer never shows the token (nor typing after it)', !pageText.includes(token) && !pageText.includes(after));
	check('viewer: config.py shows the saved version again', !pageText.includes(before) && (await page.getAttribute('#app', 'data-unsaved')) === '');
	check('Neovim: the token is never in its messages', !(await nv.call('messages')).some(m => m.msg.includes(token)));
	await nv.call('insert_stop');
	await nv.call('exec', { cmd: 'undo' }); // keep the file without the token
	await nv.call('exec', { cmd: 'silent! %s/^TOKEN = .*$//' });
	await sleep(500);

	// ---- the network goes away and comes back (caddy: the proxy stops; direct: the server restarts) --------
	await nv.call('edit', { file: 'main.go' });
	await until(async () => (await page.getAttribute('#app', 'data-active')) === 'main.go', 5000);
	if (MODE === 'caddy') { await stopCaddy(); } else { await new Promise(r => { server.once('exit', r); server.kill('SIGKILL'); }); }
	check('viewer notices the outage', await until(async () => ['reconnecting', 'connecting'].includes(await page.getAttribute('#app', 'data-connection')), 15000),
		await page.getAttribute('#app', 'data-connection'));
	await nv.call('insert_start', { line: 3 });
	const offline = `OFFLINE_${crypto.randomBytes(3).toString('hex')}`;
	await want(offline);
	await nv.call('type', { text: ` // ${offline}` });
	await nv.call('insert_stop');
	const savedOffline = `SAVED_OFFLINE_${crypto.randomBytes(3).toString('hex')}`;
	await nv.call('append_write', { text: `// ${savedOffline}` });
	await sleep(5000); // long enough for the viewer's WebSocket to fail to open several times
	const sOff = await nv.status();
	check('Neovim queues while offline (no stutter, no error)', sOff.queued > 0 && sOff.state !== 'error', JSON.stringify({ state: sOff.state, queued: sOff.queued, live: sOff.live }));
	const back = Date.now();
	if (MODE === 'caddy') { await startCaddy(); } else { await startServer(); }
	await want(savedOffline);
	check('after the outage: the saved change reaches the viewer', await until(async () => (await seenAt(savedOffline)) !== null, 30000), `${Date.now() - back} ms`);
	measures.recover_ms = Date.now() - back;
	check('after the outage: the viewer is live on the WebSocket again', await until(async () => (await page.getAttribute('#app', 'data-transport')) === 'ws' && (await page.getAttribute('#app', 'data-connection')) === 'live', 20000));
	check('after the outage: the agent is on the WebSocket again', await until(async () => (await nv.status()).live === 'ws', 20000));
	await nv.call('insert_start', { line: 4 });
	const again = `AGAIN_${crypto.randomBytes(3).toString('hex')}`;
	await want(again);
	await nv.call('type', { text: ` // ${again}` });
	check('after the outage: typing is live again', await until(async () => (await seenAt(again)) !== null, 5000));
	await nv.call('insert_stop');
	await nv.call('write');

	// ---- long-poll fallback (a viewer that cannot open the WebSocket) ----------------------------------------
	const pollPage = await ctx.newPage();
	await pollPage.goto(`${PUBLIC}?transport=poll#live=${sid}`);
	check('poll viewer: live over long-polls', await until(async () => (await pollPage.getAttribute('#app', 'data-transport')) === 'poll' && (await pollPage.getAttribute('#app', 'data-connection')) === 'live', 15000));
	await until(async () => (await pollPage.getAttribute('#app', 'data-active')) === 'main.go', 5000);
	await nv.call('insert_start', { line: 5 });
	const polled = `POLL_${crypto.randomBytes(3).toString('hex')}`;
	const tp = Date.now();
	await nv.call('type', { text: ` // ${polled}` });
	check('poll viewer: unsaved typing arrives (buffers.json)', await until(async () => (await pollPage.content()).includes(polled), 5000), `${Date.now() - tp} ms`);
	measures.poll_typing_ms = Date.now() - tp;
	await nv.call('insert_stop');
	await nv.call('write');
	await pollPage.close();

	// ---- stutter: typing fast in a big file -----------------------------------------------------------------
	await nv.call('edit', { file: 'big.txt' });
	await nv.call('monitor_reset');
	const fast = await nv.call('type_fast', { n: 400, every: 8, line: 10000 });
	await until(async () => (await nv.call('type_fast_done')).done, 20000, 100);
	const mon = await nv.call('monitor');
	measures.big_file_typing = { chars: 400, ...mon, ...(await nv.call('type_fast_done')) };
	check('no stutter: max event-loop gap typing fast in a 20 000-line file < 50 ms', mon.max_gap_ms < 50, JSON.stringify(mon));
	await nv.call('exec', { cmd: 'silent! edit!' });

	// ---- a Neovim without the codeshow program: today's HTTP path ---------------------------------------------
	await nv.call('stop');
	await until(async () => (await nv.status()).state === 'ended', 10000);
	const proj2 = path.join(tmp, 'project2');
	fs.mkdirSync(proj2);
	fs.writeFileSync(path.join(proj2, 'app.go'), 'package app\n\nfunc A() {}\n');
	const nv2 = await startNvim('B', key, { binary: path.join(tmp, 'no-such-codeshow') });
	await nv2.call('start', { dir: proj2, file: 'app.go' });
	check('plugin only: live over curl', await until(() => nv2.synced(), 20000));
	const st2 = await nv2.status();
	check('plugin only: no agent, no live typing', !st2.live, JSON.stringify(st2.live));
	const page2 = await ctx.newPage();
	await page2.goto(`${PUBLIC}#live=${st2.session}`);
	await until(async () => (await page2.getAttribute('#app', 'data-active')) === 'app.go', 10000);
	const http1 = `HTTP_${crypto.randomBytes(3).toString('hex')}`;
	await nv2.call('append_write', { text: `// ${http1}` });
	check('plugin only: a save reaches the viewer', await until(async () => (await page2.content()).includes(http1), 10000));
	await nv2.call('move', { line: 2, col: 1 });
	check('plugin only: the cursor reaches the viewer (curl)', await until(async () => (await page2.getAttribute('#app', 'data-cursor')) === 'app.go:2:1', 5000),
		await page2.getAttribute('#app', 'data-cursor'));
	await nv2.call('insert_start', { line: 3 });
	const unsaved2 = `UNSAVED2_${crypto.randomBytes(3).toString('hex')}`;
	await nv2.call('type', { text: unsaved2 });
	await sleep(1000);
	check('plugin only: unsaved typing is not shown', !(await page2.content()).includes(unsaved2));
	await nv2.call('insert_stop');
	await nv2.call('stop');

	// ---- the token never reached the server --------------------------------------------------------------------
	const grep = (dir, needle) => {
		const hits = [];
		const walk = d => {
			for (const e of fs.readdirSync(d, { withFileTypes: true })) {
				const p = path.join(d, e.name);
				if (e.isDirectory()) { walk(p); } else if (fs.readFileSync(p).includes(needle)) { hits.push(path.relative(tmp, p)); }
			}
		};
		walk(dir);
		return hits;
	};
	check('server data: no token (searched every file)', grep(data, token).length === 0, grep(data, token).join(','));
	check('server data: the search works (the saved offline marker is there)', grep(data, savedOffline).length > 0);
	check('server log: no token, no key', !serverLog.includes(token) && !serverLog.includes(key) && !caddyLog.includes(token));
	check('Neovim temp, state: no token', grep(path.join(tmp, 'nvimtmp-A'), token).length === 0 && grep(path.join(tmp, 'state-A'), token).length === 0);
	check('viewer: no console errors', consoleErrors.length === 0, consoleErrors.join(' | ').slice(0, 300));
} catch (err) {
	check('no exception', false, err.stack || String(err));
} finally {
	await cleanup();
}
const failed = results.filter(r => !r.ok);
const out = path.join(REPO, `docs/screens/realtime-${MODE}-results.json`);
fs.writeFileSync(out, JSON.stringify({ mode: MODE, passed: results.length - failed.length, total: results.length, measures, results }, null, 1) + '\n');
console.log(`\n${results.length - failed.length}/${results.length} passed (${MODE}); measures: ${JSON.stringify(measures)}`);
process.exit(failed.length ? 1 : 0);
