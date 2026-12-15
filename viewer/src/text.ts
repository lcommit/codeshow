// Small text helpers (no DOM; unit-tested).

/** A NUL byte in the first 8 KB: the same heuristic git uses for "binary". */
export function looksBinary(bytes: Uint8Array): boolean {
	const n = Math.min(bytes.byteLength, 8000);
	for (let i = 0; i < n; i++) {
		if (bytes[i] === 0) {
			return true;
		}
	}
	return false;
}

export function formatSize(n: number): string {
	return n < 1024 ? `${n} B` : n < 1024 * 1024 ? `${(n / 1024).toFixed(1)} KB` : `${(n / 1024 / 1024).toFixed(1)} MB`;
}

/** Neovim columns are 1-based byte offsets: the JS string index of byte column col in text. */
export function byteColToIndex(text: string, col: number): number {
	let bytes = 0;
	const target = Math.max(0, col - 1);
	for (let i = 0; i < text.length; i++) {
		if (bytes >= target) {
			return i;
		}
		const c = text.codePointAt(i)!;
		bytes += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4;
		if (c >= 0x10000) {
			i++;
		}
	}
	return text.length;
}
