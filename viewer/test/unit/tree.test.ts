import { test } from 'node:test';
import assert from 'node:assert/strict';
import { ancestors, buildTree, filterPaths, type DirNode } from '../../src/tree.ts';

const names = (d: DirNode) => [...d.dirs.map(x => x.name + '/'), ...d.files.map(f => f.name)];

test('buildTree: folders first, natural case-insensitive order, implied folders', () => {
	const t = buildTree(['b.txt', 'A.txt', 'src/z.go', 'src/a/b/c.go', 'file10.md', 'file2.md', 'Docs/x.md', 'a.txt']);
	assert.deepEqual(names(t), ['Docs/', 'src/', 'A.txt', 'a.txt', 'b.txt', 'file2.md', 'file10.md']); // ties: byte order
	const src = t.dirs.find(d => d.name === 'src')!;
	assert.equal(src.path, 'src');
	assert.deepEqual(names(src), ['a/', 'z.go']);
	assert.equal(src.dirs[0].dirs[0].path, 'src/a/b');
	assert.equal(src.dirs[0].dirs[0].files[0].path, 'src/a/b/c.go');
});

test('buildTree: empty and single files', () => {
	assert.deepEqual(names(buildTree([])), []);
	assert.deepEqual(names(buildTree(['only'])), ['only']);
});

test('buildTree: 20000 files stays fast', () => {
	const paths: string[] = [];
	for (let i = 0; i < 20000; i++) {
		paths.push(`pkg${i % 50}/sub${i % 7}/file${i}.ts`);
	}
	const t0 = performance.now();
	const t = buildTree(paths);
	const ms = performance.now() - t0;
	assert.equal(t.dirs.length, 50);
	assert.ok(ms < 1000, `buildTree took ${ms} ms`);
});

test('ancestors', () => {
	assert.deepEqual(ancestors('a/b/c.txt'), ['a', 'a/b']);
	assert.deepEqual(ancestors('c.txt'), []);
});

test('filterPaths: all terms, basename matches first, limit', () => {
	const paths = ['src/server/main.go', 'cmd/main.go', 'main/readme.md', 'docs/server.md'];
	assert.deepEqual(filterPaths(paths, 'main').matches, ['cmd/main.go', 'src/server/main.go', 'main/readme.md']);
	assert.deepEqual(filterPaths(paths, 'server main').matches, ['src/server/main.go']);
	assert.deepEqual(filterPaths(paths, 'MAIN.GO').matches, ['cmd/main.go', 'src/server/main.go']);
	assert.deepEqual(filterPaths(paths, '   ').matches, []);
	const many = Array.from({ length: 600 }, (_, i) => `f${i}.txt`);
	const r = filterPaths(many, 'f', 500);
	assert.equal(r.matches.length, 500);
	assert.equal(r.more, true);
});
