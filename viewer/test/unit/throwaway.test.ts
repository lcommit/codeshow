// Throwaway sessions in the live client: a deleted session (ended + throwaway, no final) and a
// dead link (live.json 404) both end as one 'gone' event; nothing else changes for normal sessions.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { GONE_TEXT, GONE_TITLE, LiveSession, sessionGone, type LiveEvent } from '../../src/live.ts';
import { HttpError, IntegrityError, clearBlobCache, type Fetcher } from '../../src/verify.ts';

const sha = (s: string) => createHash('sha256').update(s).digest('hex');
const BASE = 'https://v.test/';
const ID = 'abcdefghijklmnopqrstuvwxyz';

function manifest(files: Record<string, string>) {
	const m = JSON.stringify({ version: 1, title: 't', files: Object.keys(files).sort().map(p => ({ path: p, sha256: sha(files[p]), size: files[p].length })) });
	return { id: sha(m), bytes: m };
}

function script(states: (object | number)[], manifests: Record<string, string>) {
	const calls: string[] = [];
	const fetcher: Fetcher = async url => {
		calls.push(url);
		if (url.includes('/live.json')) {
			const s = states.shift();
			if (s === undefined) {
				return new Promise(() => { });
			}
			if (typeof s === 'number') {
				return new Response('{"error":"not found"}', { status: s });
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
// What waiting viewers receive once when a throwaway session is deleted (CONTRACT.md).
const deleted = (seq: number) => ({ version: 1, session: ID, seq, ended: true, throwaway: true });

async function collect(live: LiveSession, until: (evs: LiveEvent[]) => boolean) {
	const evs: LiveEvent[] = [];
	live.on(e => evs.push(e));
	void live.run();
	for (let i = 0; i < 200 && !until(evs); i++) {
		await new Promise(r => setTimeout(r, 2));
	}
	await new Promise(r => setTimeout(r, 10)); // anything after the stop would show up here
	live.stop();
	return evs;
}

const newLive = (fetcher: Fetcher) => new LiveSession(ID, BASE + 'live/', BASE + 'snapshots/', { fetcher, sleep: async () => { } });

test('sessionGone: ended throwaway without final, and live.json 404, are gone; nothing else is', () => {
	assert.equal(sessionGone(deleted(3)), true);
	assert.equal(sessionGone(new HttpError(404, 'live session not found (HTTP 404)', true)), true);
	// a normal end (final snapshot), a live throwaway session, a non-throwaway end without final (D76)
	assert.equal(sessionGone(st(3, { ended: true, final: 'e'.repeat(64) })), false);
	assert.equal(sessionGone(st(3, { ended: true, throwaway: true, final: 'e'.repeat(64) })), false);
	assert.equal(sessionGone(st(3, { throwaway: true })), false);
	assert.equal(sessionGone(st(3, { ended: true })), false);
	assert.equal(sessionGone(st(3, { ended: true, throwaway: 'yes' })), false);
	// a taken-down session (451), a pruned manifest (non-fatal 404), network and integrity errors
	assert.equal(sessionGone(new HttpError(451, 'taken down', true)), false);
	assert.equal(sessionGone(new HttpError(404, 'snapshot not found (HTTP 404)')), false);
	assert.equal(sessionGone(new HttpError(0, 'network')), false);
	assert.equal(sessionGone(new IntegrityError('bad')), false);
	assert.equal(sessionGone(undefined), false);
	assert.equal(sessionGone(null), false);
});

test('throwaway: live.json says throwaway while live; the state carries it', async () => {
	clearBlobCache();
	const m1 = manifest({ 'a.go': 'package a\n' });
	const { fetcher } = script([st(1, { manifest: m1.id, throwaway: true, cursor: { file: 'a.go', line: 1 } })], { [m1.id]: m1.bytes });
	const live = newLive(fetcher);
	const evs = await collect(live, e => e.some(x => x.kind === 'state'));
	const s = evs.find(e => e.kind === 'state') as Extract<LiveEvent, { kind: 'state' }>;
	assert.equal(s.state.throwaway, true);
	assert.equal(live.connection, 'live');
	assert.ok(!evs.some(e => e.kind === 'gone' || e.kind === 'error'));
});

test('throwaway: the delete event ({ended, throwaway}, no final) is one gone event and polling stops', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher, calls } = script([st(1, { manifest: m1.id, throwaway: true }), deleted(2), deleted(3), 404], { [m1.id]: m1.bytes });
	const live = newLive(fetcher);
	const evs = await collect(live, e => e.some(x => x.kind === 'gone'));
	assert.equal(evs.filter(e => e.kind === 'gone').length, 1);
	assert.ok(!evs.some(e => e.kind === 'error' || e.kind === 'ended'), JSON.stringify(evs.map(e => e.kind)));
	assert.equal(calls.filter(u => u.includes('live.json')).length, 2, 'no polling after the end');
	assert.equal(live.connection, 'ended');
});

test('throwaway: a live.json 404 mid-session (deleted while we were reconnecting) is gone, not an error', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const { fetcher, calls } = script([st(1, { manifest: m1.id, throwaway: true }), 404, st(2, { manifest: m1.id })], { [m1.id]: m1.bytes });
	const live = newLive(fetcher);
	const evs = await collect(live, e => e.some(x => x.kind === 'gone'));
	assert.equal(evs.filter(e => e.kind === 'gone').length, 1);
	assert.ok(!evs.some(e => e.kind === 'error'));
	assert.equal(calls.filter(u => u.includes('live.json')).length, 2);
	assert.equal(live.connection, 'ended');
});

test('throwaway: a manifest 404 is still not gone (re-reads live.json; gone only when it is 404 too)', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const pruned = 'f'.repeat(64);
	const { fetcher } = script([st(1, { manifest: m1.id, throwaway: true }), st(2, { manifest: pruned, throwaway: true }), 404], { [m1.id]: m1.bytes });
	const live = newLive(fetcher);
	const evs = await collect(live, e => e.some(x => x.kind === 'gone'));
	const kinds = evs.map(e => e.kind).filter(k => k !== 'connection');
	assert.deepEqual(kinds, ['snapshot', 'state', 'error', 'gone']);
	assert.equal((evs.find(e => e.kind === 'error') as Extract<LiveEvent, { kind: 'error' }>).fatal, false);
});

