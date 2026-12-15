#!/usr/bin/env node
// Pages-like static server for tests: serves <bundle> under /<prefix>/ and nothing else.
//   node serve.mjs <bundle-dir> [port=8452] [prefix=codeshow] [snapshots-dir]
// If snapshots-dir is given it is mounted at /<prefix>/snapshots/ (instead of <bundle>/snapshots).
// Like GitHub Pages: /<prefix> and other folders redirect to …/, folders serve index.html, no listing,
// text gzipped when the client accepts it.
import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';

const [bundle, port = '8452', prefix = 'codeshow', snapshots] = process.argv.slice(2);
const root = path.resolve(bundle);
const snapRoot = snapshots ? path.resolve(snapshots) : undefined;
const types = {
	'.html': 'text/html; charset=utf-8', '.js': 'text/javascript', '.mjs': 'text/javascript', '.css': 'text/css',
	'.json': 'application/json', '.wasm': 'application/wasm', '.svg': 'image/svg+xml', '.png': 'image/png',
	'.ico': 'image/x-icon', '.ttf': 'font/ttf', '.woff': 'font/woff', '.woff2': 'font/woff2', '.txt': 'text/plain',
};

const server = http.createServer((req, res) => {
	const url = new URL(req.url, 'http://x');
	const log = code => process.env.SERVE_LOG && console.log(code, req.method, url.pathname);
	if (url.pathname === `/${prefix}`) {
		res.writeHead(301, { location: `/${prefix}/` }).end();
		return log(301);
	}
	if (!url.pathname.startsWith(`/${prefix}/`)) {
		res.writeHead(404).end('not found');
		return log(404);
	}
	let rel = decodeURIComponent(url.pathname.slice(prefix.length + 2));
	let base = root;
	if (snapRoot && rel.startsWith('snapshots/')) {
		base = snapRoot;
		rel = rel.slice('snapshots/'.length);
	}
	let file = path.resolve(base, rel);
	if (file !== base && !file.startsWith(base + path.sep)) {
		res.writeHead(403).end();
		return log(403);
	}
	try {
		if (fs.statSync(file).isDirectory()) {
			if (!url.pathname.endsWith('/')) { // like Pages: /codeshow/view → /codeshow/view/
				res.writeHead(301, { location: `${url.pathname}/${url.search}` }).end();
				return log(301);
			}
			file = path.join(file, 'index.html');
		}
		let data = fs.readFileSync(file);
		const type = types[path.extname(file)] || 'application/octet-stream';
		const headers = { 'content-type': type, 'access-control-allow-origin': '*', 'cache-control': 'max-age=600' };
		// Like Pages: text is gzipped for clients that accept it (snapshot blobs are octet-stream: never).
		if (/^(text\/|application\/json|image\/svg)/.test(type) && /\bgzip\b/.test(req.headers['accept-encoding'] || '')) {
			data = zlib.gzipSync(data);
			headers['content-encoding'] = 'gzip';
			headers.vary = 'Accept-Encoding';
		}
		res.writeHead(200, headers).end(data);
		log(200);
	} catch {
		res.writeHead(404).end('not found');
		log(404);
	}
});
server.listen(Number(port), '127.0.0.1', () => console.log(`serving ${root} at http://127.0.0.1:${port}/${prefix}/`));
