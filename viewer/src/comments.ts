// Viewer comments as self-contained links (D210–D214). No DOM; unit-tested; the Go side
// (internal/comments) implements the same format and both are checked against
// testdata/comments/fixtures.json.
//
//   <viewer>#c=<base64url( 0x01 ‖ deflate-raw(body) )>
//
// The link is the only copy: nothing is sent to or stored by the server. The format is specified
// in docs/PROTOCOL.md ("Comment links").

import { InflateError, inflateRawSync } from './inflate.ts';

export const FORMAT_VERSION = 1;

/** Discord shows messages up to 2,000 characters; a link stays at or under this. */
export const LINK_BUDGET = 1800;

/** Decoding limits (the Go side has the same). Sizes are UTF-8 bytes. */
export const LIMITS = {
	payloadChars: 16384, // the c= value
	inflated: 65536, // the body after inflating (zip-bomb cap)
	files: 20,
	comments: 200, // in all files
	title: 400,
	author: 128,
	path: 1024,
	text: 4000,
	excerpt: 2000,
	line: 10_000_000,
	span: 100_000, // end - line
	time: 2 ** 34, // time base, unix seconds
	dt: 2 ** 32, // seconds after the time base
};

export type CommentSource =
	| { kind: 'snapshot'; id: string } // a frozen snapshot (its manifest hash)
	| { kind: 'live'; id: string; manifest: string } // a live session and the manifest that was shown
	| { kind: 'discord' }; // a Discord Activity session: no public source, excerpts only

export interface Comment {
	line: number; // 1-based, first line
	end: number; // last line (≥ line)
	time: number; // unix seconds
	text: string;
	excerpt: string; // the annotated lines, trimmed ('\n'-separated); may be ''
}

export interface CommentFile {
	path: string;
	sha256: string; // the blob that was commented on
	comments: Comment[];
}

export interface CommentSet {
	source: CommentSource;
	title: string;
	author: string; // may be ''; never verified
	files: CommentFile[];
}

/** A link that cannot be read: the message is safe to show (it never contains payload text). */
export class CommentLinkError extends Error {
	constructor(message: string) {
		super(message);
		this.name = 'CommentLinkError';
	}
}

const HEX64 = /^[0-9a-f]{64}$/;
const SESSION = /^[a-z2-7]{16,64}$/;
const B64URL = /^[A-Za-z0-9_-]*$/;

// Characters never allowed in a decoded string: C0 controls (text and excerpts may have \t and
// \n), DEL, C1 controls, and the bidirectional controls that make text look different from what
// it is ("Trojan Source", with the Arabic letter mark U+061C), plus the Unicode line/paragraph
// separators.
const BIDI = '‎‏‪-‮⁦-⁩  ';
const BAD_LINE = new RegExp(`[\\u0000-\\u001f\\u007f-\\u009f${BIDI}\\u061c]`);
const BAD_TEXT = new RegExp(`[\\u0000-\\u0008\\u000b-\\u001f\\u007f-\\u009f${BIDI}\\u061c]`);
const BAD_TEXT_G = new RegExp(BAD_TEXT.source, 'g');
const BAD_LINE_G = new RegExp(BAD_LINE.source, 'g');

const enc = new TextEncoder();
const utf8 = (s: string) => enc.encode(s);
const bytesOf = (s: string) => utf8(s).length;

/** A manifest-style path: relative, '/'-separated, no '.', '..' or empty segments. */
function safePath(p: string): boolean {
	if (p.length === 0 || p.startsWith('/') || p.includes('\\')) {
		return false;
	}
	return p.split('/').every(seg => seg !== '' && seg !== '.' && seg !== '..');
}

// ---- cleaning what the viewer writes (the encoder refuses anything the decoder would) -------------

/** One-line fields (the author's name): controls and bidi characters removed, spaces collapsed. */
export function cleanLine(s: string, maxBytes: number): string {
	return truncBytes(s.replace(BAD_LINE_G, ' ').replace(/\s+/g, ' ').trim(), maxBytes);
}

/** Comment text: \r\n → \n, tabs kept, other controls and bidi characters removed. */
export function cleanText(s: string, maxBytes: number = LIMITS.text): string {
	return truncBytes(s.replace(/\r\n?/g, '\n').replace(BAD_TEXT_G, '').replace(/[ \t]+$/gm, '').replace(/^\n+|\n+$/g, ''), maxBytes);
}

