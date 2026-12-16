#!/usr/bin/env node
// Browser test of the landing page (site/dist, from scripts/build-site.sh), served Pages-style under
// a sub-path by viewer/test/serve.mjs. Desktop Chromium, Firefox and WebKit; iPhone SE, iPhone 13
// (WebKit) and Pixel 7 (Chromium). Checks: renders, no console errors, zero requests off the site's
// own origin and sub-path, the embedded viewer loads and verifies the sample (and refuses a
// tampered copy), the four everyday commands, the step-by-step guide (every step, system and setup
// answer; deep links; no JavaScript; keyboard only), old fragment links forward to view/, reduced motion,
// no horizontal scroll (also at 320 px), focus styles, headings, axe-core (WCAG 2 AA, real
// contrast), page weight.
//
//   node site/test/e2e.mjs [project …]
// Env: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright), AXE (path to axe.min.js,
//      default ~/.cache/codeshow-landing/lh/node_modules/axe-core/axe.min.js), PORT (default 8480).
//      SCREENS_DIR (default docs/screens).
// Writes landing-results.json (full runs; landing-results-installcmd.json for a build with
// "installCmd") and landing-*.png, the guide's as landing-guide-*.png.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';

const REPO = path.resolve(import.meta.dirname, '../..');
const DIST = path.join(REPO, 'site/dist');
const SCREENS = process.env.SCREENS_DIR || path.join(REPO, 'docs/screens');
fs.mkdirSync(SCREENS, { recursive: true });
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
// Which build is under test: code.latecommit.com's config has one install command instead of the choice.
const VARIANT = /install\.sh/.test(fs.readFileSync(path.join(DIST, 'index.html'), 'utf8')) ? '-installcmd' : '';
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

