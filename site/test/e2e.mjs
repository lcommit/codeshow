#!/usr/bin/env node
// Browser test of the landing page (site/dist, from scripts/build-site.sh), served Pages-style under
// a sub-path by viewer/test/serve.mjs. Desktop Chromium, Firefox and WebKit; iPhone SE, iPhone 13
// (WebKit) and Pixel 7 (Chromium). Checks: renders, no console errors, zero requests off the site's
// own origin and sub-path, the embedded viewer loads and verifies the sample (and refuses a
// tampered copy), install tabs by keyboard, old fragment links forward to view/, reduced motion,
// no horizontal scroll (also at 320 px), focus styles, headings, axe-core (WCAG 2 AA, real
// contrast), page weight.
//
//   node site/test/e2e.mjs [project …]
// Env: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright), AXE (path to axe.min.js,
//      default ~/.cache/codeshow-landing/lh/node_modules/axe-core/axe.min.js), PORT (default 8480).
// Writes docs/screens/landing-results.json (full runs) and docs/screens/landing-*.png.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const DIST = path.join(REPO, 'site/dist');
const SCREENS = path.join(REPO, 'docs/screens');
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium, firefox, webkit, devices } = createRequire(path.join(PW, 'package.json'))('playwright');
const AXE = process.env.AXE || path.join(os.homedir(), '.cache/codeshow-landing/lh/node_modules/axe-core/axe.min.js');
const PORT = Number(process.env.PORT || 8480);
const PREFIX = 'codeshow';
// Where the built page forwards old /#s=… and /#live=… links ("forwardTo" in the site config).
const FORWARD_TO = /location\.replace\("([a-z0-9-]+\/)"\+h\)/.exec(fs.readFileSync(path.join(DIST, 'index.html'), 'utf8'))?.[1] || 'view/';
const ORIGIN = `http://127.0.0.1:${PORT}`;
const BASE = `${ORIGIN}/${PREFIX}/`;

if (!fs.existsSync(path.join(DIST, 'index.html'))) {
	console.error('site/dist is missing: run scripts/build-site.sh first');
	process.exit(2);
}
const SAMPLE = fs.readdirSync(path.join(DIST, 'snapshots'))[0];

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
// WebKit's screenshot code injects a <style> into the page, which the page's CSP refuses and logs.
// That one message, logged while a screenshot is being taken, is the test's own doing.
const shooting = [];
const byScreenshot = e => /^Refused to apply a stylesheet/.test(e.text) && shooting.some(([a, b]) => e.at >= a && e.at <= (b || Infinity) + 500);
async function shot(page, name, opts = {}) {
	const span = [Date.now(), 0];
	shooting.push(span);
	try {
		await shot1(page, name, opts);
	} finally {
		span[1] = Date.now();
	}
}
async function shot1(page, name, opts) {
	const f = `landing-${name}.png`;
	await page.screenshot({ path: path.join(SCREENS, f), caret: 'initial', ...opts }); // caret 'hide' injects a <style> the page's CSP (rightly) refuses
	shots.push(f);
}

// ---- Pages-like servers -------------------------------------------------------------------------------
const servers = [];
async function serve(dir, port, prefix) {
	const p = spawn(process.execPath, [path.join(REPO, 'viewer/test/serve.mjs'), dir, String(port), prefix], { stdio: 'ignore' });
	servers.push(p);
	await until(async () => (await fetch(`http://127.0.0.1:${port}/${prefix}/`)).ok, 5000);
}
process.on('exit', () => servers.forEach(s => { try { s.kill(); } catch { } }));
await serve(DIST, PORT, PREFIX);

// ---- per-browser checks ---------------------------------------------------------------------------------
const PROJECTS = [
	{ name: 'desktop-chromium', type: chromium, ctx: { viewport: { width: 1280, height: 800 } } },
	{ name: 'desktop-firefox', type: firefox, ctx: { viewport: { width: 1280, height: 800 } } },
	{ name: 'desktop-webkit', type: webkit, ctx: { viewport: { width: 1280, height: 800 } } },
	{ name: 'iphone-se', type: webkit, ctx: devices['iPhone SE'] },
	{ name: 'iphone-13', type: webkit, ctx: devices['iPhone 13'] },
	{ name: 'pixel-7', type: chromium, ctx: devices['Pixel 7'] },
];
const only = process.argv.slice(2);

// Watches every request (the page and its frames) and every console error of a context.
function watch(ctx, page) {
	const w = { reqs: [], all: [], get errs() { return this.all.filter(e => !byScreenshot(e)).map(e => e.text); }, set errs(v) { this.all = v.map(text => ({ text, at: 0 })); } };
	ctx.on('request', r => w.reqs.push(r.url()));
	page.on('console', m => { if (m.type() === 'error') { w.all.push({ text: m.text(), at: Date.now() }); } });
	page.on('pageerror', e => w.all.push({ text: String(e), at: Date.now() }));
	return w;
}
const offSite = (w, base = BASE) => w.reqs.filter(u => !u.startsWith(base) && !u.startsWith('data:') && !u.startsWith('blob:') && u !== 'about:blank');
const noHScroll = page => page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth && document.body.scrollWidth <= window.innerWidth);