/** Cuts s to at most maxBytes of UTF-8, on a code point boundary. */
export function truncBytes(s: string, maxBytes: number): string {
	if (bytesOf(s) <= maxBytes) {
		return s;
	}
	let out = '';
	let n = 0;
	for (const ch of s) {
		const b = bytesOf(ch);
		if (n + b > maxBytes) {
			break;
		}
		out += ch;
		n += b;
	}
	return out;
}

export type ExcerptLevel = 'full' | 'short' | 'none';

const EXCERPT = { full: { lines: 3, chars: 80 }, short: { lines: 1, chars: 48 } };

/**
 * The context excerpt of a comment: the first annotated lines (3, or 1 when short), tabs as two
 * spaces, the common indentation removed, each line cut to 80 (48) characters with "…".
 */
export function buildExcerpt(lines: string[], level: ExcerptLevel): string {
	if (level === 'none') {
		return '';
	}
	const { lines: nl, chars } = EXCERPT[level];
	const ls = lines.slice(0, nl).map(l => l.replace(/\t/g, '  ').replace(BAD_LINE_G, '�').replace(/\s+$/, ''));
	const indents = ls.filter(l => l !== '').map(l => /^ */.exec(l)![0].length);
	const cut = indents.length ? Math.min(...indents) : 0;
	const out = ls.map(l => {
		const s = [...l.slice(cut)];
		return s.length > chars ? s.slice(0, chars - 1).join('') + '…' : s.join('');
	});
	while (out.length && out[out.length - 1] === '') {
		out.pop();
	}
	return out.join('\n');
}

// ---- the body -----------------------------------------------------------------------------------------

class Writer {
	private buf: number[] = [];
	byte(b: number) {
		this.buf.push(b & 0xff);
	}
	uvarint(n: number) {
		if (!Number.isSafeInteger(n) || n < 0) {
			throw new CommentLinkError(`not a valid number: ${n}`);
		}
		while (n >= 0x80) {
			this.buf.push((n % 0x80) | 0x80);
			n = Math.floor(n / 0x80);
		}
		this.buf.push(n);
	}
	raw(b: Uint8Array) {
		for (const x of b) {
			this.buf.push(x);
		}
	}
	str(s: string) {
		const b = utf8(s);
		this.uvarint(b.length);
		this.raw(b);
	}
	hash(hex: string) {
		for (let i = 0; i < 64; i += 2) {
			this.buf.push(parseInt(hex.slice(i, i + 2), 16));
		}
	}
	bytes(): Uint8Array {
		return Uint8Array.from(this.buf);
	}
}

const strictUtf8 = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true });

class Reader {
	private i = 0;
	private b: Uint8Array;
	constructor(b: Uint8Array) {
		this.b = b;
	}
	private need(n: number) {
		if (this.i + n > this.b.length) {
			throw new CommentLinkError('the comment link is cut off');
		}
	}
	byte(): number {
		this.need(1);
		return this.b[this.i++];
	}
	uvarint(max: number, what: string): number {
		let n = 0;
		let mul = 1;
		for (let k = 0; k < 8; k++) {
			const x = this.byte();
			if (k > 0 && x === 0) {
				throw new CommentLinkError('the comment link is malformed (a number is not in its shortest form)');
			}
			n += (x & 0x7f) * mul;
			if (n > max) {
				throw new CommentLinkError(`the comment link has a ${what} that is too large`);
			}
			if (x < 0x80) {
				return n;
			}
			mul *= 0x80;
		}
		throw new CommentLinkError(`the comment link has a ${what} that is too large`);
	}
	str(max: number, what: string): string {
		const n = this.uvarint(max, what);
		this.need(n);
		const s = this.b.subarray(this.i, this.i + n);
		this.i += n;
		try {
			return strictUtf8.decode(s);
		} catch {
			throw new CommentLinkError(`the comment link has a ${what} that is not valid UTF-8`);
		}
	}
	hash(): string {
		this.need(32);
		let out = '';
		for (let k = 0; k < 32; k++) {
			out += this.b[this.i++].toString(16).padStart(2, '0');
		}
		return out;
	}
	done(): boolean {
		return this.i === this.b.length;
	}
}

function checkLine(s: string, max: number, what: string) {
	if (bytesOf(s) > max) {
		throw new CommentLinkError(`the ${what} is too long`);
	}
	if (BAD_LINE.test(s)) {
		throw new CommentLinkError(`the ${what} contains control or direction characters`);
	}
}

