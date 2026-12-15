#!/usr/bin/env node
// Dev/test helper: freeze a folder into a codeshow snapshot (the Go server is the real producer).
//   node make-snapshot.mjs <source-dir> <snapshots-dir> [title]
// Writes <snapshots-dir>/<id>/manifest.json and <snapshots-dir>/<id>/blobs/<sha256>, prints <id>.
// No exclusion rules here: point it only at fixture folders.
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';

const [src, outRoot, title = path.basename(path.resolve(process.argv[2] || '.'))] = process.argv.slice(2);
if (!src || !outRoot) {
	console.error('usage: make-snapshot.mjs <source-dir> <snapshots-dir> [title]');
	process.exit(2);
}

const sha256 = buf => crypto.createHash('sha256').update(buf).digest('hex');

function walk(dir, rel = '') {
	const out = [];
	for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
		if (ent.name === '.git') {
			continue;
		}
		const r = rel ? `${rel}/${ent.name}` : ent.name;
		if (ent.isDirectory()) {
			out.push(...walk(path.join(dir, ent.name), r));
		} else if (ent.isFile()) {
			out.push(r);
		}
	}
	return out;
}

const paths = walk(src).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
const blobs = new Map();
const files = paths.map(p => {
	const bytes = fs.readFileSync(path.join(src, p));
	const h = sha256(bytes);
	blobs.set(h, bytes);
	return { path: p, sha256: h, size: bytes.length };
});
const now = new Date().toISOString().replace(/\.\d+Z$/, 'Z');
const manifest = Buffer.from(JSON.stringify({ version: 1, title, started: now, ended: now, files }));
const id = sha256(manifest);
const dir = path.join(outRoot, id);
fs.mkdirSync(path.join(dir, 'blobs'), { recursive: true });
fs.writeFileSync(path.join(dir, 'manifest.json'), manifest);
for (const [h, bytes] of blobs) {
	fs.writeFileSync(path.join(dir, 'blobs', h), bytes);
}
console.log(id);
