import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import {
	CommentLinkError, LIMITS, LINK_BUDGET, buildExcerpt, cleanLine, cleanText, decodeBody, decodePayload, encodeBody,
	encodePayload, fitLink, inflateRaw, newestVersions, payloadOf, setFromDraft, deflateRaw, toBase64url, type CommentSet, type DraftFile,
} from '../../src/comments.ts';

// The fixtures shared with the Go side (internal/comments/comments_test.go makes them).
const FIX = path.resolve(import.meta.dirname, '../../../internal/comments/testdata/fixtures.json');
const fixtures = JSON.parse(fs.readFileSync(FIX, 'utf8'));
const hex = (b: Uint8Array) => Buffer.from(b).toString('hex');

// Go's JSON leaves out empty source fields; the viewer's objects have the same shape.
function norm(set: any): CommentSet {
	return JSON.parse(JSON.stringify(set));
}

test('fixtures: the body is byte-for-byte the one Go makes', () => {
	assert.ok(fixtures.valid.length >= 5);
	for (const c of fixtures.valid) {
		assert.equal(hex(encodeBody(norm(c.set))), c.body_hex, c.name);
		assert.deepEqual(norm(decodeBody(Buffer.from(c.body_hex, 'hex'))), norm(c.set), c.name);
	}
});

test("fixtures: Go's links decode here, and ours round-trip", async () => {
	let changed = false;
	for (const c of fixtures.valid) {
		assert.deepEqual(norm(await decodePayload(c.link_go)), norm(c.set), `${c.name}: link_go`);
		const mine = await encodePayload(norm(c.set));
		assert.deepEqual(norm(await decodePayload(mine)), norm(c.set), `${c.name}: own link`);
		if (process.env.UPDATE && c.link_ts !== mine) {
			c.link_ts = mine;
			changed = true;
		}
		assert.ok(c.link_ts, `${c.name}: link_ts missing (UPDATE=1)`);
		assert.deepEqual(norm(await decodePayload(c.link_ts)), norm(c.set), `${c.name}: link_ts`);
	}
	if (changed) {
		fs.writeFileSync(FIX, JSON.stringify(fixtures, null, 2) + '\n');
	}
});

test('fixtures: hostile links are refused with a clear message', async () => {
	assert.ok(fixtures.hostile.length >= 20);
	for (const c of fixtures.hostile) {
		await assert.rejects(decodePayload(c.link), (err: any) => {
			assert.ok(err instanceof CommentLinkError, `${c.name}: ${err}`);
			assert.ok(err.message.includes(c.error), `${c.name}: "${err.message}" does not say "${c.error}"`);
			return true;
		}, c.name);
	}
});

test('a zip bomb stops at the cap without unpacking it all', async () => {
	const z = await deflateRaw(new Uint8Array(32 << 20));
	const t0 = performance.now();
	await assert.rejects(inflateRaw(z), /too large once unpacked/);
	assert.ok(performance.now() - t0 < 2000);
	// Exactly the cap is fine.
	assert.equal((await inflateRaw(await deflateRaw(new Uint8Array(LIMITS.inflated)))).length, LIMITS.inflated);
});

test('payloadOf finds c= in links, fragments and bare values', () => {
	assert.equal(payloadOf('https://code.latecommit.com/session/#c=AbC-_'), 'AbC-_');
	assert.equal(payloadOf('  #c=xyz\n'), 'xyz');
	assert.equal(payloadOf('c=xyz'), 'xyz');
	assert.equal(payloadOf('AbCdEf'), 'AbCdEf');
	assert.equal(payloadOf('https://x.test/view/#live=abc'), null);
	assert.equal(payloadOf('https://x.test/#x=a;b&c=zz'), 'zz'); // Go's PayloadOf agrees
});