function checkText(s: string, max: number, what: string) {
	if (bytesOf(s) > max) {
		throw new CommentLinkError(`a ${what} is too long`);
	}
	if (BAD_TEXT.test(s)) {
		throw new CommentLinkError(`a ${what} contains control or direction characters`);
	}
}

/** Checks a set against the format's rules (the same rules as decoding); throws CommentLinkError. */
export function validate(set: CommentSet) {
	const src = set.source;
	if (src.kind === 'snapshot') {
		if (!HEX64.test(src.id)) {
			throw new CommentLinkError('the snapshot id is not valid');
		}
	} else if (src.kind === 'live') {
		if (!SESSION.test(src.id) || !HEX64.test(src.manifest)) {
			throw new CommentLinkError('the live session is not valid');
		}
	} else if (src.kind !== 'discord') {
		throw new CommentLinkError('unknown source');
	}
	checkLine(set.title, LIMITS.title, 'title');
	checkLine(set.author, LIMITS.author, 'name');
	if (set.files.length < 1) {
		throw new CommentLinkError('the comment link has no comments');
	}
	if (set.files.length > LIMITS.files) {
		throw new CommentLinkError(`too many files (at most ${LIMITS.files})`);
	}
	const seen = new Set<string>();
	let total = 0;
	let base = Infinity;
	for (const f of set.files) {
		checkLine(f.path, LIMITS.path, 'file path');
		if (!safePath(f.path)) {
			throw new CommentLinkError('a file path is not valid');
		}
		if (seen.has(f.path)) {
			throw new CommentLinkError('a file is listed twice');
		}
		seen.add(f.path);
		if (!HEX64.test(f.sha256)) {
			throw new CommentLinkError('a file hash is not valid');
		}
		if (f.comments.length < 1) {
			throw new CommentLinkError('a file has no comments');
		}
		total += f.comments.length;
		if (total > LIMITS.comments) {
			throw new CommentLinkError(`too many comments (at most ${LIMITS.comments})`);
		}
		for (const c of f.comments) {
			if (!Number.isSafeInteger(c.line) || c.line < 1 || !Number.isSafeInteger(c.end) || c.end < c.line ||
				c.end - c.line > LIMITS.span || c.end > LIMITS.line) {
				throw new CommentLinkError('a comment has an invalid line range');
			}
			if (!Number.isSafeInteger(c.time) || c.time < 0) {
				throw new CommentLinkError('a comment has an invalid time');
			}
			checkText(c.text, LIMITS.text, 'comment');
			checkText(c.excerpt, LIMITS.excerpt, 'context excerpt');
			base = Math.min(base, c.time);
		}
	}
	if (base > LIMITS.time) {
		throw new CommentLinkError('a comment has an invalid time');
	}
	for (const f of set.files) {
		for (const c of f.comments) {
			if (c.time - base > LIMITS.dt) {
				throw new CommentLinkError('a comment has an invalid time');
			}
		}
	}
}

/** The uncompressed body (canonical: the Go encoder produces the same bytes). */
export function encodeBody(set: CommentSet): Uint8Array {
	validate(set);
	const w = new Writer();
	const src = set.source;
	if (src.kind === 'snapshot') {
		w.byte(0);
		w.hash(src.id);
	} else if (src.kind === 'live') {
		w.byte(1);
		w.str(src.id);
		w.hash(src.manifest);
	} else {
		w.byte(2);
	}
	w.str(set.title);
	w.str(set.author);
	const base = Math.min(...set.files.flatMap(f => f.comments.map(c => c.time)));
	w.uvarint(base);
	w.uvarint(set.files.length);
	for (const f of set.files) {
		w.str(f.path);
		w.hash(f.sha256);
		w.uvarint(f.comments.length);
		for (const c of f.comments) {
			w.uvarint(c.line);
			w.uvarint(c.end - c.line);
			w.uvarint(c.time - base);
			w.str(c.text);
			w.str(c.excerpt);
		}
	}
	return w.bytes();
}

