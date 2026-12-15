import { test } from 'node:test';
import assert from 'node:assert/strict';
import { formatSize, looksBinary } from '../../src/text.ts';

test('looksBinary: a NUL byte in the first 8000 bytes', () => {
	const enc = new TextEncoder();
	assert.equal(looksBinary(enc.encode('package main\n')), false);
	assert.equal(looksBinary(enc.encode('héllo — ünïcode ✓\n')), false);
	assert.equal(looksBinary(new Uint8Array(0)), false);
	assert.equal(looksBinary(new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d])), true); // PNG header
	const late = new Uint8Array(9000).fill(0x61);
	late[8500] = 0;
	assert.equal(looksBinary(late), false);
	late[7999] = 0;
	assert.equal(looksBinary(late), true);
});

test('formatSize', () => {
	assert.equal(formatSize(12), '12 B');
	assert.equal(formatSize(2048), '2.0 KB');
	assert.equal(formatSize(3 * 1024 * 1024), '3.0 MB');
});