test('cleaning: controls and direction characters never reach a link', () => {
	assert.equal(cleanLine('  evil‮gnp.exe \n x ', 128), 'evil gnp.exe x');
	assert.equal(cleanText('a\r\nb\u0000c⁧d\t\te  \n\n'), 'a\nbcd\t\te');
	assert.equal(cleanLine('é'.repeat(100), 128), 'é'.repeat(64));
});

test('excerpts: dedented, cut, three lines (one when short)', () => {
	const lines = ['\t\tif (x) {', '\t\t\treturn ' + 'y'.repeat(100) + ';', '\t\t}', '\t\tnever'];
	assert.equal(buildExcerpt(lines, 'full'), 'if (x) {\n  return ' + 'y'.repeat(70) + '…\n}');
	assert.equal(buildExcerpt(lines, 'short'), 'if (x) {');
	assert.equal(buildExcerpt(lines, 'none'), '');
	assert.equal(buildExcerpt(['', '   '], 'full'), '');
	assert.equal(buildExcerpt(['a‮b'], 'full'), 'a�b');
});

// Realistic examples (README / PROTOCOL quote these numbers).
const BASE = 'https://code.latecommit.com/session/';
const SNAP = { kind: 'snapshot' as const, id: '2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae' };
const LIVE = { kind: 'live' as const, id: 'k3q7m2x5abcdefghijklmnopqrstuvwx', manifest: '60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752' };
const T = 1765810800;
const sha = (n: number) => n.toString(16).padStart(2, '0').repeat(32);
// Real code (this repository's own files) and distinct notes, so compression is not flattered.
const REPO = path.resolve(import.meta.dirname, '../../..');
const REAL = ['internal/server/live.go', 'internal/agent/agent.go', 'viewer/src/live.ts', 'lua/codeshow/sync.lua']
	.map(p => ({ path: p, lines: fs.readFileSync(path.join(REPO, p), 'utf8').split('\n') }));
const notes = [
	'This loop never exits when the channel closes; check ok from the receive.',
	'Nit: the error is wrapped twice here, so the log shows "send: send: …".',
	'Why a mutex and not a channel? Genuinely curious, not a complaint.',
	'This could leak the goroutine if ctx is cancelled before the first message.',
	'Love this helper. Maybe move it next to the other filters?',
	'Off-by-one? The slice end is exclusive, so the last word is never checked.',
	'Is 30 s right for the timeout? Twitch reconnects take longer sometimes.',
	'Typo in the comment: "recieve".',
	'What happens here when two editors save the same file within a millisecond?',
	'You could return early and drop one level of nesting.',
	'This allocates on every keystroke; maybe reuse the buffer?',
	'Does this handle CRLF files from Windows streamers?',
	'Naming: "v" is the version, right? A longer name would help.',
	'The comment says 100 ms but the constant is 120.',
	'Unbounded queue? A slow viewer could grow this forever.',
	'Nice, this is way clearer than the old switch.',
	'Could this panic on an empty slice?',
	'I think the lock is held across the network write here.',
	'Missing test for the reconnect path?',
	'Is this exported only for tests? Maybe move it to an _test file.',
];
// Distinct prose (a fixed pseudo-random walk over common words): compresses like real writing.
const WORDS = ('the a this that it is was not but and or if when then so because maybe could would should why how what ' +
	'loop error channel buffer viewer server editor file line test lock queue retry timeout cursor stream session save ' +
	'never always again later first last before after here there works breaks leaks blocks races hangs reads writes ' +
	'i think we you they really probably definitely nice clean slow fast weird subtle obvious missing extra').split(' ');
