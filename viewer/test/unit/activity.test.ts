import { test } from 'node:test';
import assert from 'node:assert/strict';
import { ActivityApi, ApiError, InstanceWatcher, apiBase, choose, toBind, type InstanceSession, type InstanceState } from '../../src/activity.ts';
import type { Fetcher } from '../../src/verify.ts';

const sess = (id: string, user = 'u' + id, mine = false): InstanceSession => ({ id, title: 't' + id, started: '', user: { id: user, name: user }, mine });
const state = (sessions: InstanceSession[], you: Partial<InstanceState['you']> = {}, etag = 'e'): InstanceState => ({
	etag, instance: 'i-1', you: { id: '1', name: 'me', streamer: false, live: [], bound: [], ...you }, sessions,
});

test('choose: nobody streaming → waiting (streamer / binding flags)', () => {
	assert.deepEqual(choose(state([]), {}), { kind: 'waiting', streamer: false, binding: false });
	assert.deepEqual(choose(state([], { streamer: true }), {}), { kind: 'waiting', streamer: true, binding: false });
	assert.deepEqual(choose(state([], { streamer: true, live: ['a'] }), {}), { kind: 'waiting', streamer: true, binding: true });
});

test('choose: one session is shown; several → picker; the one on screen or picked stays', () => {
	const a = sess('a'), b = sess('b');
	assert.deepEqual(choose(state([a]), {}), { kind: 'session', session: a });
	assert.deepEqual(choose(state([a, b]), {}), { kind: 'picker', sessions: [a, b] });
	assert.deepEqual(choose(state([a, b]), { picked: 'b' }), { kind: 'session', session: b });
	// a second streamer joins while a is on screen: a stays
	assert.deepEqual(choose(state([a, b]), { current: 'a' }), { kind: 'session', session: a });
	// a streamer sees their own session first
	const mine = sess('m', 'me', true);
	assert.deepEqual(choose(state([a, mine]), {}), { kind: 'session', session: mine });
	// a picked session that is gone: the remaining one
	assert.deepEqual(choose(state([a]), { picked: 'b' }), { kind: 'session', session: a });
});

test('choose: a session that ended on screen keeps the ended page until its streamer starts again', () => {
	const a = sess('a', 'alice'), b = sess('b', 'bob'), a2 = sess('a2', 'alice');
	assert.deepEqual(choose(state([a]), { ended: 'a', endedBy: 'alice' }), { kind: 'ended', next: false });
	assert.deepEqual(choose(state([]), { ended: 'a', endedBy: 'alice' }), { kind: 'ended', next: false });
	// another streamer is live (known before or only learnt of after the end): offered, never switched to
	assert.deepEqual(choose(state([a, b]), { ended: 'a', endedBy: 'alice' }), { kind: 'ended', next: true });
	assert.deepEqual(choose(state([b]), { ended: 'a', endedBy: 'alice' }), { kind: 'ended', next: true });
	// the same streamer starts again: show it
	assert.deepEqual(choose(state([a2]), { ended: 'a', endedBy: 'alice' }), { kind: 'session', session: a2 });
	assert.deepEqual(choose(state([b, a2]), { ended: 'a', endedBy: 'alice' }), { kind: 'session', session: a2 });
	// the viewer asks for another stream (ended cleared): the usual choice
	assert.deepEqual(choose(state([b]), {}), { kind: 'session', session: b });
});

test('toBind: only the caller\'s live sessions not bound here yet', () => {
	assert.deepEqual(toBind(state([], { live: ['a', 'b'], bound: ['a'] })), ['b']);
	assert.deepEqual(toBind(state([])), []);
});

test('apiBase: /.proxy/ inside Discord, the page folder outside', () => {
	assert.equal(apiBase({ origin: 'https://123.discordsays.com', href: 'https://123.discordsays.com/?frame_id=f&instance_id=i', search: '?frame_id=f&instance_id=i' }).href,
		'https://123.discordsays.com/.proxy/');
	assert.equal(apiBase({ origin: 'https://s.test', href: 'https://s.test/discord/?x=1', search: '?x=1' }).href, 'https://s.test/discord/');
});

