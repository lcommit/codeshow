import { test } from 'node:test';
import assert from 'node:assert/strict';
import { Follower, TabModel, cursorLines, cursorStatus } from '../../src/tabs.ts';

const files = (...p: string[]) => new Set(p);
const view = (m: TabModel) => m.tabs.map(t => `${t.path}${t.preview ? '*' : ''}${t.key === m.active ? '!' : ''}`).join(' ');

test('TabModel: open, reuse, pin on non-preview open, insert after active', () => {
	const m = new TabModel();
	m.open('a', false);
	m.open('b', false);
	assert.equal(view(m), 'a b!');
	m.activate(m.byPath('a')!.key);
	m.open('c', false);
	assert.equal(view(m), 'a c! b');
	m.open('a', false); // reuse
	assert.equal(m.tabs.length, 3);
	assert.equal(m.activeTab!.path, 'a');
});

test('TabModel: preview tab is replaced in place, keeping its key; pinned stays', () => {
	const m = new TabModel();
	m.open('pinned', false);
	const p1 = m.open('one', true);
	assert.equal(view(m), 'pinned one*!');
	const p2 = m.open('two', true);
	assert.equal(p2.key, p1.key);
	assert.equal(view(m), 'pinned two*!');
	m.pin(p2.key);
	m.open('three', true);
	assert.equal(view(m), 'pinned two three*!');
	// Opening an already-open file as preview just focuses it (does not demote a pinned tab).
	m.open('pinned', true);
	assert.equal(view(m), 'pinned! two three*');
	// Opening the preview file explicitly pins it.
	m.open('three', false);
	assert.equal(view(m), 'pinned two three!');
});

test('TabModel: close activates the right neighbour, else the left', () => {
	const m = new TabModel();
	m.open('a', false); m.open('b', false); m.open('c', false);
	m.activate(m.byPath('b')!.key);
	m.close(m.byPath('b')!.key);
	assert.equal(view(m), 'a c!');
	m.close(m.byPath('c')!.key);
	assert.equal(view(m), 'a!');
	m.close(m.byPath('a')!.key);
	assert.equal(m.active, null);
	m.close(999); // unknown: no-op
});

test('TabModel: change events', () => {
	const m = new TabModel();
	let n = 0;
	m.onChange(() => n++);
	const t = m.open('a', true);
	m.pin(t.key);
	m.pin(t.key); // already pinned: no event
	m.activate(t.key); // already active: no event
	m.close(t.key);
	assert.equal(n, 3);
});

test('cursorStatus', () => {
	const f = files('a.go');
	assert.deepEqual(cursorStatus(undefined, f), { kind: 'none' });
	assert.deepEqual(cursorStatus(null, f), { kind: 'none' });
	assert.deepEqual(cursorStatus({ file: 'a.go', line: 3 }, f), { kind: 'file', path: 'a.go' });
	assert.deepEqual(cursorStatus({ file: 'new.go' }, f), { kind: 'missing', path: 'new.go' });
	assert.deepEqual(cursorStatus({ private: true }, f), { kind: 'private' });
	assert.deepEqual(cursorStatus({ private: true, file: 'a.go' }, f), { kind: 'private' });
	assert.deepEqual(cursorStatus({ line: 4 }, f), { kind: 'private' });
});

test('cursorLines clamps and orders', () => {
	assert.deepEqual(cursorLines({ line: 10, top: 5, bottom: 30 }, 100), { line: 10, top: 5, bottom: 30 });
	assert.deepEqual(cursorLines({ line: 500, top: 450, bottom: 520 }, 100), { line: 100, top: 100, bottom: 100 });
	assert.deepEqual(cursorLines({ line: 7 }, 100), { line: 7, top: 7, bottom: 7 });
	assert.deepEqual(cursorLines({ line: -3, top: 0 }, 100), { line: 1, top: 1, bottom: 1 });
	assert.deepEqual(cursorLines({ line: 1.5 as number }, 100), { line: 1, top: 1, bottom: 1 });
});

test('Follower: following opens the streamer file as a preview tab, replaced on the next jump', () => {
	const m = new TabModel();
	const f = new Follower(m);
	const fs = files('a.go', 'b.go', 'c.go');
	let r = f.update({ file: 'a.go', line: 1 }, fs);
	assert.equal(r.reveal!.path, 'a.go');
	assert.equal(view(m), 'a.go*!');
	r = f.update({ file: 'b.go', line: 1 }, fs);
	assert.equal(view(m), 'b.go*!');
	// same file again: just reveal
	r = f.update({ file: 'b.go', line: 40 }, fs);
	assert.equal(r.reveal!.path, 'b.go');
	assert.equal(m.tabs.length, 1);
});