function prose(seed: number, n: number): string {
	let x = seed * 2654435761 % 4294967296 + 1;
	let out = '';
	while (out.length < n) {
		x = (x * 1103515245 + 12345) % 2147483648;
		out += (out ? ' ' : '') + WORDS[x % WORDS.length];
	}
	return out.slice(0, n);
}
function draft(files: number, perFile: number, rangeLen = 3): DraftFile[] {
	return Array.from({ length: files }, (_, f) => ({
		path: REAL[f % REAL.length].path,
		sha256: sha(f + 1),
		comments: Array.from({ length: perFile }, (_, k) => {
			const line = 20 + k * 37 + f * 5;
			const len = 1 + ((k + f) % rangeLen);
			return { line, end: line + len - 1, time: T + k * 45 + f * 300, text: notes[(f * perFile + k) % notes.length], lines: REAL[f % REAL.length].lines.slice(line - 1, line - 1 + Math.min(len, 3)) };
		}),
	}));
}

export const examples: Record<string, { length: number; excerpts: string; fits: boolean }> = {};

test('budget: realistic links fit Discord, excerpts go first', async () => {
	const cases: [string, any, DraftFile[]][] = [
		['1 comment, snapshot', SNAP, draft(1, 1)],
		['3 comments in 1 file, snapshot', SNAP, draft(1, 3)],
		['5 comments in 2 files, live', LIVE, draft(2, 3).map((f, i) => (i ? { ...f, comments: f.comments.slice(0, 2) } : f))],
		['8 comments in 3 files, live', LIVE, [...draft(2, 3), ...draft(3, 2).slice(2)]],
		['12 comments in 4 files, live', LIVE, draft(4, 3)],
		['20 comments in 4 files, live', LIVE, draft(4, 5)],
		['10 long comments (≈500 characters each), live', LIVE, draft(2, 5).map((f, i) => ({ ...f, comments: f.comments.map((c, k) => ({ ...c, text: prose(i * 10 + k, 500) })) }))],
	];
	for (const [name, src, files] of cases) {
		const r = await fitLink(BASE, src, 'chat overlay — stream #42', 'alice', files);
		examples[name] = { length: r.length, excerpts: r.excerpts, fits: r.fits };
		assert.equal(r.link.length, r.length);
		assert.ok(r.link.startsWith(`${BASE}#c=`));
		if (r.fits) {
			assert.ok(r.length <= LINK_BUDGET, name);
			const back = await decodePayload(payloadOf(r.link)!);
			assert.equal(back.files.reduce((n, f) => n + f.comments.length, 0), files.reduce((n, f) => n + f.comments.length, 0));
		}
	}
	console.log('comment link sizes (chars, excerpts):', JSON.stringify(examples));
	assert.equal(examples['1 comment, snapshot'].excerpts, 'full');
	assert.equal(examples['5 comments in 2 files, live'].fits, true);
	assert.equal(examples['8 comments in 3 files, live'].fits, true);
	const over = examples['10 long comments (≈500 characters each), live'];
	assert.equal(over.fits, false, 'expected 30 comments to be over budget');
	assert.equal(over.excerpts, 'none');
});

test('budget: shrinking order is full → short → none', async () => {
	const files = draft(2, 4);
	const full = await fitLink(BASE, LIVE, 't', 'a', files, 100000);
	assert.equal(full.excerpts, 'full');
	const short = await fitLink(BASE, LIVE, 't', 'a', files, full.length - 1);
	assert.equal(short.excerpts, 'short');
	const none = await fitLink(BASE, LIVE, 't', 'a', files, short.length - 1);
	assert.equal(none.excerpts, 'none');
	assert.ok(none.length < short.length && short.length < full.length);
	const over = await fitLink(BASE, LIVE, 't', 'a', files, 50);
	assert.equal(over.fits, false);
	assert.equal(over.length, none.length);
});

test('a draft becomes a valid, sorted set', () => {
	const s = setFromDraft(SNAP, ' my‮ title ', 'bob\n', [{ path: 'a.go', sha256: sha(1), comments: [
		{ line: 9, end: 9, time: T + 5, text: 'second', lines: ['b'] },
		{ line: 2, end: 4, time: T, text: 'first\r\n', lines: ['a'] },
	] }, { path: 'b.go', sha256: sha(2), comments: [] }], 'full');
	assert.equal(s.title, 'my title');
	assert.equal(s.author, 'bob');
	assert.equal(s.files.length, 1);
	assert.deepEqual(s.files[0].comments.map(c => c.text), ['first', 'second']);
	assert.doesNotThrow(() => encodeBody(s));
});

