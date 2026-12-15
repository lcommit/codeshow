// A small, strict raw-DEFLATE decoder (RFC 1951) for comment links (D212). Browsers'
// DecompressionStream differs between engines (Node and some browsers accept data after the end of
// the stream), so the viewer decodes with this and behaves exactly like the Go side:
//   - output is capped (a zip bomb stops at `cap` bytes, it is never unpacked);
//   - anything after the final block (beyond the last byte's padding bits) is an error;
//   - every malformed input is an error, never a partial result.
// After the classic "puff" decoder by Mark Adler (zlib's contrib/puff). Inputs are small (≤ 12 KB).

export class InflateError extends Error {
	readonly tooLarge: boolean;
	constructor(message: string, tooLarge = false) {
		super(message);
		this.name = 'InflateError';
		this.tooLarge = tooLarge;
	}
}

const LBASE = [3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115, 131, 163, 195, 227, 258];
const LEXT = [0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3, 4, 4, 4, 4, 5, 5, 5, 5, 0];
const DBASE = [1, 2, 3, 4, 5, 7, 9, 13, 17, 25, 33, 49, 65, 97, 129, 193, 257, 385, 513, 769, 1025, 1537, 2049, 3073, 4097, 6145, 8193, 12289, 16385, 24577];
const DEXT = [0, 0, 0, 0, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10, 11, 11, 12, 12, 13, 13];
const CLORDER = [16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15];

interface Huffman {
	count: Uint16Array; // codes per length (0..15)
	symbol: Uint16Array; // symbols in canonical order
}

function huffman(lengths: ArrayLike<number>, strict = true): Huffman {
	const count = new Uint16Array(16);
	for (let i = 0; i < lengths.length; i++) {
		count[lengths[i]]++;
	}
	count[0] = 0;
	let left = 1;
	let total = 0;
	for (let len = 1; len < 16; len++) {
		left = left * 2 - count[len];
		total += count[len];
		if (left < 0) {
			throw new InflateError('over-subscribed code');
		}
	}
	// Like Go's compress/flate (the other decoder of comment links): a code sent in a dynamic block
	// must be complete, empty, or a single code of length 1. Anything else is refused on both sides.
	// (The fixed distance code, 30 of 32, is incomplete by definition.)
	if (strict && left > 0 && total !== 0 && !(total === 1 && count[1] === 1)) {
		throw new InflateError('incomplete code');
	}
	const offs = new Uint16Array(16);
	for (let len = 1; len < 15; len++) {
		offs[len + 1] = offs[len] + count[len];
	}
	const symbol = new Uint16Array(lengths.length);
	for (let s = 0; s < lengths.length; s++) {
		if (lengths[s] !== 0) {
			symbol[offs[lengths[s]]++] = s;
		}
	}
	return { count, symbol };
}

let fixedLit: Huffman | undefined;
let fixedDist: Huffman | undefined;

function fixed(): [Huffman, Huffman] {
	if (!fixedLit || !fixedDist) {
		const l = new Uint8Array(288);
		l.fill(8, 0, 144);
		l.fill(9, 144, 256);
		l.fill(7, 256, 280);
		l.fill(8, 280, 288);
		fixedLit = huffman(l, false);
		fixedDist = huffman(new Uint8Array(30).fill(5), false);
	}
	return [fixedLit, fixedDist];
}