async function viewerFrame(page) {
	await page.locator('#demo').scrollIntoViewIfNeeded();
	if (!await until(async () => page.frames().some(f => f.url().includes('/view/#s=')), 8000)) {
		return undefined;
	}
	return page.frames().find(f => f.url().includes('/view/#s='));
}

async function runProject(P) {
	const tag = `[${P.name}]`;
	const browser = await P.type.launch();
	const ctx = await browser.newContext({ ...P.ctx });
	const page = await ctx.newPage();
	const w = watch(ctx, page);
	const t0 = Date.now();
	await page.goto(BASE, { waitUntil: 'load' });
	measures[`${P.name} load event (ms, local)`] = Date.now() - t0;
	check(`${tag} renders the hero`, await page.locator('h1').isVisible() && (await page.textContent('h1')).includes('browse your code'));
	check(`${tag} no horizontal scroll`, await noHScroll(page), await page.evaluate(() => `${document.documentElement.scrollWidth} > ${innerWidth}`));
	const heads = await page.evaluate(() => [...document.querySelectorAll('h1,h2,h3')].map(h => Number(h.tagName[1])));
	check(`${tag} one h1, no skipped heading levels`, heads.filter(h => h === 1).length === 1 && heads.every((h, i) => i === 0 || h <= heads[i - 1] + 1), heads.join(''));
	check(`${tag} every image has alt text`, await page.evaluate(() => [...document.images].every(i => i.hasAttribute('alt'))));
	// Honest wording (D150): no blanket "secrets never leave" claim; the go-live question is shown.
	const claims = await page.evaluate(() => ({
		body: document.body.textContent,
		meta: [...document.querySelectorAll('meta[name="description"], meta[property="og:description"], meta[name="twitter:description"]')].map(m => m.content).join(' | '),
		lead: document.querySelector('.lead')?.textContent || '',
		prompt: [...document.querySelectorAll('.tokens pre.frame')].map(e => e.textContent).join(''),
	}));
	check(`${tag} no "secrets never leave your machine" claim anywhere`, !/secrets never leave/i.test(claims.body + claims.meta), claims.meta);
	check(`${tag} hero says what is true (secret files stay; warns before a token goes live)`, /Ignored files and secret files never leave your machine/.test(claims.lead) && /warns you before a token in your code goes live/.test(claims.lead), claims.lead);
	check(`${tag} "Never shared" shows the go-live question and its limits`, claims.prompt.startsWith('ARE YOU SURE YOU WANT TO GO LIVE?') && /config\.py:3  OpenAI API key/.test(claims.prompt)
		&& /Go live without these files/.test(claims.prompt) && /a file git tracks is shared even if/.test(claims.body) && /token format it doesn't know/.test(claims.body), claims.prompt.slice(0, 80));
	// Step 4½ (D174): find a link again, with the real output, between "Share the link" and "Archive".
	const half = await page.evaluate(() => {
		const ids = [...document.querySelectorAll('.steps > .step')].map(s => s.id);
		const s = document.getElementById('find-link');
		return { ids, n: s?.querySelector('.step-n')?.textContent, h: s?.querySelector('h3')?.textContent, text: s?.textContent || '',
			nvim: s?.querySelector('pre.nvim-lines')?.textContent || '', cli: s?.querySelector('pre.frame')?.textContent || '' };
	});
	check(`${tag} step 4½ "Find it again" sits between "Share the link" and "Archive"`, half.n === '4½' && half.h === 'Find it again'
		&& half.ids.indexOf('find-link') === half.ids.indexOf('go-live') + 1 && half.ids.indexOf('archive') === half.ids.indexOf('find-link') + 1, half.ids.join(','));
	check(`${tag} step 4½ shows :Codeshow link, :Codeshow history and codeshow history (real output)`, /^:Codeshow link\ncodeshow: https:\/\/codeshow\.example\.com\/#s=[0-9a-f]{6}… \(copied via pbcopy\) — raytracer, /.test(half.nvim)
		&& /:Codeshow history\n/.test(half.nvim) && /live now/.test(half.nvim) && /throwaway — deleted\s+\(the code is gone\)/.test(half.nvim)
		&& /^\$ codeshow history\n/.test(half.cli) && /snapshot\s+https:\/\/codeshow\.example\.com\/#s=/.test(half.cli) && !/127\.0\.0\.1/.test(half.nvim + half.cli), half.nvim.slice(0, 160));
	check(`${tag} step 4 says quitting Neovim does not end the share`, /Quit Neovim whenever you like; reopen it in that project and the share picks up where it left off, same link\. Only :Codeshow stop ends it \(a session started without a key ends when Neovim quits\)\./.test(claims.body));
	await shot(page, `${P.name}-top`);

	// The Neovim mock animates when motion is allowed.
	const states = new Set();
	await until(async () => { states.add(await page.getAttribute('#term', 'data-state')); return states.has('live') || states.has('done') && states.has('typing'); }, 9000, 50);
	check(`${tag} Neovim mock animates (typing → live)`, states.has('typing') && (states.has('live') || states.has('done')), [...states].join(','));
	// …then live typing: the edit in Neovim shows up in the viewer strip below it.
	const mirrored = await until(async () => page.evaluate(() => {
		const [ed, mi] = document.querySelectorAll('#term .live-typed');
		return document.getElementById('term').dataset.edit === 'typing' && mi.textContent.length > 0 && ed.textContent.startsWith(mi.textContent);
	}), 15000, 50);
	check(`${tag} Neovim mock: typing appears in the viewer strip (unsaved)`, mirrored && await page.locator('#term .term-mirror .mirror-dot').isVisible());

	// Install tabs by keyboard (a config with "installCmd" shows one command instead of tabs).
	await page.locator('#install').scrollIntoViewIfNeeded();
	const hasTabs = await page.$('#tab-brew') !== null;
	if (!hasTabs) {
		const one = await page.evaluate(() => document.querySelector('#install .cmd code')?.textContent || '');
		check(`${tag} one install command (installCmd config)`, /install\.sh/.test(one), one);
	} else {
	await page.focus('#tab-brew');
	const sel = () => page.evaluate(() => {
		const t = document.querySelector('#install [role="tab"][aria-selected="true"]');
		const visible = [...document.querySelectorAll('#install [role="tabpanel"]')].filter(p => !p.hidden).map(p => p.id);
		return `${t.id}|${document.activeElement.id}|${visible.join(',')}`;
	});
	const seq = [];
	for (const key of ['ArrowRight', 'ArrowRight', 'ArrowRight', 'End', 'Home', 'ArrowLeft']) {
		await page.keyboard.press(key);
		seq.push(await sel());
	}
	check(`${tag} install tabs work by keyboard (arrows, Home, End; focus follows; one panel shown)`, seq.join(' ') === [
		'tab-apt|tab-apt|pane-apt', 'tab-dnf|tab-dnf|pane-dnf', 'tab-brew|tab-brew|pane-brew', 'tab-dnf|tab-dnf|pane-dnf', 'tab-brew|tab-brew|pane-brew', 'tab-dnf|tab-dnf|pane-dnf',
	].join(' '), seq.join(' '));
	await page.keyboard.press('Tab');
	check(`${tag} Tab from the tab list moves into the shown panel`, await page.evaluate(() => document.activeElement.id === 'pane-dnf' || document.activeElement.closest('#pane-dnf') !== null), await page.evaluate(() => document.activeElement.id || document.activeElement.className));
	const aptCmd = await page.evaluate(() => document.querySelector('#pane-apt code').textContent);
	check(`${tag} install commands are the README's`, fs.readFileSync(path.join(REPO, 'README.md'), 'utf8').includes(aptCmd.split('<')[0]) && aptCmd.startsWith('sudo apt install ./codeshow_'), aptCmd);
	}

	// The embedded viewer: loads when scrolled into view, then verifies the sample snapshot.
	const frame = await viewerFrame(page);
	let badge = '';
	let readme = false;
	if (frame) {
		await until(async () => { badge = (await frame.textContent('.cs-badge').catch(() => '')) || ''; return /verified/.test(badge); }, 15000);
		readme = await until(async () => (await frame.evaluate(() => document.querySelector('.cm-content')?.textContent || '')).includes('frozen codeshow snapshot'), 10000);
	}
	check(`${tag} embedded viewer loads the sample and verifies it`, frame && /verified/.test(badge) && readme, badge);
	if (frame) {
		// open a file through the viewer's own UI: its blob is checked against the manifest too
		const phone = await frame.locator('.cs-menu').isVisible().catch(() => false);
		if (phone) {
			await frame.click('.cs-menu');
		}
		const filter = frame.locator(phone ? '.cs-drawer .cs-filter' : '.cs-explorer .cs-filter');
		await filter.fill('filter.go');
		await frame.locator('.cs-row.cs-file[data-path="internal/chat/filter.go"]').first().click();
		const opened = await until(async () => (await frame.evaluate(() => [...document.querySelectorAll('.cm-content')].map(e => e.textContent).join('\n'))).includes('func (f *Filter) Allowed'), 10000);
		check(`${tag} a file opened in the embedded viewer shows (verified blob)`, opened);
		check(`${tag} the viewer read the sample from ../snapshots/ (site root)`, w.reqs.some(u => u === `${BASE}snapshots/${SAMPLE}/manifest.json`), w.reqs.filter(u => u.includes('manifest')).join(' '));
		await page.locator('#demo').scrollIntoViewIfNeeded();
		await sleep(400);
		await shot(page, `${P.name}-demo`);
	}
	// The example comment link (D216): the comments in place, the file verified, the link's
	// payload never sent anywhere (the fragment).
	{
		await page.locator('#cdemo').scrollIntoViewIfNeeded();
		const ok = await until(async () => page.frames().some(f => f.url().includes('/view/#c=')), 8000);
		const cf = ok && page.frames().find(f => f.url().includes('/view/#c='));
		let st = {};
		if (cf) {
			await until(async () => { st = await cf.evaluate(() => ({ ...document.getElementById('app').dataset, notes: document.querySelectorAll('.cs-note').length, banner: document.querySelector('.cs-cbanner')?.textContent || '' })); return st.status === 'verified' && st.notes > 0; }, 15000);
		}
		check(`${tag} the example comment link shows 3 comments, the first file verified`, cf && st.status === 'verified' && st.count === '3' && st.notes === 2 &&
			st.banner === 'Comments by sam_from_chat (name not verified) · written by a viewer', JSON.stringify(st));
		const payload = cf ? new URL(cf.url()).hash.slice(3) : 'none';
		check(`${tag} no request carries the comment link's payload`, payload.length > 100 && !w.reqs.some(u => u.includes(payload.slice(0, 40))), `${payload.length} chars`);
		await sleep(300);
		await shot(page, `${P.name}-comments`);
	}
	await page.locator('#setup').scrollIntoViewIfNeeded();
	await sleep(300);
	await shot(page, `${P.name}-setup`);
	check(`${tag} no horizontal scroll after the viewer loaded`, await noHScroll(page));
	check(`${tag} no console errors`, w.errs.length === 0, w.errs.join(' | '));
	check(`${tag} zero requests off the site's origin and sub-path`, offSite(w).length === 0 && w.reqs.length > 0, offSite(w).join(' ') || `${w.reqs.length} requests, all under ${BASE}`);
	if (P.name === 'desktop-chromium' || P.name === 'iphone-se') {
		await page.evaluate(() => window.scrollTo(0, 0));
		await sleep(300);
		await shot(page, `${P.name}-full`, { fullPage: true });
	}
	await ctx.close();

	// Old links: /#s=<hash> and /#live=<id> open the viewer in view/; anchors stay on the page. A
	// config that forwards elsewhere ("forwardTo": "session/", a codeshow server behind the same
	// host) is checked for the move only: this static server has no viewer there.
	for (const [label, hash, expect] of FORWARD_TO !== 'view/' ? [['#s=', `#s=${SAMPLE}`, null], ['#live=', '#live=abcdefghijklmnop', null]] : [
		['#s=', `#s=${SAMPLE}`, async p => /verified/.test(await p.textContent('.cs-badge').catch(() => ''))],
		['#live=', '#live=abcdefghijklmnop', async p => /code session has ended/.test(await p.textContent('body'))],
	]) {
		const c = await browser.newContext({ ...P.ctx });
		const p = await c.newPage();
		const ww = watch(c, p);
		await p.goto(`${BASE}${hash}`);
		const moved = await until(async () => p.url() === `${BASE}${FORWARD_TO}${hash}`, 8000);
		if (!expect) {
			check(`${tag} old link /${label}… forwards to ${FORWARD_TO}`, moved, p.url());
			await c.close();
			continue;
		}
		const shown = moved && await until(() => expect(p), 12000);
		check(`${tag} old link /${label}… forwards to view/ and opens the viewer`, moved && shown, p.url());
		if (label === '#live=') {
			ww.errs = ww.errs.filter(e => !/404|Not Found|Failed to load resource/i.test(e)); // the static site has no live sessions: the ended page (a 404 is gone)
		}
		check(`${tag} forwarded ${label} link: no console errors, nothing off-site`, ww.errs.length === 0 && offSite(ww).length === 0, ww.errs.join(' | ') + offSite(ww).join(' '));
		await c.close();
	}
	{
		const c = await browser.newContext({ ...P.ctx });
		const p = await c.newPage();
		await p.goto(`${BASE}#install`);
		await sleep(600);
		check(`${tag} a page anchor (#install) is not forwarded`, p.url() === `${BASE}#install`, p.url());
		await c.close();
	}

	// Reduced motion: the final frame at once, nothing animating.
	{
		const c = await browser.newContext({ ...P.ctx, reducedMotion: 'reduce' });
		const p = await c.newPage();
		await p.goto(BASE);
		await sleep(1500);
		const st = await p.evaluate(() => ({
			state: document.getElementById('term').dataset.state,
			typed: document.querySelector('#term .typed').textContent,
			running: document.getAnimations().filter(a => a.playState === 'running').length,
			smooth: getComputedStyle(document.documentElement).scrollBehavior,
			replay: !document.querySelector('#term .replay').hidden,
			mirror: document.querySelector('#term .term-mirror code').textContent,
		}));
		check(`${tag} reduced motion: final frame at once, no running animations, no smooth scrolling, no Replay button`, st.state === 'done' && st.typed === ':Codeshow start' && st.mirror.endsWith('&& !f.muted') && st.running === 0 && st.smooth === 'auto' && !st.replay, JSON.stringify(st));
		await c.close();
	}
	await browser.close();
}

// ---- once: focus, axe, 320 px, sub-path, tampered sample, weight ------------------------------------------
async function extras() {
	const browser = await chromium.launch();
	// Keyboard focus: skip link first and visible; focus rings on links and buttons.
	{
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const page = await ctx.newPage();
		await page.goto(BASE);
		await page.keyboard.press('Tab');
		const skip = await page.evaluate(() => { const e = document.activeElement; const r = e.getBoundingClientRect(); return { cls: e.className, top: r.top, visible: r.top >= 0 && r.bottom <= innerHeight }; });
		check('[extras] first Tab: the skip link, visible', skip.cls === 'skip' && skip.visible, JSON.stringify(skip));
		await page.keyboard.press('Enter');
		await sleep(200);
		check('[extras] skip link moves to main', page.url().endsWith('#main'));
		const rings = [];
		for (let i = 0; i < 8; i++) {
			await page.keyboard.press('Tab');
			rings.push(await page.evaluate(() => { const s = getComputedStyle(document.activeElement); return `${document.activeElement.tagName}:${s.outlineStyle}:${s.outlineWidth}`; }));
		}
		check('[extras] keyboard focus is visible (outline on every focused control)', rings.filter(r => !r.startsWith('IFRAME:')).every(r => !/:none:|:0px$/.test(r)), rings.join(' ')); // inside the iframe the viewer draws its own focus
		if (await page.$('#tab-dnf')) {
			await page.locator('#tab-dnf').focus();
			await sleep(150);
			await page.locator('#install').screenshot({ path: path.join(SCREENS, 'landing-focus-tabs.png'), caret: 'initial' });
			shots.push('landing-focus-tabs.png');
		}
		await ctx.close();
	}
	// The whole tab order (review fixes): DOM order, every stop visible, in view, not hidden under
	// the sticky header, with a focus ring; nothing focusable inside aria-hidden; no tab panel as an
	// extra stop. The viewer demo is replaced by an empty page so its own controls are not walked.
	for (const [label, vp] of [['desktop', { width: 1280, height: 800 }], ['320 px', { width: 320, height: 640 }]]) {
		const ctx = await browser.newContext({ viewport: vp, reducedMotion: 'reduce' });
		await ctx.route(/\/view\//, r => r.fulfill({ status: 200, contentType: 'text/html', body: '<!doctype html><title>demo</title>' }));
		const page = await ctx.newPage();
		await page.goto(BASE);
		await sleep(500);
		const stops = [];
		const problems = [];
		for (let i = 0; i < 80; i++) {
			await page.keyboard.press('Tab');
			await sleep(40);
			const r = await page.evaluate(() => {
				const e = document.activeElement;
				if (!e || e === document.body) {
					return null;
				}
				window.__stops ||= [];
				const prev = window.__stops.at(-1);
				window.__stops.push(e);
				const rect = e.getClientRects()[0] || e.getBoundingClientRect();
				const x = Math.min(innerWidth - 1, Math.max(0, rect.left + Math.min(rect.width / 2, 12)));
				const y = Math.min(innerHeight - 1, Math.max(0, rect.top + rect.height / 2));
				const top = document.elementFromPoint(x, y);
				return {
					id: e.id || e.className.toString().split(' ')[0] || e.tagName,
					tag: e.tagName,
					role: e.getAttribute('role'),
					forward: !prev || !!(prev.compareDocumentPosition(e) & Node.DOCUMENT_POSITION_FOLLOWING),
					inView: rect.bottom > 0 && rect.top < innerHeight && rect.width > 0,
					covered: !(top && (top === e || e.contains(top) || top.contains(e))),
					hiddenTree: !!e.closest('[aria-hidden="true"]'),
					// a panel is a stop of its own only when nothing inside it is focusable in every
					// browser (WebKit skips buttons by default: the install panels keep tabindex=0)
					extraPanel: e.getAttribute('role') === 'tabpanel' && !!e.querySelector('[tabindex="0"], a[href]'),
					ring: getComputedStyle(e).outlineStyle !== 'none',
				};
			});
			if (!r) {
				break;
			}
			stops.push(r.id);
			const why = [!r.forward && 'out of order', !r.inView && 'not in view', r.covered && 'covered', r.hiddenTree && 'inside aria-hidden', r.extraPanel && 'extra tab panel stop', r.tag !== 'IFRAME' && !r.ring && 'no focus ring'].filter(Boolean);
			if (why.length) {
				problems.push(`${r.id}: ${why.join(', ')}`);
			}
		}
		const order = ['skip', 'brand', 'btn', ...(stops.some(x => x === 'tab-brew') ? ['tab-brew'] : []), 'copy', 'tab-f-server', 'frame', 'doc-list'].map(k => stops.findIndex(x => x === k || x.startsWith(k)));
		const wantLast = await page.evaluate(() => [...document.querySelectorAll('a[href], button:not([hidden]), [tabindex="0"]')].filter(e => e.offsetParent !== null).at(-1)?.textContent.trim());
		const last = await page.evaluate(() => window.__stops.at(-1)?.textContent.trim());
		check(`[extras] tab order (${label}): ${stops.length} stops in page order, all visible and unobscured with a focus ring, none hidden, ends at "${last}"`, problems.length === 0 && last === wantLast && stops.length > 15, problems.join(' | ') || stops.join(' '));
		await ctx.close();
	}
	// "Load the viewer" by keyboard: focus moves into the viewer (the button it was on is gone).
	{
		const ctx = await browser.newContext({ ...devices['Pixel 7'] });
		await ctx.addInitScript(() => { delete window.IntersectionObserver; }); // no auto-load: only the button
		const page = await ctx.newPage();
		await page.goto(BASE);
		await page.focus('#demo-load');
		await page.keyboard.press('Enter');
		const ok = await until(async () => (await page.evaluate(() => document.activeElement?.tagName)) === 'IFRAME', 3000);
		check('[extras] "Load the viewer" by keyboard: focus moves to the loaded viewer', ok, await page.evaluate(() => document.activeElement?.tagName));
		await ctx.close();
	}
	// Contrast of the terminal-style blocks, which axe leaves "incomplete" (aria-hidden mock, text
	// over overlapping layers): every text colour against its block's solid background, WCAG AA 4.5:1.
	{
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, reducedMotion: 'reduce' });
		const page = await ctx.newPage();
		await page.goto(BASE);
		const low = await page.evaluate(() => {
			const rgb = c => c.match(/[\d.]+/g).map(Number);
			const lum = ([r, g, b]) => [r, g, b].map(v => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; }).reduce((a, v, i) => a + v * [0.2126, 0.7152, 0.0722][i], 0);
			const bgOf = e => { // the nearest opaque background (these blocks all have one)
				for (let n = e; n; n = n.parentElement) {
					const c = rgb(getComputedStyle(n).backgroundColor);
					if (c.length === 3 || c[3] >= 0.99) {
						return c.slice(0, 3);
					}
				}
				return [6, 18, 41];
			};
			const out = [];
			for (const e of document.querySelectorAll('.term-screen *, .term-mirror *, .frame, .frame *, .nvim-lines *, .cmd pre *, .toast, .sl')) {
				if (![...e.childNodes].some(n => n.nodeType === 3 && n.textContent.trim()) || e.matches('.bar')) { // .bar: a decorative rule glyph (3:1 for graphics)
					continue;
				}
				const fg = lum(rgb(getComputedStyle(e).color));
				const bg = lum(bgOf(e));
				const ratio = (Math.max(fg, bg) + 0.05) / (Math.min(fg, bg) + 0.05);
				if (ratio < 4.5) {
					out.push(`${e.className || e.tagName} ${ratio.toFixed(2)}`);
				}
			}
			return out;
		});
		check('[extras] terminal blocks and the Neovim mock: every text colour ≥ 4.5:1 on its background', low.length === 0, low.join(' | '));
		await ctx.close();
	}
	// Zero off-origin requests, statically: no absolute URL in anything the page or its CSS loads.
	{
		const html = fs.readFileSync(path.join(DIST, 'index.html'), 'utf8');
		const css = fs.readdirSync(path.join(DIST, 'assets')).filter(f => f.endsWith('.css')).map(f => fs.readFileSync(path.join(DIST, 'assets', f), 'utf8')).join('\n');
		const loads = [
			...[...html.matchAll(/<(?:script|img|iframe|source)\b[^>]*\s(?:src|srcset)="([^"]*)"/g)].map(m => m[1]),
			...[...html.matchAll(/<link\b(?![^>]*rel="canonical")[^>]*\shref="([^"]*)"/g)].map(m => m[1]),
			...[...html.matchAll(/data-src="([^"]*)"/g)].map(m => m[1]),
			...[...css.matchAll(/url\(\s*["']?([^"')]+)/g)].map(m => m[1]),
			...[...css.matchAll(/@import\s+["']([^"']+)/g)].map(m => m[1]),
		];
		const abs = loads.filter(u => /^(?:[a-z]+:)?\/\//i.test(u) && !u.startsWith('data:'));
		check(`[extras] no absolute URL in what the page loads (${loads.length} resources: script, link, img, iframe, CSS url())`, abs.length === 0 && loads.length > 5, abs.join(' '));
	}
	// axe-core (WCAG 2.0/2.1 A + AA, incl. colour contrast) on desktop and phone, demo loaded.
	if (fs.existsSync(AXE)) {
		const axe = fs.readFileSync(AXE, 'utf8');
		for (const [label, opts] of [['desktop', { viewport: { width: 1280, height: 800 } }], ['phone', devices['Pixel 7']]]) {
			const ctx = await browser.newContext({ ...opts, bypassCSP: true }); // only so axe can be injected
			const page = await ctx.newPage();
			await page.goto(BASE);
			await sleep(4500); // animation finished
			await page.evaluate(axe);
			const r = await page.evaluate(async () => {
				const res = await window.axe.run(document, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa'] }, exclude: [['#demo'], ['#cdemo']] });
				return { violations: res.violations.map(v => `${v.id} (${v.nodes.length}): ${v.nodes.slice(0, 2).map(n => n.target.join(' ')).join(', ')}`), passes: res.passes.length, contrast: res.passes.some(p => p.id === 'color-contrast') };
			});
			measures[`axe ${label}: rules passed`] = r.passes;
			check(`[extras] axe-core WCAG 2.1 AA (${label}): no violations, colour contrast checked`, r.violations.length === 0 && r.contrast, r.violations.join(' | ') || `${r.passes} rules pass`);
			await ctx.close();
		}
	} else {
		check('[extras] axe-core available', false, AXE);
	}
	// 320 px wide (the narrowest phones): no horizontal scroll, whole page.
	{
		const ctx = await browser.newContext({ viewport: { width: 320, height: 640 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
		const page = await ctx.newPage();
		const w = watch(ctx, page);
		await page.goto(BASE);
		await sleep(1000);
		let ok = true;
		const h = await page.evaluate(() => document.documentElement.scrollHeight);
		for (let y = 0; y < h; y += 500) {
			await page.evaluate(y2 => window.scrollTo(0, y2), y);
			await sleep(60);
			ok &&= await noHScroll(page);
		}
		for (const id of ['tab-f-key', 'tab-f-share', 'tab-f-done']) {
			await page.click(`#${id}`);
			ok &&= await noHScroll(page);
		}
		check('[extras] 320 px: no horizontal scroll anywhere (setup frames scroll inside their box)', ok, await page.evaluate(() => `${document.documentElement.scrollWidth}/${innerWidth}`));
		check('[extras] 320 px, whole page scrolled (every lazy image, the demo): zero requests off the site, no console errors', offSite(w).length === 0 && w.errs.length === 0 && w.reqs.some(u => u.includes('viewer-phone.webp')) && w.reqs.some(u => u.includes('/view/')), offSite(w).join(' ') || w.errs.join(' | ') || `${w.reqs.length} requests`);
		await page.evaluate(() => window.scrollTo(0, 0));
		await shot(page, 'w320-top');
		await ctx.close();
	}
	// Another sub-path: nothing assumes /codeshow/.
	{
		const port = PORT + 1;
		await serve(DIST, port, 'pages-test');
		const base = `http://127.0.0.1:${port}/pages-test/`;
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const page = await ctx.newPage();
		const w = watch(ctx, page);
		await page.goto(base);
		const frame = await viewerFrame(page);
		const ok = frame && await until(async () => /verified/.test(await frame.textContent('.cs-badge').catch(() => '')), 12000);
		check('[extras] works under another sub-path (/pages-test/), demo verifies', ok && w.errs.length === 0 && offSite(w, base).length === 0, w.errs.join(' | ') + offSite(w, base).join(' '));
		await page.goto(`${base}#s=${SAMPLE}`); // same document: the hashchange path
		check('[extras] an old link pasted while on the page forwards too (hashchange)', await until(async () => page.url() === `${base}${FORWARD_TO}#s=${SAMPLE}`, 5000), page.url());
		const p2 = await ctx.newPage();
		await p2.goto(`${base}index.html#s=${SAMPLE}`);
		check('[extras] forwarding under another sub-path, from index.html', await until(async () => p2.url() === `${base}${FORWARD_TO}#s=${SAMPLE}`, 5000), p2.url());
		await page.goto(`http://127.0.0.1:${port}/pages-test`);
		check('[extras] /pages-test (no slash) → /pages-test/ like Pages', page.url() === base, page.url());
		await ctx.close();
	}
	// The demo really verifies: a copy of the site with one sample blob altered.
	{
		const tdir = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-landing-tamper-'));
		fs.cpSync(DIST, tdir, { recursive: true });
		const m = JSON.parse(fs.readFileSync(path.join(tdir, 'snapshots', SAMPLE, 'manifest.json'), 'utf8'));
		const target = m.files.find(f => f.path === 'internal/chat/filter.go');
		fs.writeFileSync(path.join(tdir, 'snapshots', SAMPLE, 'blobs', target.sha256), 'package chat // altered by a malicious host\n');
		const port = PORT + 2;
		await serve(tdir, port, PREFIX);
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const page = await ctx.newPage();
		await page.goto(`http://127.0.0.1:${port}/${PREFIX}/view/#s=${SAMPLE}`);
		await page.waitForSelector('.cs-explorer .cs-filter', { timeout: 10000 });
		await page.fill('.cs-explorer .cs-filter', 'filter.go');
		await page.locator('.cs-row.cs-file[data-path="internal/chat/filter.go"]').first().click();
		let notice = '';
		await until(async () => { notice = await page.evaluate(() => [...document.querySelectorAll('.cs-notice')].map(n => n.textContent).join(' ')); return /Verification failed/.test(notice); }, 10000);
		const leaked = await page.evaluate(() => document.body.textContent.includes('altered by a malicious host'));
		check('[extras] a tampered sample blob is refused (Verification failed, content not shown)', /Verification failed/.test(notice) && !leaked, notice);
		await shot(page, 'tampered-sample');
		// and a tampered manifest
		fs.writeFileSync(path.join(tdir, 'snapshots', SAMPLE, 'manifest.json'), JSON.stringify({ ...m, title: 'altered' }));
		const c2 = await browser.newContext({ viewport: { width: 1280, height: 800 } }); // fresh cache
		const p2 = await c2.newPage();
		await p2.goto(`http://127.0.0.1:${port}/${PREFIX}/view/#s=${SAMPLE}`);
		check('[extras] a tampered sample manifest is refused', await until(async () => /failed verification/i.test(await p2.textContent('body')), 8000), await p2.textContent('body'));
		await c2.close();
		await ctx.close();
		fs.rmSync(tdir, { recursive: true, force: true });
	}
	// The forwarder is the same in the landing page and in `codeshow publish` (internal/publish/layout.go).
	{
		const go = fs.readFileSync(path.join(REPO, 'internal/publish/layout.go'), 'utf8');
		const goScript = /const forwardScript = `([^`]+)`/.exec(go)?.[1];
		const html = fs.readFileSync(path.join(DIST, 'index.html'), 'utf8');
		// (publish always forwards to view/; a site config may name another folder: compare the rest)
		const mine = goScript && goScript.replace('location.replace("view/"+h)', `location.replace("${FORWARD_TO}"+h)`);
		check('[extras] landing forwarder == publish forwarder', mine && html.includes(`<script>${mine}</script>`));
		const site = fs.readFileSync(path.join(DIST, 'view/site.json'), 'utf8');
		check('[extras] view/site.json == the one publish writes', site === '{"mode":"static","data":"../"}\n' && go.includes('`{"mode":"static","data":"../"}` + "\\n"'), site);
	}
	// Page weight (gzip), excluding the lazily loaded viewer demo (view/, snapshots/).
	{
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const page = await ctx.newPage();
		const files = new Set();
		ctx.on('request', r => files.add(new URL(r.url()).pathname.slice(PREFIX.length + 2)));
		await page.goto(BASE, { waitUntil: 'load' });
		const initial = [...files].filter(f => !f.startsWith('view/') && !f.startsWith('snapshots/'));
		await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
		await sleep(1500);
		const all = [...files].filter(f => !f.startsWith('view/') && !f.startsWith('snapshots/'));
		const gz = list => list.reduce((n, f) => n + zlib.gzipSync(fs.readFileSync(path.join(DIST, f || 'index.html')), { level: 9 }).length, 0);
		measures['landing first load (gzip KB)'] = +(gz(initial) / 1024).toFixed(1);
		measures['landing after scrolling, all images (gzip KB)'] = +(gz(all) / 1024).toFixed(1);
		measures['landing files'] = all.map(f => f || 'index.html').join(' ');
		check('[extras] landing page under 150 KB gzipped (viewer demo excluded)', gz(all) < 150 * 1024, `${measures['landing first load (gzip KB)']} KB first load, ${measures['landing after scrolling, all images (gzip KB)']} KB after scrolling`);
		await ctx.close();
	}
	await browser.close();
}

for (const P of PROJECTS) {
	if (only.length && !only.includes(P.name)) {
		continue;
	}
	try {
		await runProject(P);
	} catch (err) {
		check(`[${P.name}] ran to the end`, false, err.stack || err);
	}
}
if (!only.length || only.includes('extras')) {
	try {
		await extras();
	} catch (err) {
		check('[extras] ran to the end', false, err.stack || err);
	}
}
const failed = results.filter(r => !r.ok);
console.log(`\n${results.length - failed.length}/${results.length} checks passed`);
if (!only.length) {
	fs.writeFileSync(path.join(SCREENS, 'landing-results.json'), JSON.stringify({ when: new Date().toISOString(), sample: SAMPLE, results, measures, shots }, null, 1) + '\n');
}
process.exit(failed.length ? 1 : 0);
