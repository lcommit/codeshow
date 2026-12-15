import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { LiveSession, type LiveEvent } from '../../src/live.ts';
import { IntegrityError, clearBlobCache, type Fetcher } from '../../src/verify.ts';

const sha = (s: string) => createHash('sha256').update(s).digest('hex');
const BASE = 'https://v.test/';
const ID = 'abcdefghijklmnopqrstuvwxyz';

function manifest(files: Record<string, string>) {
	const m = JSON.stringify({ version: 1, title: 't', files: Object.keys(files).sort().map(p => ({ path: p, sha256: sha(files[p]), size: files[p].length })) });
	return { id: sha(m), bytes: m };
}

/** A scripted server: live.json answers come from `states` in order; manifests from `manifests`. */
function script(states: (object | number | Error)[], manifests: Record<string, string>) {
	const calls: string[] = [];
	const fetcher: Fetcher = async url => {
		calls.push(url);
		if (url.includes('/live.json')) {
			const s = states.shift();
			if (s === undefined) {
				return new Promise(() => { }); // hang (long-poll with nothing new)
			}
			if (s instanceof Error) {
				throw s;
			}
			if (typeof s === 'number') {
				return new Response('{}', { status: s });
			}
			return new Response(JSON.stringify(s), { status: 200 });
		}
		const m = /snapshots\/([0-9a-f]{64})\/manifest\.json$/.exec(url);
		if (m && manifests[m[1]] !== undefined) {
			return new Response(manifests[m[1]], { status: 200 });
		}
		return new Response('', { status: 404 });
	};
	return { fetcher, calls };
}

const st = (seq: number, extra: object = {}) => ({ version: 1, session: ID, title: 'demo', started: '', updated: '', seq, ended: false, ...extra });

async function collect(live: LiveSession, until: (evs: LiveEvent[]) => boolean) {
	const evs: LiveEvent[] = [];
	live.on(e => evs.push(e));
	void live.run();
	for (let i = 0; i < 200 && !until(evs); i++) {
		await new Promise(r => setTimeout(r, 2));
	}
	live.stop();
	return evs;
}

test('live: loads and verifies manifests, reports state and cursor, long-polls with after/wait', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	const m2 = manifest({ 'a.go': 'package a // v2\n', 'b.go': 'package b\n' });
	const { fetcher, calls } = script([
		st(1, { manifest: m1.id, cursor: { file: 'a.go', line: 1 } }),
		st(2, { manifest: m2.id, cursor: { file: 'b.go', line: 1 } }),
	], { [m1.id]: m1.bytes, [m2.id]: m2.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.filter(x => x.kind === 'state').length >= 2);
	const kinds = evs.map(e => e.kind);
	assert.deepEqual(kinds.filter(k => k !== 'connection'), ['snapshot', 'state', 'snapshot', 'state']);
	assert.equal(live.snapshot!.id, m2.id);
	assert.ok(live.snapshot!.files.has('b.go'));
	assert.equal(calls[0], `${BASE}live/${ID}/live.json`);
	assert.ok(calls.some(u => u.endsWith('/live.json?after=1&wait=25&lafter=0')), calls.join('\n'));
	assert.ok(calls.every(u => u.startsWith(BASE)));
});

test('live: a cursor-only change does not reload the manifest', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher, calls } = script([
		st(1, { manifest: m1.id, cursor: { file: 'a.go', line: 1 } }),
		st(2, { manifest: m1.id, cursor: { file: 'a.go', line: 9 } }),
	], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.filter(x => x.kind === 'state').length >= 2);
	assert.equal(evs.filter(e => e.kind === 'snapshot').length, 1);
	assert.equal(calls.filter(u => u.includes('manifest.json')).length, 1);
});

test('live: reports the editor field (closed, no cursor) and its return with a new cursor', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher, calls } = script([
		st(1, { manifest: m1.id, cursor: { file: 'a.go', line: 1 } }),
		st(2, { manifest: m1.id, editor: 'closed' }),
		st(3, { manifest: m1.id, cursor: { file: 'a.go', line: 5 } }),
	], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.filter(x => x.kind === 'state').length >= 3);
	const states = evs.flatMap(e => (e.kind === 'state' ? [e.state] : []));
	assert.deepEqual(states.map(s => [s.editor, s.cursor?.line]), [[undefined, 1], ['closed', undefined], [undefined, 5]]);
	assert.equal(calls.filter(u => u.includes('manifest.json')).length, 1);
});