// The guide's screenshots (every step and branch): one desktop and one phone.
const GUIDE_SHOTS = ['desktop-chromium', 'iphone-se'];
async function shotEl(page, sel, name) {
	await sleep(250); // a smooth scroll settles
	const span = [Date.now(), 0];
	shooting.push(span);
	try {
		// the sticky header would cover the element's top in a scrolled element screenshot
		await page.evaluate(() => { document.querySelector('.nav').style.position = 'static'; });
		await page.locator(sel).screenshot({ path: path.join(SCREENS, `landing-${name}.png`), caret: 'initial' });
		shots.push(`landing-${name}.png`);
	} finally {
		await page.evaluate(() => { document.querySelector('.nav').style.position = ''; }).catch(() => {});
		span[1] = Date.now();
	}
}
const innerHeightOf = P => P.ctx.viewport.height;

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

	// "Every day": the four commands, right after the hero, before "How it works", with copy buttons.
	{
		const ev = await page.evaluate(() => ({
			code: [...document.querySelectorAll('#everyday .cmds code')].map(c => c.textContent),
			copies: [...document.querySelectorAll('#everyday .cmds .copy')].map(b => b.dataset.copy ?? b.parentElement.querySelector('code').textContent),
			afterHero: document.querySelector('.hero')?.nextElementSibling?.id,
			nextIsHow: document.getElementById('everyday')?.nextElementSibling?.id,
			small: document.querySelector('#everyday > .wrap > .small')?.textContent || '',
		}));
		check(`${tag} "Every day": exactly the four commands, right after the hero and before How it works`, JSON.stringify(ev.code) === JSON.stringify([':Codeshow start', ':Codeshow share <file or folder>', ':Codeshow link', ':Codeshow history'])
			&& ev.afterHero === 'everyday' && ev.nextIsHow === 'how', JSON.stringify(ev));
		check(`${tag} "Every day": a copy button on each command (share copies ":Codeshow share ")`, JSON.stringify(ev.copies) === JSON.stringify([':Codeshow start', ':Codeshow share ', ':Codeshow link', ':Codeshow history']), ev.copies.join(' | '));
		check(`${tag} "Every day": :Codeshow stop and lowercase :codeshow mentioned once, small`, /:Codeshow stop ends the share and freezes a snapshot \(unless you chose throwaway sessions\)/.test(ev.small) && /Lowercase works too: :codeshow start/.test(ev.small), ev.small);
		await page.locator('#everyday .cmds .copy').first().click();
		check(`${tag} "Every day": Copy answers (Copied, or Selected without clipboard access)`, await until(async () => /^(Copied|Selected)$/.test(await page.locator('#everyday .cmds .copy').first().textContent()), 2000));
		await page.locator('#everyday').scrollIntoViewIfNeeded();
		check(`${tag} "Every day": no horizontal scroll`, await noHScroll(page));
		if (GUIDE_SHOTS.includes(P.name)) {
			await shotEl(page, '#everyday', `guide-${P.name}-everyday`);
		}
	}

	// The guide: one step at a time, Back / Next, progress, branches by answer, deep links, start over.
	{
		const G = () => page.evaluate(() => ({
			progress: document.getElementById('guide-progress').textContent,
			steps: [...document.querySelectorAll('.steps > .step')].filter(s => !s.hidden).map(s => s.id),
			branches: [...document.querySelectorAll('#guide .branch')].filter(b => b.offsetParent !== null).map(b => b.dataset.when),
			after: document.querySelector('#guide .after')?.offsetParent != null,
			focus: document.activeElement.tagName + ':' + (document.activeElement.closest('.step')?.id || ''),
			hash: location.hash,
			dots: document.querySelectorAll('.guide-dots i').length,
			on: [...document.querySelectorAll('.guide-dots i')].findIndex(d => d.className === 'on'),
			back: !document.getElementById('guide-back').hidden,
			next: document.getElementById('guide-next').hidden ? '' : document.getElementById('guide-next').textContent,
			os: document.querySelector('input[name="os"]:checked')?.value || '',
			setup: document.querySelector('input[name="setup"]:checked')?.value || '',
		}));
		const shots_ = GUIDE_SHOTS.includes(P.name);
		await page.locator('#how').scrollIntoViewIfNeeded();
		let g = await G();
		check(`${tag} guide: only step 1 shown, "Step 1 of 6", 7 dots, no Back, Next names step 2`, g.steps.join() === 'install' && g.progress === 'Step 1 of 6: Install' && g.dots === 7 && g.on === 0 && !g.back && g.next === 'Next: Set up', JSON.stringify(g));
		const osRadios = await page.$$eval('input[name="os"]', rs => rs.map(r => r.value));
		if (osRadios.length) {
			check(`${tag} guide, install: a system is preselected and only its command is shown`, g.os && g.branches.join() === `os=${g.os}`, JSON.stringify(g));
			const want = { mac: /^brew install lcommit\/codeshow\/codeshow$/, apt: /^sudo apt install \.\/codeshow_<version>_amd64\.deb$/, dnf: /^sudo dnf copr enable lcommit\/codeshow && sudo dnf install codeshow$/, other: null };
			const seen = [];
			for (const v of ['apt', 'dnf', 'other', 'mac']) {
				await page.click(`label:has(#os-${v})`);
				g = await G();
				const codes = await page.$$eval('#install .branch', bs => bs.filter(b => b.offsetParent !== null).flatMap(b => [...b.querySelectorAll('.cmd code')].map(c => c.textContent)));
				const ok = g.os === v && g.branches.join() === `os=${v}` && (want[v] ? codes.length === 1 && want[v].test(codes[0]) : codes.length === 0) && await noHScroll(page);
				seen.push(`${v}:${ok ? 'ok' : codes.join('/') + g.branches.join()}`);
				if (shots_) {
					await shotEl(page, '#guide', `guide-${P.name}-1-install-${v}`);
				}
			}
			check(`${tag} guide, install: each system shows only its own command (macOS, Ubuntu/Debian, Fedora, other)`, seen.every(s => s.endsWith(':ok')), seen.join(' '));
			const readme = fs.readFileSync(path.join(REPO, 'README.md'), 'utf8');
			const cmds = await page.$$eval('#install .branch .cmd code', cs => cs.map(c => c.textContent));
			check(`${tag} install commands are the README's`, cmds.length === 3 && cmds.every(c => readme.includes(c)), cmds.join(' | '));
		} else {
			const one = await page.evaluate(() => [...document.querySelectorAll('#install .cmd code')].map(c => c.textContent));
			check(`${tag} one install command (installCmd config), no system choice`, one.length === 1 && /install\.sh/.test(one[0]) && g.branches.length === 0 && !await page.$('#install fieldset'), one.join(' | '));
			if (shots_) {
				await shotEl(page, '#guide', `guide-${P.name}-1-install`);
			}
		}
		await page.click('#guide-next');
		g = await G();
		check(`${tag} guide: Next shows step 2 only, moves focus to its heading, updates the progress and the address`, g.steps.join() === 'setup' && g.focus === 'H3:setup' && g.progress === 'Step 2 of 6: Set up' && g.on === 1 && g.back && g.hash === '#setup', JSON.stringify(g));
		check(`${tag} guide, setup: asks "What's your setup?", no branch shown before an answer`, g.branches.length === 0 && !g.after && /What's your setup\?/.test(await page.textContent('#setup legend')), JSON.stringify(g));
		if (shots_) {
			await shotEl(page, '#guide', `guide-${P.name}-2-setup-question`);
		}
		const setups = await page.$$eval('input[name="setup"]', rs => rs.map(r => r.value));
		check(`${tag} guide, setup: the choices are what codeshow setup offers (no hosted choice without "hostedServer")`, setups.join() === 'given,own,local', setups.join());
		const expect = {
			given: t => /Use a server address/.test(t) && /Paste the key/.test(t) && /No key/.test(t) && /Sign in with your browser/.test(t) && /Nothing is shown, not even dots/.test(t) && !/keys new/.test(t) && !/Run one on this computer/.test(t),
			own: t => /codeshow serve --public-url/.test(t) && /codeshow keys new/.test(t) && /self-hosting guide/.test(t) && !/Run one on this computer/.test(t),
			local: t => /Run one on this computer/.test(t) && /Use the key of the server on this computer/.test(t) && /Only you can open these links/.test(t) && !/keys new/.test(t),
		};
		check(`${tag} guide, setup: the Snapshots question of codeshow setup is explained, its screen first`, await page.evaluate(() => /Keep a snapshot after the stream\?/.test(document.querySelector('#guide .after').textContent) && document.querySelector('#guide .after [role=tab]')?.textContent === 'Snapshots'));
		const res = [];
		for (const v of setups) {
			await page.click(`label:has(#setup-${v})`);
			g = await G();
			// the instructions, not the setup screens (which show every menu choice)
			const text = await page.evaluate(() => [...document.querySelectorAll('#setup .branch')].filter(b => b.offsetParent !== null).map(b => [...b.children].filter(c => !c.matches('.tabs')).map(c => c.textContent).join(' ')).join(' '));
			res.push(`${v}:${g.setup === v && g.branches.join() === `setup=${v}` && g.after && expect[v](text) && await noHScroll(page) ? 'ok' : JSON.stringify(g)}`);
			if (shots_) {
				await shotEl(page, '#guide', `guide-${P.name}-2-setup-${v}`);
			}
		}
		check(`${tag} guide, setup: each answer shows only its own instructions, then "what to share"`, res.every(r => r.endsWith(':ok')), res.join(' '));
		await page.click('#guide-back');
		g = await G();
		check(`${tag} guide: Back returns to step 1 with focus on its heading; answers kept`, g.steps.join() === 'install' && g.focus === 'H3:install' && !g.back && g.setup === 'local' && g.hash === '#install', JSON.stringify(g));
		const labels = [];
		const covered = [];
		for (let i = 0; i < 6; i++) {
			await page.click('#guide-next');
			g = await G();
			labels.push(`${g.steps.join()}|${g.progress}|${g.focus}`);
			// the progress line is not left under the sticky header after the guide scrolled to it
			await sleep(700);
			covered.push(await page.evaluate(() => document.getElementById('guide-progress').getBoundingClientRect().top < document.querySelector('.nav').getBoundingClientRect().bottom - 1 ? document.getElementById('guide-progress').textContent : ''));
			if (shots_ && i >= 1) {
				await shotEl(page, '#guide', `guide-${P.name}-${['', '', '3-share', '4-go-live', '4h-find-link', '5-archive', '6-unshare'][i + 1]}`);
			}
			check(`${tag} guide step ${g.steps.join()}: no horizontal scroll`, await noHScroll(page));
		}
		check(`${tag} guide: Next walks every step in order with the right progress and focus`, labels.join(' ') === [
			'setup|Step 2 of 6: Set up|H3:setup', 'share|Step 3 of 6: Add files|H3:share', 'go-live|Step 4 of 6: Share the link|H3:go-live',
			'find-link|Step 4½ of 6: Find it again|H3:find-link', 'archive|Step 5 of 6: Stop and archive|H3:archive', 'unshare|Step 6 of 6: Remove a file|H3:unshare'].join(' '), labels.join(' '));
		check(`${tag} guide: after Next the progress line is never under the sticky header`, covered.every(c => !c), covered.filter(Boolean).join(' | '));
		g = await G();
		check(`${tag} guide: no Next on the last step`, g.next === '' && g.back && g.on === 6, JSON.stringify(g));
		await page.reload();
		await page.goto(`${BASE}#setup`);
		g = await G();
		check(`${tag} guide: answers remembered in the tab (reload, then #setup)`, g.steps.join() === 'setup' && g.setup === 'local' && g.branches.join() === 'setup=local', JSON.stringify(g));
		if (P.ctx.isMobile) {
			const small = await page.evaluate(() => [...document.querySelectorAll('#guide-next, #guide-back, #guide-restart, #setup .choice label')].filter(e => e.offsetParent !== null).map(e => e.getBoundingClientRect()).filter(r => r.height < 44).length);
			check(`${tag} guide: buttons and choices at least 44 px tall`, small === 0, `${small} too small`);
		}
		await page.click('#guide-restart');
		g = await G();
		check(`${tag} guide: Start over goes back to step 1 and forgets the answers`, g.steps.join() === 'install' && g.focus === 'H3:install' && g.hash === '#install'
			&& await page.evaluate(() => sessionStorage.getItem('codeshow-guide')) !== null && JSON.parse(await page.evaluate(() => sessionStorage.getItem('codeshow-guide'))).setup === '', JSON.stringify(g));
		// the hero's "Get started" (#install) from another step
		await page.goto(`${BASE}#archive`);
		await page.evaluate(() => scrollTo(0, 0));
		await page.click('.hero .btn.primary');
		await until(async () => (await G()).steps.join() === 'install', 3000);
		g = await G();
		check(`${tag} guide: "Get started" opens step 1 from any step`, g.steps.join() === 'install' && await page.locator('#install h3').isVisible(), JSON.stringify(g));
		// Deep links: a fresh tab on each step's address opens the guide there, in view.
		const deep = [];
		for (const id of ['install', 'setup', 'share', 'go-live', 'find-link', 'archive', 'unshare']) {
			const p2 = await ctx.newPage();
			await p2.goto(`${BASE}#${id}`, { waitUntil: 'load' });
			await sleep(300);
			const r = await p2.evaluate(() => ({ steps: [...document.querySelectorAll('.steps > .step')].filter(s => !s.hidden).map(s => s.id).join(), top: document.querySelector('.steps > .step:not([hidden]) h3').getBoundingClientRect().top }));
			deep.push(`${id}:${r.steps === id && r.top >= 56 && r.top < innerHeightOf(P) ? 'ok' : JSON.stringify(r)}`);
			await p2.close();
		}
		check(`${tag} guide: deep links open the guide at that step, in view below the sticky header`, deep.every(d => d.endsWith(':ok')), deep.join(' '));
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
		const order = ['skip', 'brand', 'btn', 'copy', 'guide-restart', ...(stops.some(x => x.startsWith('os-')) ? ['os-'] : []), 'guide-next', 'doc-list'].map(k => stops.findIndex(x => x === k || x.startsWith(k)));
		const wantLast = await page.evaluate(() => [...document.querySelectorAll('a[href], button:not([hidden]), [tabindex="0"]')].filter(e => e.offsetParent !== null).at(-1)?.textContent.trim());
		const last = await page.evaluate(() => window.__stops.at(-1)?.textContent.trim());
		check(`[extras] tab order (${label}): ${stops.length} stops in page order, all visible and unobscured with a focus ring, none hidden, ends at "${last}"`, problems.length === 0 && last === wantLast && stops.length > 15, problems.join(' | ') || stops.join(' '));
		await ctx.close();
	}
	// The guide without JavaScript: every step and every branch shown as a plain list, the
	// questions and the Back/Next bar (which need JavaScript) left out.
	for (const [label, vp] of [['desktop', { width: 1280, height: 800 }], ['320 px', { width: 320, height: 640 }]]) {
		const ctx = await browser.newContext({ viewport: vp, javaScriptEnabled: false });
		const page = await ctx.newPage();
		await page.goto(`${BASE}#archive`);
		await until(async () => page.evaluate(() => Math.abs(document.querySelector('#archive').getBoundingClientRect().top) < innerHeight), 3000); // smooth scrolling
		const r = await page.evaluate(() => ({
			steps: [...document.querySelectorAll('.steps > .step')].filter(s => s.offsetParent !== null).map(s => s.id).join(),
			branches: [...document.querySelectorAll('#guide .branch')].map(b => b.offsetParent !== null),
			questions: [...document.querySelectorAll('#guide fieldset')].filter(f => f.offsetParent !== null).length,
			bars: [...document.querySelectorAll('.guide-head, .guide-nav')].filter(f => f.offsetParent !== null).length,
			after: document.querySelector('#guide .after').offsetParent !== null,
			archiveTop: document.querySelector('#archive').getBoundingClientRect().top,
		}));
		check(`[extras] no JavaScript (${label}): all 7 steps and every branch shown, no questions or Back/Next`, r.steps === 'install,setup,share,go-live,find-link,archive,unshare' && r.branches.length >= 3 && r.branches.every(Boolean) && r.after && r.questions === 0 && r.bars === 0, JSON.stringify(r));
		check(`[extras] no JavaScript (${label}): #archive still lands on step 5; no horizontal scroll`, r.archiveTop >= 0 && r.archiveTop < vp.height && await noHScroll(page), r.archiveTop);
		if (label === 'desktop') {
			await shotEl(page, '#guide', 'guide-nojs-desktop');
		}
		await ctx.close();
	}
	// The guide by keyboard only: arrows change the system, Tab reaches Next, Enter moves on and
	// focus lands on the new step's heading; Space picks a setup; Back returns.
	{
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, reducedMotion: 'reduce' });
		const page = await ctx.newPage();
		await page.goto(`${BASE}#install`);
		await sleep(300);
		const tabTo = async (pred, max = 40) => {
			for (let i = 0; i < max; i++) {
				await page.keyboard.press('Tab');
				if (await page.evaluate(pred)) {
					return true;
				}
			}
			return false;
		};
		await page.focus('#install h3');
		const hasOs = await page.$('#os-mac') !== null;
		let ok = true;
		const log = [];
		if (hasOs) {
			ok &&= await tabTo(() => document.activeElement.name === 'os');
			const before = await page.evaluate(() => document.activeElement.value);
			await page.keyboard.press('ArrowDown');
			const after = await page.evaluate(() => ({ v: document.querySelector('input[name="os"]:checked').value, shown: [...document.querySelectorAll('#install .branch')].filter(b => b.offsetParent !== null).map(b => b.dataset.when).join() }));
			log.push(`os ${before}→${after.v} (${after.shown})`);
			ok &&= after.v !== before && after.shown === `os=${after.v}`;
		}
		ok &&= await tabTo(() => document.activeElement.id === 'guide-next');
		await page.keyboard.press('Enter');
		ok &&= await page.evaluate(() => document.activeElement.matches('#setup h3'));
		log.push(`next→${await page.evaluate(() => document.activeElement.tagName + (document.activeElement.closest('.step')?.id || ''))}`);
		ok &&= await tabTo(() => document.activeElement.name === 'setup');
		await page.keyboard.press('Space');
		await page.keyboard.press('ArrowDown');
		const pick = await page.evaluate(() => ({ v: document.querySelector('input[name="setup"]:checked')?.value, shown: [...document.querySelectorAll('#setup .branch')].filter(b => b.offsetParent !== null).map(b => b.dataset.when).join() }));
		log.push(`setup ${JSON.stringify(pick)}`);
		ok &&= pick.v === 'own' && pick.shown === 'setup=own';
		ok &&= await tabTo(() => document.activeElement.id === 'guide-back');
		await page.keyboard.press('Enter');
		ok &&= await page.evaluate(() => document.activeElement.matches('#install h3'));
		const ring = await page.evaluate(() => { const b = document.getElementById('guide-next'); b.focus(); return getComputedStyle(b).outlineStyle; });
		check('[extras] the guide by keyboard only (arrows, Tab, Space, Enter; focus moves to each step heading)', ok && ring !== 'none', log.join(' · '));
		await ctx.close();
	}
	// The system is preselected from the browser's user agent (the reader can change it).
	if (await (async () => { const c = await browser.newContext(); const p = await c.newPage(); await p.goto(BASE); const has = await p.$('#os-mac') !== null; await c.close(); return has; })()) {
		const uas = {
			mac: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36',
			apt: 'Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0',
			dnf: 'Mozilla/5.0 (X11; Fedora; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0',
			other: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36',
		};
		const got = [];
		for (const [want, ua] of Object.entries(uas)) {
			const c = await browser.newContext({ userAgent: ua });
			const p = await c.newPage();
			await p.goto(BASE);
			got.push(`${want}:${await p.evaluate(() => document.querySelector('input[name="os"]:checked')?.value)}`);
			await c.close();
		}
		check('[extras] the system is preselected from the user agent (macOS, Ubuntu, Fedora, Windows → other)', got.every(g => g.split(':')[0] === g.split(':')[1]), got.join(' '));
	}
	// Copy buttons copy the real command (Chromium, clipboard allowed).
	{
		const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, permissions: ['clipboard-read', 'clipboard-write'] });
		const page = await ctx.newPage();
		await page.goto(BASE);
		const got = [];
		for (const i of [0, 1, 3]) {
			await page.locator('#everyday .cmds .copy').nth(i).click();
			await sleep(150);
			got.push(await page.evaluate(() => navigator.clipboard.readText()));
		}
		check('[extras] "Every day" Copy puts the command in the clipboard', JSON.stringify(got) === JSON.stringify([':Codeshow start', ':Codeshow share ', ':Codeshow history']), JSON.stringify(got));
		await ctx.close();
	}
	// A site config with "hostedServer" adds the hosted choice (built into a scratch folder).
	{
		const tdir = fs.mkdtempSync(path.join(os.tmpdir(), 'codeshow-landing-hosted-'));
		const conf = path.join(tdir, 'site.json');
		fs.writeFileSync(conf, JSON.stringify({ ...JSON.parse(fs.readFileSync(path.join(REPO, 'site/site.config.json'), 'utf8')), hostedServer: 'https://hosted.example.com' }));
		const out = path.join(tdir, 'dist');
		const built = await new Promise(res => { const p = spawn(process.execPath, [path.join(REPO, 'site/build.mjs'), out], { stdio: 'ignore', env: { ...process.env, CODESHOW_SITE_CONFIG: conf } }); p.on('exit', c => res(c === 0)); });
		let r = {};
		if (built) {
			const port = PORT + 3;
			await serve(out, port, PREFIX);
			const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, reducedMotion: 'reduce' });
			const page = await ctx.newPage();
			const w = watch(ctx, page);
			await page.goto(`http://127.0.0.1:${port}/${PREFIX}/#setup`);
			const choices = await page.$$eval('input[name="setup"]', rs => rs.map(r => r.value).join());
			await page.click('label:has(#setup-hosted)');
			r = await page.evaluate(() => ({ shown: [...document.querySelectorAll('#setup .branch')].filter(b => b.offsetParent !== null).map(b => b.dataset.when).join(), text: [...document.querySelectorAll('#setup .branch')].filter(b => b.offsetParent !== null).map(b => b.textContent).join('') }));
			r.choices = choices;
			r.errs = w.errs.length;
			await shotEl(page, '#guide', 'guide-desktop-chromium-2-setup-hosted');
			await ctx.close();
		}
		check('[extras] "hostedServer" config: the hosted choice appears and shows only sign-in with that address', built && r.choices === 'given,own,hosted,local' && r.shown === 'setup=hosted' && /hosted\.example\.com/.test(r.text) && /Sign in with your browser/.test(r.text) && r.errs === 0, JSON.stringify({ ...r, text: undefined }));
		fs.rmSync(tdir, { recursive: true, force: true });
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
			const run = () => page.evaluate(async () => {
				const res = await window.axe.run(document, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa'] }, exclude: [['#demo'], ['#cdemo']] });
				return { violations: res.violations.map(v => `${v.id} (${v.nodes.length}): ${v.nodes.slice(0, 2).map(n => n.target.join(' ')).join(', ')}`), passes: res.passes.length, contrast: res.passes.some(p => p.id === 'color-contrast') };
			});
			const r = await run();
			// …and the guide on its other steps, each setup answer open
			await page.click('#guide-next');
			for (const v of await page.$$eval('input[name="setup"]', rs => rs.map(x => x.value))) {
				await page.click(`label:has(#setup-${v})`);
				r.violations.push(...(await run()).violations.map(x => `[setup=${v}] ${x}`));
			}
			for (let i = 0; i < 5; i++) {
				await page.click('#guide-next');
				r.violations.push(...(await run()).violations.map(x => `[step ${i + 3}] ${x}`));
			}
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
		// every step of the guide, every setup answer and every setup screen
		await page.goto(`${BASE}#setup`);
		for (const v of await page.$$eval('input[name="setup"]', rs => rs.map(r => r.value))) {
			await page.click(`label:has(#setup-${v})`);
			for (const t of await page.$$eval('#setup [role="tab"]', ts => ts.filter(t => t.offsetParent !== null).map(t => t.id))) {
				await page.click(`#${t}`);
				ok &&= await noHScroll(page);
			}
		}
		for (let i = 0; i < 5; i++) {
			await page.click('#guide-next');
			ok &&= await noHScroll(page);
		}
		check('[extras] 320 px: no horizontal scroll anywhere, every guide step and branch (setup frames scroll inside their box)', ok, await page.evaluate(() => `${document.documentElement.scrollWidth}/${innerWidth}`));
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
	fs.writeFileSync(path.join(SCREENS, `landing-results${VARIANT}.json`), JSON.stringify({ when: new Date().toISOString(), sample: SAMPLE, results, measures, shots }, null, 1) + '\n');
}
process.exit(failed.length ? 1 : 0);