test('ActivityApi: bearer token on every call, no cookies; a 401 re-authenticates once and retries', async () => {
	const seen: { url: string; auth?: string; creds?: string }[] = [];
	let valid = 'old';
	const raw: Fetcher = async (url, init: any = {}) => {
		const auth = init.headers?.Authorization;
		seen.push({ url, auth, creds: init.credentials });
		if (url.endsWith('api/token')) {
			return new Response(JSON.stringify({ access_token: 'dsc', token: 'old', expires_in: 3600, user: { id: '1', name: 'me' } }));
		}
		if (url.endsWith('api/refresh')) {
			valid = 'new';
			return new Response(JSON.stringify({ token: 'new', expires_in: 3600 }));
		}
		if (auth !== `Bearer ${valid}`) {
			return new Response('{"error":"expired"}', { status: 401 });
		}
		return new Response(JSON.stringify(state([])));
	};
	const api = new ActivityApi(new URL('https://a.test/.proxy/'), raw);
	await api.exchange('code', 'i-1');
	assert.equal(api.token, 'old');
	assert.equal(seen[0].auth, undefined, 'the code exchange carries no token');
	valid = 'rotated'; // the server refuses the old one
	let reauths = 0;
	api.reauth = async () => { reauths++; await api.refresh(); };
	const st = await api.instance('', 0);
	assert.equal(st.instance, 'i-1');
	assert.equal(reauths, 1);
	assert.equal(api.token, 'new');
	assert.ok(seen.every(s => s.creds === 'omit'));
	assert.ok(seen.every(s => s.url.startsWith('https://a.test/.proxy/')));
});

test('ActivityApi: errors carry the status and the server\'s message', async () => {
	const api = new ActivityApi(new URL('https://a.test/'), async () => new Response('{"error":"not in this Activity"}', { status: 403 }));
	await assert.rejects(api.bind('x'), (e: any) => e instanceof ApiError && e.status === 403 && e.message === 'not in this Activity');
	const down = new ActivityApi(new URL('https://a.test/'), async () => { throw new TypeError('Failed to fetch'); });
	await assert.rejects(down.config(), (e: any) => e instanceof ApiError && e.status === 0);
});

test('InstanceWatcher: long-polls with after/wait, reports only new states, falls back to polling', async () => {
	const urls: string[] = [];
	const answers: (InstanceState | Error)[] = [state([], {}, 'e1'), new TypeError('cut'), state([], {}, 'e1'), new TypeError('cut'), state([sess('a')], {}, 'e2'), state([sess('a')], {}, 'e2')];
	const api = new ActivityApi(new URL('https://a.test/'), async url => {
		urls.push(url);
		const a = answers.shift();
		if (!a) {
			return new Promise(() => { });
		}
		if (a instanceof Error) {
			throw a;
		}
		return new Response(JSON.stringify(a));
	});
	const states: string[] = [];
	const sleeps: number[] = [];
	const w = new InstanceWatcher(api, st => states.push(st.etag), () => { }, { heldMs: 0, pollMs: 777, sleep: async ms => { sleeps.push(ms); } });
	void w.run();
	for (let i = 0; i < 200 && urls.length < 6; i++) {
		await new Promise(r => setTimeout(r, 2));
	}
	w.stop();
	assert.ok(urls[1].includes('after=e1&wait=25'), urls.join('\n'));
	assert.equal(w.polling, true);
	assert.ok(!urls[5].includes('after='), urls.join('\n'));
	assert.ok(sleeps.includes(777));
	assert.deepEqual(states, ['e1', 'e1', 'e2']); // after an error the state is re-read and reported again
});

test('InstanceWatcher: 401/403 stop it (the page says why)', async () => {
	const api = new ActivityApi(new URL('https://a.test/'), async () => new Response('{"error":"no"}', { status: 403 }));
	const errs: number[] = [];
	const w = new InstanceWatcher(api, () => { }, e => errs.push((e as ApiError).status), { sleep: async () => { } });
	await w.run();
	assert.deepEqual(errs, [403]);
});
