import { test } from 'node:test';
import assert from 'node:assert/strict';
import { dataBase } from '../../src/site.ts';

const base = new URL('https://owner.github.io/codeshow/view/');

test('dataBase: no data key → the page folder', () => {
	assert.equal(dataBase(undefined, base).href, base.href);
	assert.equal(dataBase(42, base).href, base.href);
});

test('dataBase: ../ → the site root above view/', () => {
	assert.equal(dataBase('../', base).href, 'https://owner.github.io/codeshow/');
	assert.equal(dataBase('./', base).href, base.href);
	assert.equal(dataBase('../../', base).href, 'https://owner.github.io/');
	// above the origin's root stays on the root
	assert.equal(dataBase('../../../../', base).href, 'https://owner.github.io/');
});

test('dataBase: anything but ./ and ../ steps is ignored', () => {
	for (const bad of ['https://evil.example/', '//evil.example/', '/', '../snapshots/', '..', '../?x', 'javascript:alert(1)//', '', '.././x/']) {
		assert.equal(dataBase(bad, base).href, base.href, bad);
	}
});