test('drafts on two versions of one file (the streamer saved in between): the newest goes in the link', async () => {
	const files: DraftFile[] = [
		{ path: 'a.go', sha256: sha(1), comments: [{ line: 1, end: 1, time: T, text: 'old', lines: ['x'] }] },
		{ path: 'b.go', sha256: sha(3), comments: [{ line: 2, end: 2, time: T + 1, text: 'other file', lines: ['y'] }] },
		{ path: 'a.go', sha256: sha(2), comments: [{ line: 5, end: 5, time: T + 9, text: 'new', lines: ['z'] }] },
	];
	const v = newestVersions(files);
	assert.deepEqual(v.files.map(f => f.sha256), [sha(3), sha(2)]);
	assert.deepEqual(v.left.map(f => f.sha256), [sha(1)]);
	// Written in the same second: the version added later wins.
	const tie = newestVersions([{ ...files[0], comments: [{ ...files[0].comments[0], time: T + 9 }] }, files[2]]);
	assert.deepEqual(tie.files.map(f => f.sha256), [sha(2)]);
	const r = await fitLink(BASE, LIVE, 't', 'a', files); // used to throw "a file is listed twice"
	assert.equal(r.fits, true);
	const back = await decodePayload(payloadOf(r.link)!);
	assert.deepEqual(back.files.map(f => [f.path, f.comments[0].text]), [['b.go', 'other file'], ['a.go', 'new']]);
});

test('base64url has no padding and only URL-safe characters', () => {
	assert.equal(toBase64url(new Uint8Array([0xfb, 0xff, 0xfe])), '-__-');
	assert.equal(toBase64url(new Uint8Array([1])), 'AQ');
});

test('the strict inflate agrees with zlib (random data, every level and strategy)', async () => {
	const zlib = await import('node:zlib');
	const { inflateRawSync } = await import('../../src/inflate.ts');
	let seed = 7;
	const rnd = () => (seed = (seed * 1103515245 + 12345) % 2147483648) / 2147483648;
	for (let i = 0; i < 300; i++) {
		const n = Math.floor(rnd() * 5000);
		const alphabet = 1 + Math.floor(rnd() * 255);
		const data = Buffer.alloc(n);
		for (let k = 0; k < n; k++) {
			data[k] = rnd() < 0.3 && k > 8 ? data[k - 1 - Math.floor(rnd() * 8)] : Math.floor(rnd() * alphabet);
		}
		const level = i % 10;
		const strategy = [zlib.constants.Z_DEFAULT_STRATEGY, zlib.constants.Z_FILTERED, zlib.constants.Z_HUFFMAN_ONLY, zlib.constants.Z_RLE, zlib.constants.Z_FIXED][i % 5];
		const z = zlib.deflateRawSync(data, { level, strategy });
		assert.deepEqual(Buffer.from(inflateRawSync(z, 1 << 20)), data, `case ${i}`);
	}
});

test('mutated links never crash: each is decoded or refused with a link error', async () => {
	const base = fixtures.valid[1].link_go as string;
	const A = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_';
	let seed = 11;
	const rnd = (n: number) => (seed = (seed * 1103515245 + 12345) % 2147483648) % n;
	let refused = 0;
	for (let i = 0; i < 3000; i++) {
		const s = base.split('');
		for (let k = 0, m = 1 + rnd(4); k < m; k++) {
			s[rnd(s.length)] = A[rnd(64)];
		}
		try {
			await decodePayload(s.join(''));
		} catch (err) {
			assert.ok(err instanceof CommentLinkError, String(err));
			refused++;
		}
	}
	assert.ok(refused > 2000);
});