export function decodeBody(b: Uint8Array): CommentSet {
	const r = new Reader(b);
	let source: CommentSource;
	const kind = r.byte();
	if (kind === 0) {
		source = { kind: 'snapshot', id: r.hash() };
	} else if (kind === 1) {
		const id = r.str(64, 'session id');
		if (!SESSION.test(id)) {
			throw new CommentLinkError('the live session in the comment link is not valid');
		}
		source = { kind: 'live', id, manifest: r.hash() };
	} else if (kind === 2) {
		source = { kind: 'discord' };
	} else {
		throw new CommentLinkError('the comment link names an unknown kind of source');
	}
	const title = r.str(LIMITS.title, 'title');
	const author = r.str(LIMITS.author, 'name');
	const base = r.uvarint(LIMITS.time, 'time');
	const nf = r.uvarint(LIMITS.files, 'number of files');
	const files: CommentFile[] = [];
	let total = 0;
	for (let i = 0; i < nf; i++) {
		const path = r.str(LIMITS.path, 'file path');
		const sha256 = r.hash();
		const nc = r.uvarint(LIMITS.comments - total, 'number of comments');
		total += nc;
		const comments: Comment[] = [];
		for (let k = 0; k < nc; k++) {
			const line = r.uvarint(LIMITS.line, 'line number');
			const span = r.uvarint(LIMITS.span, 'line range');
			const dt = r.uvarint(LIMITS.dt, 'time');
			const text = r.str(LIMITS.text, 'comment');
			const excerpt = r.str(LIMITS.excerpt, 'context excerpt');
			comments.push({ line, end: line + span, time: base + dt, text, excerpt });
		}
		files.push({ path, sha256, comments });
	}
	if (!r.done()) {
		throw new CommentLinkError('the comment link has extra data at the end');
	}
	const set: CommentSet = { source, title, author, files };
	validate(set);
	return set;
}

// ---- compression and base64url ------------------------------------------------------------------------

async function pump(stream: TransformStream<Uint8Array, Uint8Array>, input: Uint8Array, cap: number): Promise<Uint8Array> {
	const writer = stream.writable.getWriter();
	const reader = stream.readable.getReader();
	const done = (async () => {
		await writer.write(input as Uint8Array<ArrayBuffer>);
		await writer.close();
	})();
	done.catch(() => { });
	const parts: Uint8Array[] = [];
	let n = 0;
	for (;;) {
		const { value, done: end } = await reader.read();
		if (end) {
			break;
		}
		n += value.byteLength;
		if (n > cap) {
			await reader.cancel().catch(() => { });
			await writer.abort().catch(() => { });
			throw new CommentLinkError('the comment link is too large once unpacked');
		}
		parts.push(value);
	}
	await done;
	const out = new Uint8Array(n);
	let off = 0;
	for (const p of parts) {
		out.set(p, off);
		off += p.byteLength;
	}
	return out;
}

/** Can this browser make links? (Reading them needs nothing special.) */
export function canCompress(): boolean {
	return typeof CompressionStream === 'function';
}

export async function deflateRaw(b: Uint8Array): Promise<Uint8Array> {
	return pump(new CompressionStream('deflate-raw') as any, b, Infinity);
}

/** Inflates with the strict decoder (src/inflate.ts), capped at `cap` bytes. */
export async function inflateRaw(b: Uint8Array, cap: number = LIMITS.inflated): Promise<Uint8Array> {
	try {
		return inflateRawSync(b, cap);
	} catch (err) {
		if (err instanceof InflateError && err.tooLarge) {
			throw new CommentLinkError('the comment link is too large once unpacked');
		}
		throw new CommentLinkError('the comment link is damaged (it could not be unpacked)');
	}
}

export function toBase64url(b: Uint8Array): string {
	let s = '';
	for (let i = 0; i < b.length; i += 0x8000) {
		s += String.fromCharCode(...b.subarray(i, i + 0x8000));
	}
	return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

export function fromBase64url(s: string): Uint8Array {
	if (!B64URL.test(s) || s.length % 4 === 1) {
		throw new CommentLinkError('the comment link is damaged (it has characters a link cannot have)');
	}
	const bin = atob(s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4));
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) {
		out[i] = bin.charCodeAt(i);
	}
	return out;
}

/** The c= value: base64url(version ‖ deflate-raw(body)). */
export async function encodePayload(set: CommentSet): Promise<string> {
	const body = encodeBody(set);
	const z = await deflateRaw(body);
	const out = new Uint8Array(z.length + 1);
	out[0] = FORMAT_VERSION;
	out.set(z, 1);
	return toBase64url(out);
}