test('live: a tampered first manifest is fatal and nothing is shown', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher } = script([st(1, { manifest: m1.id })], { [m1.id]: m1.bytes.replace('"t"', '"evil"') });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.some(x => x.kind === 'error'));
	const err = evs.find(e => e.kind === 'error') as Extract<LiveEvent, { kind: 'error' }>;
	assert.ok(err.fatal);
	assert.ok(err.error instanceof IntegrityError);
	assert.equal(live.snapshot, undefined);
	assert.equal(live.connection, 'failed');
});

test('live: a tampered later manifest is reported, the last verified snapshot stays, then it recovers', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const m2 = manifest({ 'a.go': 'y' });
	const manifests: Record<string, string> = { [m1.id]: m1.bytes, [m2.id]: m2.bytes.replace('"t"', '"evil"') };
	const { fetcher } = script([st(1, { manifest: m1.id }), st(2, { manifest: m2.id })], manifests);
	const sleeps: number[] = [];
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', {
		fetcher, sleep: async ms => { sleeps.push(ms); manifests[m2.id] = m2.bytes; },
	});
	// after the failure the session re-reads the state from scratch; give it the good one again
	const evs = await collect(live, e => e.some(x => x.kind === 'error'));
	const err = evs.find(e => e.kind === 'error') as Extract<LiveEvent, { kind: 'error' }>;
	assert.equal(err.fatal, false);
	assert.ok(err.error instanceof IntegrityError);
	assert.equal(live.snapshot!.id, m1.id);
	assert.deepEqual(sleeps.slice(0, 1), [1000]);
});

test('live: network errors back off 1 s → 10 s and reconnect', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const fail = () => new TypeError('Failed to fetch');
	const { fetcher } = script([fail(), fail(), fail(), fail(), fail(), st(1, { manifest: m1.id })], { [m1.id]: m1.bytes });
	const sleeps: number[] = [];
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async ms => { sleeps.push(ms); } });
	const evs = await collect(live, e => e.some(x => x.kind === 'state'));
	assert.deepEqual(sleeps, [1000, 2000, 4000, 8000, 10000]);
	assert.ok(evs.some(e => e.kind === 'connection' && e.connection === 'reconnecting'));
	assert.equal(live.connection, 'live');
});

test('live: 404 and 451 on live.json are final (404 = gone, 451 = fatal error); a 404 on a pruned manifest is not', async () => {
	{
		const { fetcher, calls } = script([404], {});
		const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
		const evs = await collect(live, e => e.some(x => x.kind === 'gone'));
		assert.ok(evs.some(e => e.kind === 'gone'), 'status 404');
		assert.equal(calls.length, 1);
	}
	{
		const { fetcher } = script([451], {});
		const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
		const evs = await collect(live, e => e.some(x => x.kind === 'error'));
		const err = evs.find(e => e.kind === 'error') as Extract<LiveEvent, { kind: 'error' }>;
		assert.ok(err.fatal, 'status 451');
	}
	const m1 = manifest({ 'a.go': 'x' });
	const gone = 'f'.repeat(64);
	const { fetcher } = script([st(1, { manifest: m1.id }), st(2, { manifest: gone }), st(3, { manifest: m1.id })], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.filter(x => x.kind === 'state').length >= 2);
	assert.ok(evs.some(e => e.kind === 'error' && !e.fatal));
	assert.notEqual(live.connection, 'failed');
});

test('live: end names the final snapshot', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const fin = 'e'.repeat(64);
	const { fetcher } = script([st(1, { manifest: m1.id }), st(2, { ended: true, final: fin })], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.some(x => x.kind === 'ended'));
	const ended = evs.find(e => e.kind === 'ended') as Extract<LiveEvent, { kind: 'ended' }>;
	assert.equal(ended.final, fin);
	assert.equal(live.connection, 'ended');
});

test('live: an invalid hash in live.json is rejected', async () => {
	const { fetcher } = script([st(1, { manifest: '../../etc' })], {});
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.some(x => x.kind === 'error'));
	assert.ok(evs.some(e => e.kind === 'error' && e.error instanceof IntegrityError && e.fatal));
});

