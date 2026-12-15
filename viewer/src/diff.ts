// Updating an open file in place: replace only the part that changed, so CodeMirror keeps the
// viewer's scroll position for everything above (and, mapped, below) the edit.

/** The smallest single replacement turning `a` into `b` (keeps scroll position on updates). */
export function diffRange(a: string, b: string): { from: number; to: number; insert: string } | null {
	if (a === b) {
		return null;
	}
	let start = 0;
	const min = Math.min(a.length, b.length);
	while (start < min && a.charCodeAt(start) === b.charCodeAt(start)) {
		start++;
	}
	let endA = a.length;
	let endB = b.length;
	while (endA > start && endB > start && a.charCodeAt(endA - 1) === b.charCodeAt(endB - 1)) {
		endA--;
		endB--;
	}
	return { from: start, to: endA, insert: b.slice(start, endB) };
}