export async function decodePayload(payload: string): Promise<CommentSet> {
	if (payload.length === 0) {
		throw new CommentLinkError('the comment link is empty');
	}
	if (payload.length > LIMITS.payloadChars) {
		throw new CommentLinkError('the comment link is too long');
	}
	const raw = fromBase64url(payload);
	if (raw.length < 2) {
		throw new CommentLinkError('the comment link is cut off');
	}
	if (raw[0] !== FORMAT_VERSION) {
		throw new CommentLinkError(`this comment link uses format ${raw[0]}, which this viewer does not know (it reads format ${FORMAT_VERSION}); a newer viewer may open it`);
	}
	return decodeBody(await inflateRaw(raw.subarray(1)));
}

/** The c= value of a link, a fragment ("#c=…", "c=…") or the bare value; null if there is none. */
export function payloadOf(link: string): string | null {
	const s = link.trim();
	const i = s.indexOf('#');
	const frag = i >= 0 ? s.slice(i + 1) : s;
	const params = new URLSearchParams(frag);
	if (params.has('c')) {
		return params.get('c');
	}
	return i < 0 && B64URL.test(s) && s.length > 0 ? s : null;
}

// ---- building a link that fits ----------------------------------------------------------------------

/** A draft comment as the viewer keeps it (the excerpt is built when the link is). */
export interface DraftComment {
	line: number;
	end: number;
	time: number;
	text: string;
	lines: string[]; // the first annotated lines, as they are in the file
}

export interface DraftFile {
	path: string;
	sha256: string;
	comments: DraftComment[];
}

export interface Fitted {
	link: string;
	length: number;
	excerpts: ExcerptLevel;
	fits: boolean;
}

/**
 * A link holds one version of each file. When the viewer commented on a file, the streamer saved
 * it, and the viewer commented on it again (a live session), the drafts hold the same path at two
 * hashes: the newest version (by its latest comment, then the order of the drafts) goes in the link,
 * the others are `left` out.
 */
export function newestVersions<F extends DraftFile>(files: F[]): { files: F[]; left: F[] } {
	const latest = (f: F) => Math.max(...f.comments.map(c => c.time));
	const best = new Map<string, F>();
	for (const f of files) {
		if (f.comments.length === 0) {
			continue;
		}
		const b = best.get(f.path);
		if (!b || latest(f) >= latest(b)) { // a tie: the version added later (drafts keep their order)
			best.set(f.path, f);
		}
	}
	const keep = new Set(best.values());
	return { files: files.filter(f => keep.has(f)), left: files.filter(f => f.comments.length > 0 && !keep.has(f)) };
}

export function setFromDraft(source: CommentSource, title: string, author: string, files: DraftFile[], level: ExcerptLevel): CommentSet {
	return {
		source,
		title: cleanLine(title, LIMITS.title),
		author: cleanLine(author, LIMITS.author),
		files: files.filter(f => f.comments.length > 0).map(f => ({
			path: f.path,
			sha256: f.sha256,
			comments: [...f.comments].sort((a, b) => a.line - b.line || a.end - b.end || a.time - b.time).map(c => ({
				line: c.line, end: c.end, time: c.time, text: cleanText(c.text), excerpt: truncBytes(buildExcerpt(c.lines, level), LIMITS.excerpt),
			})),
		})),
	};
}

/**
 * The link for a draft, shrunk to fit the budget: full excerpts, then short ones, then none. If it
 * still does not fit, `fits` is false (fewer or shorter comments are the only way).
 */
export async function fitLink(base: string, source: CommentSource, title: string, author: string, drafts: DraftFile[], budget = LINK_BUDGET): Promise<Fitted> {
	const { files } = newestVersions(drafts);
	let last: Fitted | undefined;
	for (const level of ['full', 'short', 'none'] as ExcerptLevel[]) {
		const link = `${base}#c=${await encodePayload(setFromDraft(source, title, author, files, level))}`;
		last = { link, length: link.length, excerpts: level, fits: link.length <= budget };
		if (last.fits) {
			return last;
		}
	}
	return last!; // the shortest version: its length is what the viewer has to cut from
}

/** Every comment in reading order, with its file. */
export function allComments(set: CommentSet): { file: CommentFile; comment: Comment; index: number }[] {
	const out: { file: CommentFile; comment: Comment; index: number }[] = [];
	for (const f of set.files) {
		for (const c of f.comments) {
			out.push({ file: f, comment: c, index: out.length });
		}
	}
	return out;
}