test('live: an ended state without a final snapshot stops polling (no busy loop)', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher, calls } = script([st(1, { manifest: m1.id }), st(2, { ended: true }), st(3, { ended: true }), st(4, { ended: true })], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });
	const evs = await collect(live, e => e.some(x => x.kind === 'error'));
	await new Promise(r => setTimeout(r, 20));
	assert.ok(evs.some(e => e.kind === 'error' && e.fatal));
	assert.equal(calls.filter(u => u.includes('live.json')).length, 2);
	assert.equal(live.connection, 'ended');
});

test('live: loadFrozen retries network/server errors with backoff, then verifies', async () => {
	const m = manifest({ 'a.go': 'x' });
	let n = 0;
	const fetcher: Fetcher = async () => {
		n++;
		if (n === 1) {
			throw new TypeError('Failed to fetch');
		}
		if (n === 2) {
			return new Response('', { status: 503 });
		}
		return new Response(m.bytes, { status: 200 });
	};
	const sleeps: number[] = [];
	const retries: string[] = [];
	const snap = await LiveSession.loadFrozen(m.id, BASE + 'snapshots/', fetcher, {
		sleep: async ms => { sleeps.push(ms); }, onRetry: e => retries.push(e.message),
	});
	assert.equal(snap.id, m.id);
	assert.deepEqual(sleeps, [1000, 2000]);
	assert.equal(retries.length, 2);
});

test('live: loadFrozen gives up at once on a hash mismatch, 404 or 451', async () => {
	const m = manifest({ 'a.go': 'x' });
	const tampered: Fetcher = async () => new Response(m.bytes.replace('"t"', '"evil"'), { status: 200 });
	await assert.rejects(LiveSession.loadFrozen(m.id, BASE + 'snapshots/', tampered, { sleep: async () => assert.fail('no retry') }), IntegrityError);
	for (const status of [404, 451]) {
		const f: Fetcher = async () => new Response('', { status });
		await assert.rejects(LiveSession.loadFrozen(m.id, BASE + 'snapshots/', f, { sleep: async () => assert.fail('no retry') }), (e: any) => e.status === status);
	}
	// cancelled: the error surfaces instead of retrying forever
	const down: Fetcher = async () => { throw new TypeError('Failed to fetch'); };
	await assert.rejects(LiveSession.loadFrozen(m.id, BASE + 'snapshots/', down, { sleep: async () => { }, cancelled: () => true }));
});

test('live: held long-polls that keep failing while plain reads work switch to polling (no ?after)', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const cut = () => new TypeError('Failed to fetch'); // a proxy that cuts held requests
	const { fetcher, calls } = script([st(1, { manifest: m1.id }), cut(), st(1, { manifest: m1.id }), cut(), st(1, { manifest: m1.id }), st(2, { manifest: m1.id }), st(3, { manifest: m1.id })], { [m1.id]: m1.bytes });
	const sleeps: number[] = [];
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, heldMs: 0, pollIntervalMs: 1234, sleep: async ms => { sleeps.push(ms); } });
	await collect(live, () => live.polling && calls.filter(u => u.endsWith('/live.json')).length >= 5);
	assert.ok(live.polling);
	const reads = calls.filter(u => u.includes('/live.json'));
	assert.deepEqual(reads.slice(0, 4).map(u => u.includes('?after=')), [false, true, false, true], reads.join('\n'));
	assert.ok(reads.slice(4).every(u => !u.includes('?after=')), reads.join('\n'));
	assert.ok(sleeps.includes(1234));
});

test('live: one failed long-poll does not switch to polling; short failures do not count', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const cut = () => new TypeError('Failed to fetch');
	const { fetcher } = script([st(1, { manifest: m1.id }), cut(), st(1, { manifest: m1.id }), cut(), st(1, { manifest: m1.id }), st(2, { manifest: m1.id })], { [m1.id]: m1.bytes });
	const live = new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, heldMs: 60_000, sleep: async () => { } });
	await collect(live, e => e.filter(x => x.kind === 'state').length >= 2);
	assert.equal(live.polling, false);
});
