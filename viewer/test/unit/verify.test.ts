import { test, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { HttpError, IntegrityError, Snapshot, clearBlobCache, isSafeRelativePath, parseManifest, sha256Hex, type Fetcher } from '../../src/verify.ts';

const enc = new TextEncoder();
const sha = (b: Uint8Array | string) => createHash('sha256').update(b).digest('hex');
const BASE = 'https://viewer.test/codeshow/snapshots/';

/** A fake server: url → bytes (or a status number). Records every request. */
function server(routes: Record<string, Uint8Array | string | number>) {
	const seen: string[] = [];
	const fetcher: Fetcher = async url => {
		seen.push(url);
		const r = routes[url];
		if (r === undefined) {
			return new Response('not found', { status: 404 });
		}
		if (typeof r === 'number') {
			return new Response('', { status: r });
		}
		return new Response(typeof r === 'string' ? enc.encode(r) : r, { status: 200 });
	};
	return { fetcher, seen };
}

function snapshotFixture(files: Record<string, string>, title = 'demo') {
	const entries = Object.keys(files).sort().map(p => ({ path: p, sha256: sha(files[p]), size: enc.encode(files[p]).length }));
	const manifest = JSON.stringify({ version: 1, title, started: '2026-12-14T09:00:00Z', ended: '2026-12-14T10:00:00Z', files: entries });
	const id = sha(manifest);
	const routes: Record<string, Uint8Array | string | number> = { [`${BASE}${id}/manifest.json`]: manifest };
	for (const e of entries) {
		routes[`${BASE}${id}/blobs/${e.sha256}`] = files[e.path];
	}
	return { id, manifest, entries, routes };
}

beforeEach(() => clearBlobCache());

test('sha256Hex matches node crypto', async () => {
	assert.equal(await sha256Hex(enc.encode('hello')), sha('hello'));
	assert.equal(await sha256Hex(new Uint8Array()), sha(''));
});

test('isSafeRelativePath', () => {
	for (const ok of ['a', 'a/b.txt', '.github/x.yml', 'a..b/c']) {
		assert.ok(isSafeRelativePath(ok), ok);
	}
	for (const bad of ['', '/abs', 'a//b', 'a/./b', '../x', 'a/..', 'a\\b', 'a\0b', 'x/', 5, null]) {
		assert.ok(!isSafeRelativePath(bad), String(bad));
	}
});

test('parseManifest validates entries', () => {
	const good = { version: 1, title: 't', files: [{ path: 'a.txt', sha256: 'a'.repeat(64), size: 1 }] };
	assert.equal(parseManifest(enc.encode(JSON.stringify(good))).files.length, 1);
	const bad = (m: unknown, re: RegExp) => assert.throws(() => parseManifest(enc.encode(JSON.stringify(m))), (e: any) => e instanceof IntegrityError && re.test(e.message));
	bad({ version: 2, files: [] }, /unsupported/);
	bad({ version: 1 }, /unsupported/);
	bad({ version: 1, files: [{ path: '../x', sha256: 'a'.repeat(64), size: 1 }] }, /invalid entry/);
	bad({ version: 1, files: [{ path: 'x', sha256: 'XYZ', size: 1 }] }, /invalid entry/);
	bad({ version: 1, files: [{ path: 'x', sha256: 'a'.repeat(64), size: -1 }] }, /invalid entry/);
	bad({ version: 1, files: [{ path: 'x', sha256: 'a'.repeat(64), size: 1 }, { path: 'x', sha256: 'b'.repeat(64), size: 1 }] }, /twice/);
	bad({ version: 1, files: [{ path: 'x', sha256: 'a'.repeat(64), size: 1 }, { path: 'x/y', sha256: 'b'.repeat(64), size: 1 }] }, /file and a folder/);
	assert.throws(() => parseManifest(enc.encode('{nope')), IntegrityError);
});

test('Snapshot.load verifies the manifest bytes against the id', async () => {
	const fx = snapshotFixture({ 'README.md': '# hi\n', 'src/a.go': 'package a\n' });
	const { fetcher } = server(fx.routes);
	const snap = await Snapshot.load(fx.id, BASE, fetcher);
	assert.equal(snap.manifest.title, 'demo');
	assert.deepEqual([...snap.files.keys()], ['README.md', 'src/a.go']);
	assert.equal(new TextDecoder().decode(await snap.read('src/a.go')), 'package a\n');
});

test('Snapshot.load: tampered manifest is an IntegrityError, nothing parsed', async () => {
	const fx = snapshotFixture({ 'a.txt': 'a' });
	const tampered = fx.manifest.replace('"demo"', '"evil"');
	const { fetcher } = server({ [`${BASE}${fx.id}/manifest.json`]: tampered });
	await assert.rejects(Snapshot.load(fx.id, BASE, fetcher), (e: any) => e instanceof IntegrityError && /manifest hash mismatch/.test(e.message));
});

test('Snapshot.load: re-serialised (but equivalent) JSON still fails: bytes are what count', async () => {
	const fx = snapshotFixture({ 'a.txt': 'a' });
	const pretty = JSON.stringify(JSON.parse(fx.manifest), null, 2);
	const { fetcher } = server({ [`${BASE}${fx.id}/manifest.json`]: pretty });
	await assert.rejects(Snapshot.load(fx.id, BASE, fetcher), IntegrityError);
});

test('Snapshot.load: HTTP errors carry the status and a clear message', async () => {
	const id = 'c'.repeat(64);
	for (const [status, re] of [[404, /not found/], [451, /taken down/], [429, /Too many/], [500, /HTTP 500/]] as const) {
		const { fetcher } = server({ [`${BASE}${id}/manifest.json`]: status });
		await assert.rejects(Snapshot.load(id, BASE, fetcher), (e: any) => e instanceof HttpError && e.status === status && re.test(e.message));
	}
	await assert.rejects(Snapshot.load('not-a-hash', BASE, server({}).fetcher), IntegrityError);
	const failing: Fetcher = async () => { throw new TypeError('Failed to fetch'); };
	await assert.rejects(Snapshot.load(id, BASE, failing), (e: any) => e instanceof HttpError && e.status === 0);
});

test('blobs: tampered content is an IntegrityError and is never cached', async () => {
	const fx = snapshotFixture({ 'a.txt': 'original\n' });
	const routes = { ...fx.routes, [`${BASE}${fx.id}/blobs/${fx.entries[0].sha256}`]: 'tampered\n' };
	const s1 = server(routes);
	const snap = await Snapshot.load(fx.id, BASE, s1.fetcher);
	await assert.rejects(snap.read('a.txt'), (e: any) => e instanceof IntegrityError && /file hash mismatch/.test(e.message));
	// A second read fetches again (no poisoned cache).
	await assert.rejects(snap.read('a.txt'), IntegrityError);
	assert.equal(s1.seen.filter(u => u.includes('/blobs/')).length, 2);
});

test('blobs: verified content is cached by hash across snapshots', async () => {
	const fx = snapshotFixture({ 'a.txt': 'same\n' });
	const s = server(fx.routes);
	const snap = await Snapshot.load(fx.id, BASE, s.fetcher);
	await snap.read('a.txt');
	await snap.read('a.txt');
	assert.equal(s.seen.filter(u => u.includes('/blobs/')).length, 1);
	await assert.rejects(snap.read('missing.txt'), HttpError);
});

test('only same-origin relative URLs are requested', async () => {
	const fx = snapshotFixture({ 'a.txt': 'x', 'b/c.txt': 'y' });
	const s = server(fx.routes);
	const snap = await Snapshot.load(fx.id, BASE, s.fetcher);
	await snap.read('a.txt');
	await snap.read('b/c.txt');
	assert.ok(s.seen.every(u => u.startsWith(BASE)), s.seen.join(' '));
});
