import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { LiveSession, applyEdit, bufferText, type LiveEvent, type WSLike } from '../../src/live.ts';
import { clearBlobCache, type Fetcher } from '../../src/verify.ts';
import { byteColToIndex } from '../../src/text.ts';

const sha = (s: string) => createHash('sha256').update(s).digest('hex');
const BASE = 'https://v.test/';
const ID = 'abcdefghijklmnopqrstuvwxyz';

function manifest(files: Record<string, string>) {
	const m = JSON.stringify({ version: 1, title: 't', files: Object.keys(files).sort().map(p => ({ path: p, sha256: sha(files[p]), size: files[p].length })) });
	return { id: sha(m), bytes: m };
}

const st = (seq: number, extra: object = {}) => ({ version: 1, session: ID, title: 'demo', started: '', updated: '', seq, ended: false, ...extra });

/** A fake WebSocket the test drives. */
class FakeWS implements WSLike {
	onopen: ((ev: any) => void) | null = null;
	onmessage: ((ev: { data: any }) => void) | null = null;
	onclose: ((ev: { code: number; reason?: string }) => void) | null = null;
	onerror: ((ev: any) => void) | null = null;
	closed = false;
	url: string;
	constructor(url: string) { this.url = url; }
	open() { this.onopen?.({}); }
	send(m: object) { this.onmessage?.({ data: JSON.stringify(m) }); }
	close() { if (!this.closed) { this.closed = true; this.onclose?.({ code: 1000 }); } }
	drop(code = 1006) { this.closed = true; this.onclose?.({ code }); }
}

const tick = (ms = 5) => new Promise(r => setTimeout(r, ms));

async function until(f: () => boolean, ms = 1000) {
	for (let i = 0; i < ms / 2 && !f(); i++) {
		await tick(2);
	}
	return f();
}

test('applyEdit: line-range edits with versions', () => {
	const b = { v: 1, lines: ['a', 'b', 'c'] };
	assert.ok(applyEdit(b, 2, { s: 1, e: 2, lines: ['B', 'B2'] }));
	assert.deepEqual(b.lines, ['a', 'B', 'B2', 'c']);
	assert.ok(!applyEdit(b, 5, { s: 0, e: 0, lines: ['x'] }), 'version gap');
	assert.ok(!applyEdit(b, 3, { s: 2, e: 9, lines: [] }), 'out of range');
	assert.ok(applyEdit(b, 3, { s: 0, e: 4, lines: [] }));
	assert.deepEqual(b.lines, ['']);
	assert.equal(bufferText({ v: 1, lines: ['x', 'y'] }), 'x\ny\n');
});

test('byteColToIndex: Neovim byte columns to string indexes', () => {
	assert.equal(byteColToIndex('abc', 1), 0);
	assert.equal(byteColToIndex('abc', 3), 2);
	assert.equal(byteColToIndex('héllo', 4), 2); // é is 2 bytes
	assert.equal(byteColToIndex('a😀b', 6), 2 + 1); // 😀: 4 bytes, 2 UTF-16 units
	assert.equal(byteColToIndex('ab', 99), 2);
});

test('ws: state, buffers, edits, cursor, ready prunes stale buffers, reconnect', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	const fetcher: Fetcher = async url => {
		if (url.endsWith(`${m1.id}/manifest.json`)) {
			return new Response(m1.bytes, { status: 200 });
		}
		return new Response('', { status: 404 });
	};
	const sockets: FakeWS[] = [];
	const live = new LiveSession(ID, `${BASE}live/`, `${BASE}snapshots/`, {
		fetcher, sleep: () => tick(1), webSocket: url => { const w = new FakeWS(url); sockets.push(w); return w; },
	});
	const evs: LiveEvent[] = [];
	live.on(e => evs.push(e));
	void live.run();
	await until(() => sockets.length === 1);
	assert.equal(sockets[0].url, `wss://v.test/live/${ID}/ws`);
	const ws = sockets[0];
	ws.open();
	ws.send({ t: 'state', state: st(3, { manifest: m1.id, cursor: { file: 'a.go', line: 1 } }) });
	ws.send({ t: 'buf', path: 'a.go', v: 4, lines: ['package a', '// typing'] });
	ws.send({ t: 'buf', path: 'old.go', v: 1, lines: ['x'] });
	ws.send({ t: 'ready' });
	await until(() => live.buffers.size === 2);
	assert.equal(live.transport, 'ws');
	assert.equal(live.connection, 'live');
	ws.send({ t: 'edit', path: 'a.go', v: 5, s: 1, e: 2, lines: ['// typing more'] });
	await until(() => live.buffers.get('a.go')?.v === 5);
	assert.deepEqual(live.buffers.get('a.go')!.lines, ['package a', '// typing more']);
	const ed = evs.filter(e => e.kind === 'buffer' && e.edit);
	assert.equal(ed.length, 1);
	ws.send({ t: 'cur', cursor: { file: 'a.go', line: 2, col: 4, sel: { line: 2, col: 1, end_line: 2, end_col: 3, mode: 'v' } } });
	await until(() => evs.some(e => e.kind === 'cursor'));
	assert.equal(live.state!.cursor!.line, 2);
	ws.send({ t: 'drop', path: 'a.go' });
	await until(() => !live.buffers.has('a.go'));
	// The connection drops; the new one's burst lacks old.go: it is pruned at "ready".
	ws.drop();
	await until(() => sockets.length === 2);
	sockets[1].open();
	sockets[1].send({ t: 'state', state: st(3, { manifest: m1.id }) });
	sockets[1].send({ t: 'ready' });
	await until(() => live.buffers.size === 0);
	assert.equal(live.buffers.size, 0);
	// An edit that does not fit: reconnect (full resync), never a wrong text.
	sockets[1].send({ t: 'buf', path: 'a.go', v: 1, lines: ['x'] });
	sockets[1].send({ t: 'edit', path: 'a.go', v: 7, s: 0, e: 1, lines: ['y'] });
	await until(() => sockets.length === 3);
	assert.deepEqual(live.buffers.get('a.go')!.lines, ['x']);
	// The end: state ended, buffers gone, the session stops.
	sockets[2].open();
	sockets[2].send({ t: 'state', state: st(9, { ended: true, final: m1.id }) });
	await until(() => evs.some(e => e.kind === 'ended'));
	assert.equal(live.buffers.size, 0);
	live.stop();
});

