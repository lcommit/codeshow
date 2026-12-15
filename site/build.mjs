#!/usr/bin/env node
// Builds the codeshow landing page into site/dist (or OUT_DIR), ready for GitHub Pages under any
// sub-path. Run through scripts/build-site.sh, which builds the viewer first.
//
//   site/dist/index.html                 the landing page (forwards /#s=… and /#live=… to view/)
//   site/dist/assets/                    site-<hash>.css, site-<hash>.js, fonts/, img/
//   site/dist/view/                      the viewer bundle (viewer/dist), site.json {"data":"../"}
//   site/dist/snapshots/<id>/            the sample snapshot the embedded viewer shows
//
// Every link to the repository comes from site/site.config.json ("repo"): change it there.
// CODESHOW_SITE_CONFIG=FILE uses another config, e.g. for a landing page served by a codeshow server
// (deploy/site/server.config.json): "forwardTo" is where /#s=… and /#live=… links go (default
// "view/"), and "installCmd" replaces the install tabs with one command.
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import crypto from 'node:crypto';
import { createRequire } from 'node:module';

const HERE = import.meta.dirname;
const REPO = path.resolve(HERE, '..');
const OUT = path.resolve(process.argv[2] || path.join(HERE, 'dist'));
const SRC = path.join(HERE, 'src');
const VIEWER = path.join(REPO, 'viewer/dist');
const esbuild = createRequire(path.join(REPO, 'viewer/package.json'))('esbuild');

const sha256 = b => crypto.createHash('sha256').update(b).digest('hex');
const short = b => sha256(b).slice(0, 10);
const esc = s => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');