/** Inflates raw DEFLATE data, at most `cap` bytes of output. Throws InflateError. */
export function inflateRawSync(input: Uint8Array, cap: number): Uint8Array {
	let pos = 0; // next input byte
	let bitbuf = 0;
	let bitcnt = 0;
	let out = new Uint8Array(Math.min(cap, Math.max(1024, input.length * 4)));
	let n = 0;

	const bits = (need: number): number => {
		let val = bitbuf;
		while (bitcnt < need) {
			if (pos >= input.length) {
				throw new InflateError('unexpected end of data');
			}
			val |= input[pos++] << bitcnt;
			bitcnt += 8;
		}
		bitbuf = val >>> need;
		bitcnt -= need;
		return val & ((1 << need) - 1);
	};
	const put = (b: number) => {
		if (n >= cap) {
			throw new InflateError('too large', true);
		}
		if (n >= out.length) {
			const bigger = new Uint8Array(Math.min(cap, out.length * 2));
			bigger.set(out);
			out = bigger;
		}
		out[n++] = b;
	};
	const decode = (h: Huffman): number => {
		let code = 0;
		let first = 0;
		let index = 0;
		for (let len = 1; len < 16; len++) {
			code |= bits(1);
			const count = h.count[len];
			if (code - count < first) {
				return h.symbol[index + (code - first)];
			}
			index += count;
			first += count;
			first <<= 1;
			code <<= 1;
		}
		throw new InflateError('invalid code');
	};
	const codes = (lit: Huffman, dist: Huffman) => {
		for (;;) {
			const sym = decode(lit);
			if (sym < 256) {
				put(sym);
			} else if (sym === 256) {
				return;
			} else {
				const s = sym - 257;
				if (s >= 29) {
					throw new InflateError('invalid length');
				}
				const len = LBASE[s] + bits(LEXT[s]);
				const ds = decode(dist);
				if (ds >= 30) {
					throw new InflateError('invalid distance');
				}
				const d = DBASE[ds] + bits(DEXT[ds]);
				if (d > n) {
					throw new InflateError('distance too far back');
				}
				for (let i = 0; i < len; i++) {
					put(out[n - d]);
				}
			}
		}
	};

	let last = 0;
	do {
		last = bits(1);
		const type = bits(2);
		if (type === 0) {
			bitbuf = 0;
			bitcnt = 0; // stored blocks start on a byte boundary
			if (pos + 4 > input.length) {
				throw new InflateError('unexpected end of data');
			}
			const len = input[pos] | (input[pos + 1] << 8);
			const nlen = input[pos + 2] | (input[pos + 3] << 8);
			pos += 4;
			if (len !== (~nlen & 0xffff)) {
				throw new InflateError('stored block length mismatch');
			}
			if (pos + len > input.length) {
				throw new InflateError('unexpected end of data');
			}
			for (let i = 0; i < len; i++) {
				put(input[pos++]);
			}
		} else if (type === 1) {
			const [l, d] = fixed();
			codes(l, d);
		} else if (type === 2) {
			const nlen = bits(5) + 257;
			const ndist = bits(5) + 1;
			const ncode = bits(4) + 4;
			if (nlen > 286 || ndist > 30) {
				throw new InflateError('bad counts');
			}
			const lengths = new Uint8Array(19);
			for (let i = 0; i < ncode; i++) {
				lengths[CLORDER[i]] = bits(3);
			}
			const lencode = huffman(lengths);
			const all = new Uint8Array(nlen + ndist);
			for (let i = 0; i < nlen + ndist;) {
				const sym = decode(lencode);
				if (sym < 16) {
					all[i++] = sym;
					continue;
				}
				let len = 0;
				let rep: number;
				if (sym === 16) {
					if (i === 0) {
						throw new InflateError('repeat with no first length');
					}
					len = all[i - 1];
					rep = 3 + bits(2);
				} else if (sym === 17) {
					rep = 3 + bits(3);
				} else {
					rep = 11 + bits(7);
				}
				if (i + rep > nlen + ndist) {
					throw new InflateError('too many lengths');
				}
				while (rep--) {
					all[i++] = len;
				}
			}
			if (all[256] === 0) {
				throw new InflateError('no end-of-block code');
			}
			codes(huffman(all.subarray(0, nlen)), huffman(all.subarray(nlen)));
		} else {
			throw new InflateError('invalid block type');
		}
	} while (!last);
	if (pos !== input.length) {
		throw new InflateError('data after the end of the stream');
	}
	return out.slice(0, n);
}