test('Follower: a pinned follow tab survives the next jump', () => {
	const m = new TabModel();
	const f = new Follower(m);
	const fs = files('a.go', 'b.go');
	const r = f.update({ file: 'a.go' }, fs);
	m.pin(r.reveal!.key);
	f.update({ file: 'b.go' }, fs);
	assert.equal(view(m), 'a.go b.go*!');
	// jumping back to the pinned file focuses it, the preview stays
	f.update({ file: 'a.go' }, fs);
	assert.equal(view(m), 'a.go! b.go*');
	assert.ok(f.following);
});

test('Follower: browsing stops jumps; following again jumps at once', () => {
	const m = new TabModel();
	const f = new Follower(m);
	const fs = files('a.go', 'b.go', 'mine.go');
	f.update({ file: 'a.go' }, fs);
	f.userOpen('mine.go'); // viewer opens a file themselves → Browsing
	assert.equal(f.following, false);
	assert.equal(view(m), 'a.go* mine.go!');
	const r = f.update({ file: 'b.go' }, fs);
	assert.equal(r.reveal, undefined);
	assert.equal(f.target, 'b.go'); // still tracked for the explorer marker
	assert.equal(view(m), 'a.go* mine.go!');
	f.following = true;
	const r2 = f.update({ file: 'b.go' }, fs);
	assert.equal(r2.reveal!.path, 'b.go');
	assert.equal(view(m), 'b.go*! mine.go');
});

test('Follower: switching to another tab switches to Browsing; the followed tab does not', () => {
	const m = new TabModel();
	const f = new Follower(m);
	const fs = files('a.go', 'b.go');
	f.following = false;
	f.userOpen('b.go');
	f.following = true;
	f.update({ file: 'a.go' }, fs);
	assert.equal(f.userActivate(m.byPath('a.go')!.key), false);
	assert.ok(f.following);
	assert.equal(f.userActivate(m.byPath('b.go')!.key), true);
	assert.equal(f.following, false);
	assert.equal(m.activeTab!.path, 'b.go');
});

test('Follower: closing the followed tab switches to Browsing (no instant reopen)', () => {
	const m = new TabModel();
	const f = new Follower(m);
	const fs = files('a.go');
	const r = f.update({ file: 'a.go' }, fs);
	assert.equal(f.userClose(r.reveal!.key), true);
	assert.equal(f.following, false);
	assert.equal(m.tabs.length, 0);
	f.update({ file: 'a.go', line: 9 }, fs);
	assert.equal(m.tabs.length, 0);
});

test('Follower: private and missing files do not open anything', () => {
	const m = new TabModel();
	const f = new Follower(m);
	assert.equal(f.update({ private: true }, files('a')).status.kind, 'private');
	assert.equal(f.update({ file: 'later.go' }, files('a')).status.kind, 'missing');
	assert.equal(m.tabs.length, 0);
	// once the manifest has it, the same cursor opens it
	assert.equal(f.update({ file: 'later.go' }, files('a', 'later.go')).reveal!.path, 'later.go');
});

test('Follower: a closed editor has nothing to follow; the next cursor after it reopens does', () => {
	const m = new TabModel();
	const f = new Follower(m);
	f.update({ file: 'a.go', line: 3 }, files('a.go', 'b.go'));
	assert.equal(f.target, 'a.go');
	// closed: no jump, no target, even if a (stale) cursor were sent along
	const r = f.update({ file: 'b.go', line: 9 }, files('a.go', 'b.go'), true);
	assert.deepEqual(r, { status: { kind: 'closed' } });
	assert.equal(f.target, undefined);
	assert.equal(f.following, true); // the viewer's choice stays
	assert.equal(view(m), 'a.go*!');
	// back: the new cursor is followed
	const back = f.update({ file: 'b.go', line: 2 }, files('a.go', 'b.go'));
	assert.deepEqual(back.status, { kind: 'file', path: 'b.go' });
	assert.equal(back.reveal!.path, 'b.go');
	assert.equal(f.target, 'b.go');
});

test('Follower: browsing while the editor is closed stays browsing', () => {
	const m = new TabModel();
	const f = new Follower(m);
	f.following = false;
	assert.equal(f.update(undefined, files('a.go'), true).status.kind, 'closed');
	assert.equal(f.following, false);
	assert.equal(m.tabs.length, 0);
});