// ---- config: one value (the repository URL) drives every link -------------------------------------
const cfg = JSON.parse(fs.readFileSync(process.env.CODESHOW_SITE_CONFIG || path.join(HERE, 'site.config.json'), 'utf8'));
const forwardTo = String(cfg.forwardTo || 'view/');
if (!/^[a-z0-9-]+\/$/.test(forwardTo)) {
	throw new Error(`site config: "forwardTo" must be one folder like "view/" (got ${JSON.stringify(cfg.forwardTo)})`);
}
const repo = String(cfg.repo || '').replace(/\/+$/, '');
const gh = /^https:\/\/github\.com\/([^/]+)\/([^/]+)$/.exec(repo);
if (!gh) {
	throw new Error(`site.config.json: "repo" must look like https://github.com/OWNER/REPO (got ${JSON.stringify(cfg.repo)})`);
}
const branch = cfg.branch || 'main';
const siteUrl = (cfg.siteUrl || `https://${gh[1].toLowerCase()}.github.io/${gh[2]}/`).replace(/\/*$/, '/');
const docUrl = p => `${repo}/blob/${branch}/${p}`;

if (!fs.existsSync(path.join(VIEWER, 'index.html'))) {
	throw new Error('viewer/dist is missing: run viewer/build.sh (scripts/build-site.sh does)');
}
fs.rmSync(OUT, { recursive: true, force: true });
fs.mkdirSync(path.join(OUT, 'assets/img'), { recursive: true });
fs.mkdirSync(path.join(OUT, 'assets/fonts'), { recursive: true });

// ---- the viewer, in view/ (the same layout `codeshow publish` writes; internal/publish/layout.go) --
fs.cpSync(VIEWER, path.join(OUT, 'view'), { recursive: true, filter: src => !src.startsWith(path.join(VIEWER, 'snapshots')) });
fs.writeFileSync(path.join(OUT, 'view/site.json'), '{"mode":"static","data":"../"}\n');
fs.rmSync(path.join(OUT, 'view/.nojekyll'), { force: true });
fs.writeFileSync(path.join(OUT, '.nojekyll'), '');

// ---- the sample snapshot (deterministic: fixed time, sorted paths; docs/SNAPSHOT-FORMAT.md) ---------
const sampleDir = path.join(HERE, 'sample');
const walk = (d, rel = '') => fs.readdirSync(d, { withFileTypes: true }).flatMap(e => {
	const r = rel ? `${rel}/${e.name}` : e.name;
	return e.isDirectory() ? walk(path.join(d, e.name), r) : e.isFile() ? [r] : [];
});
const samplePaths = walk(sampleDir).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
const blobs = new Map();
const files = samplePaths.map(p => {
	const bytes = fs.readFileSync(path.join(sampleDir, p));
	const h = sha256(bytes);
	blobs.set(h, bytes);
	return { path: p, sha256: h, size: bytes.length };
});
const t = cfg.sampleTime || '2026-12-14T18:00:00Z';
const manifest = Buffer.from(JSON.stringify({ version: 1, title: 'stream-overlay (sample)', started: t, ended: t, files }));
const sampleId = sha256(manifest);
fs.mkdirSync(path.join(OUT, 'snapshots', sampleId, 'blobs'), { recursive: true });
fs.writeFileSync(path.join(OUT, 'snapshots', sampleId, 'manifest.json'), manifest);
for (const [h, b] of blobs) {
	fs.writeFileSync(path.join(OUT, 'snapshots', sampleId, 'blobs', h), b);
}

// ---- setup screens: text frames from the onboarding e2e test → styled HTML ---------------------------
function renderFrame(name) {
	let text = fs.readFileSync(path.join(REPO, 'docs/screens', `${name}.txt`), 'utf8');
	// The test ran against scratch servers in temporary folders: show neutral values instead.
	text = text
		.replace(/\/(?:private\/)?var\/folders\/\S+\/home\b/g, '/home/you')
		.replace(/\/(?:private\/)?var\/folders\/\S+/g, '~/src/demo')
		.replace(/http:\/\/127\.0\.0\.1:\d+(?=[\s)]|$)/gm, 'https://codeshow.example.com')
		.replace(/\s+$/, '');
	if (name === 'secret-prompt') {
		// The go-live question as the plugin draws it (test/plugin TestSecretPromptFrame).
		const out = text.split('\n').map((raw, i) => {
			const l = esc(raw);
			const cls = i === 0 ? 'err' : /^These shared files/.test(raw) ? 'warn' : /^  1  /.test(raw) ? 'sel' : /^Nothing has been sent/.test(raw) ? 'dim' : '';
			return cls ? `<span class="${cls}">${l}</span>` : l;
		});
		return `<pre class="frame" role="region" tabindex="0" aria-label="${esc('Neovim, before going live: ' + text.split('\n').filter(Boolean).slice(0, 4).join('. '))}">${out.join('\n')}</pre>`;
	}
	const lines = text.split('\n').map((raw, i) => {
		let l = esc(raw);
		let cls = '';
		if (i === 0) {
			cls = 'fh';
		} else if (/^✓/.test(raw)) {
			cls = 'ok';
		} else if (/^[╭│╰]/.test(raw)) {
			cls = 'warn';
		} else if (/^ › /.test(raw) || /^┃ > /.test(raw)) {
			cls = 'sel';
		} else if (/^ \* /.test(raw)) {
			cls = 'err';
		} else if (/^(enter choose|↑ up|space tick|shift\+tab|Esc to cancel)/.test(raw) || /^\[-\]/.test(raw)) {
			cls = 'dim';
		}
		l = l.replace(/^┃/, '<span class="bar">┃</span>').replace(/\[x\]/g, '<span class="tick">[x]</span>');
		return cls ? `<span class="${cls}">${l}</span>` : l;
	});
	return `<pre class="frame" role="region" tabindex="0" aria-label="${esc(`Setup screen: ${raw0(text)}`)}">${lines.join('\n')}</pre>`;
}
// A short accessible label: the frame's heading line(s) without box drawing.
function raw0(text) {
	const body = text.split('\n').slice(1).map(s => s.replace(/[┃│╭╰─╮╯›✓⚠*]/g, '').trim()).filter(Boolean);
	return body.slice(0, 3).join('. ').slice(0, 220);
}

// ---- assets ---------------------------------------------------------------------------------------
for (const f of fs.readdirSync(path.join(SRC, 'fonts'))) {
	fs.copyFileSync(path.join(SRC, 'fonts', f), path.join(OUT, 'assets/fonts', f));
}
for (const f of ['viewer-desktop.webp', 'viewer-phone.webp', 'og.png', 'apple-touch-icon.png', 'favicon.svg']) {
	const src = path.join(SRC, 'img', f);
	if (!fs.existsSync(src)) {
		throw new Error(`site/src/img/${f} is missing (site/tools/screens.mjs and site/tools/og.mjs make them)`);
	}
	fs.copyFileSync(src, path.join(OUT, 'assets/img', f));
}
const target = ['chrome100', 'firefox102', 'safari15.4'];
const cssOut = (await esbuild.build({ entryPoints: [path.join(SRC, 'style.css')], bundle: true, minify: true, write: false, target, external: ['*.woff2'], logLevel: 'warning' })).outputFiles[0].contents;
const jsOut = (await esbuild.build({ entryPoints: [path.join(SRC, 'main.js')], bundle: true, minify: true, write: false, format: 'esm', target: ['es2022', ...target], logLevel: 'warning' })).outputFiles[0].contents;
const cssName = `assets/site-${short(cssOut)}.css`;
const jsName = `assets/site-${short(jsOut)}.js`;
fs.writeFileSync(path.join(OUT, cssName), cssOut);
fs.writeFileSync(path.join(OUT, jsName), jsOut);

// The fragment forwarder runs first, inline (allowed by its hash in the CSP). Keep it identical to
// forwardScript in internal/publish/layout.go (site/test/e2e.mjs checks).
const FORWARD = '(function(){function f(){var h=location.hash,p=new URLSearchParams(h.slice(1));if(p.has("s")||p.has("live")){location.replace("' + forwardTo + '"+h);}}f();addEventListener("hashchange",f);})();';
const fwdHash = crypto.createHash('sha256').update(FORWARD).digest('base64');
const csp = [
	"default-src 'none'",
	`script-src 'self' 'sha256-${fwdHash}'`,
	"style-src 'self'",
	"img-src 'self'",
	"font-src 'self'",
	"frame-src 'self'",
	"base-uri 'none'",
	"form-action 'none'",
].join('; ');

let html = fs.readFileSync(path.join(SRC, 'index.html'), 'utf8')
	.replace('{{COMING_SOON}}', fs.readFileSync(path.join(SRC, 'coming-soon.html'), 'utf8').trimEnd())
	.replace('{{CSP}}', csp)
	.replace('{{FORWARD}}', FORWARD)
	.replaceAll('{{CSS}}', cssName)
	.replaceAll('{{JS}}', jsName)
	.replaceAll('{{SITE_URL}}', esc(siteUrl))
	.replaceAll('{{REPO}}', esc(repo))
	.replaceAll('{{SAMPLE}}', sampleId)
	.replaceAll('{{SAMPLE_SHORT}}', sampleId.slice(0, 12))
	.replace(/\{\{DOC:([^}]+)\}\}/g, (_, p) => esc(docUrl(p)))
	.replace(/\{\{FRAME:([^}]+)\}\}/g, (_, n) => renderFrame(n));
if (cfg.installCmd) {
	// One command for every system (a codeshow server's own installer) instead of the package tabs.
	const one = `<div class="cmd"><pre><code>${esc(String(cfg.installCmd))}</code></pre><button class="copy" type="button" aria-label="Copy the install command">Copy</button></div>\n` +
		`\t\t\t\t\t<p class="small">${esc(String(cfg.installNote || 'macOS, Fedora, Ubuntu or Debian. It checks every download against its checksum, then tells you to run codeshow setup.'))}</p>`;
	html = html.replace(/<!--install:start-->[\s\S]*?<!--install:end-->/, one);
}
html = html.replace(/<!--install:(start|end)-->/g, '');
if (/\{\{/.test(html)) {
	throw new Error(`index.html has an unreplaced placeholder: ${/\{\{[^}]*\}\}/.exec(html)[0]}`);
}
fs.writeFileSync(path.join(OUT, 'index.html'), html);

// ---- size report: the landing page alone (view/ and snapshots/ are the lazily loaded demo) ----------
const gz = f => zlib.gzipSync(fs.readFileSync(f), { level: 9 }).length;
const page = [['index.html'], [cssName], [jsName], ...fs.readdirSync(path.join(OUT, 'assets/fonts')).filter(f => f.endsWith('.woff2')).map(f => [`assets/fonts/${f}`])];
const lazyImgs = ['assets/img/viewer-desktop.webp', 'assets/img/viewer-phone.webp', 'assets/img/favicon.svg'];
const sum = list => list.reduce((n, f) => n + gz(path.join(OUT, f)), 0);
const first = sum(page.map(p => p[0]));
const all = first + sum(lazyImgs);
const kb = n => `${(n / 1024).toFixed(1)} KB`;
const report = { firstLoadGzip: first, withImagesGzip: all, sampleSnapshot: sampleId, siteUrl, repo };
fs.writeFileSync(path.join(HERE, '.last-build-size.json'), JSON.stringify(report, null, 1) + '\n');
console.log(`landing page built into ${OUT}: first load ${kb(first)} gzipped, ${kb(all)} with the lazily loaded screenshots (viewer demo excluded)`);
console.log(`sample snapshot ${sampleId}; site URL ${siteUrl}`);
