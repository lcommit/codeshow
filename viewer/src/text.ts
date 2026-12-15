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
