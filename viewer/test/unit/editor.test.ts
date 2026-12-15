import { test } from 'node:test';
import assert from 'node:assert/strict';
import { languageOf } from '../../src/langs.ts';

// editor.ts needs a DOM; its pure helper is tested through a copy-free import of the function.
const { diffRange } = await import('../../src/diff.ts');

test('diffRange: minimal single replacement', () => {
	const apply = (a: string, d: { from: number; to: number; insert: string } | null) => d ? a.slice(0, d.from) + d.insert + a.slice(d.to) : a;
	for (const [a, b] of [['abc', 'abc'], ['abc', 'abXc'], ['line1\nline2\n', 'line1\nline2 changed\n'], ['', 'x'], ['x', ''], ['aaa', 'aa'], ['hello world', 'help world']]) {
		const d = diffRange(a, b);
		assert.equal(apply(a, d), b, `${a} → ${b}`);
		if (a === b) {
			assert.equal(d, null);
		}
	}
	assert.deepEqual(diffRange('one\ntwo\nthree\n', 'one\n2\nthree\n'), { from: 4, to: 7, insert: '2' });
});

test('languageOf', () => {
	assert.equal(languageOf('src/app.ts'), 'ts');
	assert.equal(languageOf('a/b/Component.TSX'), 'tsx');
	assert.equal(languageOf('main.go'), 'go');
	assert.equal(languageOf('go.mod'), 'go');
	assert.equal(languageOf('Dockerfile'), 'dockerfile');
	assert.equal(languageOf('deploy/Dockerfile.prod'), 'dockerfile');
	assert.equal(languageOf('Makefile'), 'shell');
	assert.equal(languageOf('lua/codeshow/init.lua'), 'lua');
	assert.equal(languageOf('x.h'), 'cpp');
	assert.equal(languageOf('README'), undefined);
	assert.equal(languageOf('.gitignore'), undefined);
	assert.equal(languageOf('.bashrc'), 'shell');
});
