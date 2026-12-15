#!/usr/bin/env node
// Builds the codeshow viewer into viewer/dist (or the folder given as the first argument):
//   index.html, app-<hash>.js (+ chunks/ for lazily loaded language packs), app-<hash>.css,
//   dockview-<hash>.css, favicon.svg, site.json, .nojekyll, BUILD-INFO.txt, LICENSES.txt, and
//   discord/ (the Discord Activity: the same viewer plus the Embedded App SDK, served at /discord/).
// File names carry content hashes, so a stale cached file can never mix with a new index.html.
//
//   node viewer/build.mjs [OUT_DIR]       (after `npm ci` in viewer/)
import * as esbuild from 'esbuild';
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import crypto from 'node:crypto';
import { execFileSync } from 'node:child_process';

const HERE = import.meta.dirname;
const OUT = path.resolve(process.argv[2] || path.join(HERE, 'dist'));
const short = buf => crypto.createHash('sha256').update(buf).digest('hex').slice(0, 10);

fs.rmSync(OUT, { recursive: true, force: true });
fs.mkdirSync(OUT, { recursive: true });

const UMD = fs.readFileSync(path.join(HERE, 'node_modules/dockview-core/dist/dockview-core.js'), 'utf8');
const pkgs = new Map();

// One page: its JavaScript (language packs and the desktop layout split into chunks loaded on
// demand), its CSS and its index.html. The web viewer is built into OUT, the Discord Activity
// (src/discord.ts, web/discord.html) into OUT/discord: the relay serves only that folder at
// /discord/, so the Activity's files are separate (they share the source, not the files).
async function page({ entryTs, outDir, htmlFile }) {
	fs.mkdirSync(outDir, { recursive: true });
	// 1. JavaScript.
	const result = await esbuild.build({
		entryPoints: { app: path.join(HERE, entryTs) },
		absWorkingDir: HERE,
		outdir: outDir,
		bundle: true,
		splitting: true,
		format: 'esm',
		minify: true,
		target: ['es2022', 'chrome100', 'firefox102', 'safari15.4'],
		entryNames: '[name]-[hash]',
		chunkNames: 'chunks/[name]-[hash]',
		legalComments: 'none',
		metafile: true,
		logLevel: 'warning',
		define: { 'process.env.NODE_ENV': '"production"' },
	});
	const entry = Object.entries(result.metafile.outputs).find(([, o]) => o.entryPoint === entryTs)[0];
	const appJs = path.basename(entry);
	// Files the first page load needs: the entry and the chunks it imports statically (recursively).
	const initialJs = new Set();
	const visit = out => {
		if (initialJs.has(out)) {
			return;
		}
		initialJs.add(out);
		for (const imp of result.metafile.outputs[out].imports) {
			if (imp.kind === 'import-statement') {
				visit(imp.path);
			}
		}
	};
	visit(entry);
	const initialFiles = new Set([...initialJs].map(o => path.relative(OUT, path.resolve(HERE, o))));
	initialFiles.add(path.relative(OUT, path.join(outDir, 'index.html')));

	// 2. CSS. dockview-core's ESM build carries no stylesheet (its UMD build injects one with a
	// <style> tag, which our CSP forbids), so the stylesheet is taken from the UMD bundle's string.
	const m = /cssinject:[^\n]*dockview\.css[\s\S]*?\.textContent = ("(?:[^"\\]|\\.)*");/.exec(UMD);
	if (!m) {
		throw new Error('could not find the dockview stylesheet in dockview-core.js (did dockview-core change?)');
	}
	const css = async (code, name) => {
		const r = await esbuild.transform(code, { loader: 'css', minify: true, target: ['chrome100', 'firefox102', 'safari15.4'] });
		const file = `${name}-${short(r.code)}.css`;
		fs.writeFileSync(path.join(outDir, file), r.code);
		return file;
	};
	const dockCss = await css(JSON.parse(m[1]), 'dockview');
	const appCss = await css(fs.readFileSync(path.join(HERE, 'web/style.css'), 'utf8'), 'app');
	initialFiles.add(path.relative(OUT, path.join(outDir, appCss)));

	// 3. index.html.
	const preload = [...initialJs].map(o => path.relative(outDir, path.resolve(HERE, o))).filter(f => f !== appJs).sort()
		.map(f => `<link rel="modulepreload" href="./${f}">`).join('\n');
	const htmlSrc = fs.readFileSync(path.join(HERE, htmlFile), 'utf8');
	// The dockview stylesheet's media query must be the layout switch in src/boot.ts.
	const desktopQuery = /const DESKTOP = '([^']+)'/.exec(fs.readFileSync(path.join(HERE, 'src/boot.ts'), 'utf8'))?.[1];
	if (!desktopQuery || !htmlSrc.includes(`href="./{{DOCK_CSS}}" media="${desktopQuery}"`)) {
		throw new Error(`${htmlFile}: the dockview stylesheet media must equal DESKTOP in src/boot.ts`);
	}
	const html = htmlSrc
		.replace('{{PRELOAD}}', preload)
		.replaceAll('{{APP_JS}}', appJs).replaceAll('{{APP_CSS}}', appCss).replaceAll('{{DOCK_CSS}}', dockCss);
	if (/\{\{/.test(html)) {
		throw new Error(`${htmlFile} has an unreplaced placeholder`);
	}
	fs.writeFileSync(path.join(outDir, 'index.html'), html);
	fs.copyFileSync(path.join(HERE, 'web/favicon.svg'), path.join(outDir, 'favicon.svg'));
	initialFiles.add(path.relative(OUT, path.join(outDir, 'favicon.svg')));

	for (const input of Object.keys(result.metafile.inputs)) {
		const mm = /node_modules\/((?:@[^/]+\/)?[^/]+)\//.exec(input);
		if (mm && !pkgs.has(mm[1])) {
			const dir = path.join(HERE, 'node_modules', mm[1]);
			const pj = JSON.parse(fs.readFileSync(path.join(dir, 'package.json'), 'utf8'));
			const lic = fs.readdirSync(dir).find(f => /^licen[cs]e/i.test(f));
			pkgs.set(mm[1], { version: pj.version, license: pj.license, text: lic ? fs.readFileSync(path.join(dir, lic), 'utf8').trim() : '' });
		}
	}
	return initialFiles;
}

const webInitial = await page({ entryTs: 'src/main.ts', outDir: OUT, htmlFile: 'web/index.html' });
const actInitial = await page({ entryTs: 'src/discord.ts', outDir: path.join(OUT, 'discord'), htmlFile: 'web/discord.html' });
fs.writeFileSync(path.join(OUT, 'site.json'), '{"mode":"static"}\n');
fs.writeFileSync(path.join(OUT, '.nojekyll'), '');

// 4. Licences of everything bundled (the Discord SDK's big-integer dependency, Unlicense, is not
// bundled: nothing the Activity imports reaches it; the build fails if that changes).
const allowed = /^(MIT|BSD-2-Clause|BSD-3-Clause|ISC|0BSD|Apache-2\.0)$/;
const bad = [...pkgs].filter(([, p]) => !allowed.test(p.license || ''));
if (bad.length) {
	throw new Error(`bundled packages with unexpected licences: ${bad.map(([n, p]) => `${n} (${p.license})`).join(', ')}`);
}
const licenses = ['codeshow viewer — MIT License, Copyright (c) 2026 The codeshow authors.',
	'It bundles the following packages:', '',
	...[...pkgs].sort().map(([n, p]) => `== ${n} ${p.version} (${p.license}) ==\n${p.text}\n`)].join('\n');
fs.writeFileSync(path.join(OUT, 'LICENSES.txt'), licenses);

let rev = 'unknown';
try {
	rev = execFileSync('git', ['rev-parse', '--short', 'HEAD'], { cwd: HERE, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim();
} catch { }
fs.writeFileSync(path.join(OUT, 'BUILD-INFO.txt'), `codeshow viewer\nviewer: codeshow lite viewer (git ${rev})\n${[...pkgs].sort().map(([n, p]) => `${n}@${p.version}`).join('\n')}\n`);

// 5. Size report.
let raw = 0, gz = 0, initialGz = 0, activityGz = 0;
const rows = [];
const walk = d => {
	for (const e of fs.readdirSync(d, { withFileTypes: true })) {
		const f = path.join(d, e.name);
		if (e.isDirectory()) {
			walk(f);
			continue;
		}
		const b = fs.readFileSync(f);
		const g = zlib.gzipSync(b, { level: 9 }).length;
		const rel = path.relative(OUT, f);
		raw += b.length;
		gz += g;
		if (webInitial.has(rel)) { // the web viewer's phone first load (desktop adds the dockview chunk + css)
			initialGz += g;
		}
		if (actInitial.has(rel)) { // the Activity's phone first load
			activityGz += g;
		}
		rows.push([rel, b.length, g]);
	}
};
walk(OUT);
rows.sort((a, b) => b[2] - a[2]);
const kb = n => `${(n / 1024).toFixed(1)} KB`;
if (!process.env.QUIET) {
	for (const [f, r, g] of rows.slice(0, 12)) {
		console.log(`${f.padEnd(44)} ${kb(r).padStart(10)} ${kb(g).padStart(10)} gz`);
	}
}
const summary = { files: rows.length, raw, gzip: gz, initialGzip: initialGz, activityInitialGzip: activityGz };
fs.writeFileSync(path.join(HERE, '.last-build-size.json'), JSON.stringify(summary) + '\n');
console.log(`viewer built into ${OUT}: ${rows.length} files, ${kb(raw)} raw, ${kb(gz)} gzipped (first load ${kb(initialGz)} gzipped; Discord Activity first load ${kb(activityGz)})`);