test('ws: falls back to long-poll when the socket never opens; buffers.json fills live text', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	const calls: string[] = [];
	// the first answer is the reachability check after the second failed open
	const states = [st(1, { manifest: m1.id }), st(1, { manifest: m1.id }), st(1, { manifest: m1.id, live: { seq: 2, buffers: { 'a.go': 3 } }, cursor: { file: 'a.go', line: 2 } })];
	const fetcher: Fetcher = async url => {
		calls.push(url);
		if (url.endsWith(`${m1.id}/manifest.json`)) {
			return new Response(m1.bytes, { status: 200 });
		}
		if (url.includes('/buffers.json')) {
			return new Response(JSON.stringify({ seq: 2, buffers: { 'a.go': { v: 3, text: 'package a\n// unsaved\n' } } }), { status: 200 });
		}
		if (url.includes('/live.json')) {
			const s = states.shift();
			return s ? new Response(JSON.stringify(s), { status: 200 }) : new Promise<Response>(() => { });
		}
		return new Response('', { status: 404 });
	};
	let opened = 0;
	const live = new LiveSession(ID, `${BASE}live/`, `${BASE}snapshots/`, {
		fetcher, sleep: () => tick(1), webSocket: url => { opened++; const w = new FakeWS(url); setTimeout(() => w.drop(1006), 1); return w; },
	});
	const evs: LiveEvent[] = [];
	live.on(e => evs.push(e));
	void live.run();
	await until(() => live.buffers.has('a.go'));
	assert.equal(opened, 2, 'two failed opens, then long-poll');
	assert.equal(live.transport, 'poll');
	assert.deepEqual(live.buffers.get('a.go')!.lines, ['package a', '// unsaved']);
	assert.ok(calls.some(u => u.includes('&lafter=0')), calls.join('\n'));
	assert.ok(evs.some(e => e.kind === 'cursor'), 'a live-only change reports the cursor');
	live.stop();
});

test('ws: an outage (nothing answers) keeps trying the WebSocket instead of falling back', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	let down = true;
	const fetcher: Fetcher = async url => {
		if (down) {
			throw new TypeError('network down');
		}
		if (url.endsWith(`${m1.id}/manifest.json`)) {
			return new Response(m1.bytes, { status: 200 });
		}
		return new Response(JSON.stringify(st(1, { manifest: m1.id })), { status: 200 });
	};
	let opened = 0;
	const live = new LiveSession(ID, `${BASE}live/`, `${BASE}snapshots/`, {
		fetcher, sleep: () => tick(1), webSocket: url => {
			opened++;
			const w = new FakeWS(url);
			setTimeout(() => {
				if (down) {
					w.drop(1006);
				} else {
					w.open();
					w.send({ t: 'state', state: st(1, { manifest: m1.id }) });
					w.send({ t: 'ready' });
				}
			}, 1);
			return w;
		},
	});
	void live.run();
	assert.ok(await until(() => opened >= 6), 'keeps trying the WebSocket while nothing answers');
	down = false;
	await until(() => live.connection === 'live');
	assert.equal(live.transport, 'ws');
	assert.equal(live.connection, 'live');
	live.stop();
});

test('ws: a socket that never answers (a proxy holding the upgrade) falls back to long-poll at once', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	const fetcher: Fetcher = async url => {
		if (url.endsWith(`${m1.id}/manifest.json`)) {
			return new Response(m1.bytes, { status: 200 });
		}
		if (url.includes('/live.json')) {
			return url.includes('after=') ? new Promise<Response>(() => { }) : new Response(JSON.stringify(st(1, { manifest: m1.id })), { status: 200 });
		}
		return new Response('', { status: 404 });
	};
	let opened = 0;
	const live = new LiveSession(ID, `${BASE}live/`, `${BASE}snapshots/`, {
		fetcher, sleep: () => tick(1), wsFirstMs: 30, webSocket: url => { opened++; return new FakeWS(url); }, // never opens, never errors
	});
	void live.run();
	assert.ok(await until(() => live.connection === 'live', 2000), live.connection);
	assert.equal(live.transport, 'poll');
	assert.equal(opened, 1, 'one hung socket is enough to know');
	live.stop();
});

test('ws: a 4404 close reads live.json and reports gone', async () => {
	const fetcher: Fetcher = async url => new Response('{"error":"no such session"}', { status: url.includes('live.json') ? 404 : 404 });
	const sockets: FakeWS[] = [];
	const live = new LiveSession(ID, `${BASE}live/`, `${BASE}snapshots/`, {
		fetcher, sleep: () => tick(1), webSocket: url => { const w = new FakeWS(url); sockets.push(w); return w; },
	});
	const evs: LiveEvent[] = [];
	live.on(e => evs.push(e));
	void live.run();
	await until(() => sockets.length === 1);
	sockets[0].open();
	sockets[0].drop(4404);
	assert.ok(await until(() => evs.some(e => e.kind === 'gone')));
	live.stop();
});