test('throwaway: a 404 on the very first live.json is gone (the dead-link page); 451 is still fatal', async () => {
	const live = newLive(script([404], {}).fetcher);
	await assert.rejects(live.fetchState(undefined), (e: unknown) => sessionGone(e));
	const evs = await collect(newLive(script([404], {}).fetcher), e => e.some(x => x.kind === 'gone'));
	assert.deepEqual(evs.map(e => e.kind).filter(k => k !== 'connection'), ['gone']);
	const taken = await collect(newLive(script([451], {}).fetcher), e => e.some(x => x.kind === 'error'));
	const err = taken.find(e => e.kind === 'error') as Extract<LiveEvent, { kind: 'error' }>;
	assert.ok(err.fatal);
	assert.ok(!sessionGone(err.error));
	assert.ok(!taken.some(e => e.kind === 'gone'));
});

test('throwaway: normal sessions are unchanged (end with final → ended; end without final → D76 error)', async () => {
	const m1 = manifest({ 'a.go': 'x' });
	const fin = 'e'.repeat(64);
	const a = await collect(newLive(script([st(1, { manifest: m1.id }), st(2, { ended: true, final: fin })], { [m1.id]: m1.bytes }).fetcher), e => e.some(x => x.kind === 'ended'));
	assert.ok(a.some(e => e.kind === 'ended' && e.final === fin));
	assert.ok(!a.some(e => e.kind === 'gone'));
	const b = await collect(newLive(script([st(1, { manifest: m1.id }), st(2, { ended: true })], { [m1.id]: m1.bytes }).fetcher), e => e.some(x => x.kind === 'error'));
	assert.ok(b.some(e => e.kind === 'error' && e.fatal));
	assert.ok(!b.some(e => e.kind === 'gone'));
});

test('throwaway: the gone page text names no session and says the session has ended', () => {
	assert.equal(GONE_TITLE, "This stream's code session has ended");
	assert.ok(!/throwaway|deleted|exist|not found|404/i.test(GONE_TITLE + GONE_TEXT), 'no hint whether the link ever existed');
});
