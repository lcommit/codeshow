// The explorer's file tree, built from the (verified) manifest paths.

export interface DirNode {
	name: string;
	path: string; // '' for the root
	dirs: DirNode[];
	files: FileNode[];
}

export interface FileNode {
	name: string;
	path: string;
}

const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });

export function compareNames(a: string, b: string): number {
	return collator.compare(a, b) || (a < b ? -1 : a > b ? 1 : 0);
}

/** Builds a sorted tree (folders first, then files; natural, case-insensitive order). */
export function buildTree(paths: Iterable<string>): DirNode {
	const root: DirNode = { name: '', path: '', dirs: [], files: [] };
	const index = new Map<string, DirNode>([['', root]]);
	for (const p of paths) {
		const segs = p.split('/');
		let parent = root;
		for (let i = 0; i < segs.length - 1; i++) {
			const dirPath = segs.slice(0, i + 1).join('/');
			let d = index.get(dirPath);
			if (!d) {
				d = { name: segs[i], path: dirPath, dirs: [], files: [] };
				index.set(dirPath, d);
				parent.dirs.push(d);
			}
			parent = d;
		}
		parent.files.push({ name: segs[segs.length - 1], path: p });
	}
	const sort = (d: DirNode) => {
		d.dirs.sort((a, b) => compareNames(a.name, b.name));
		d.files.sort((a, b) => compareNames(a.name, b.name));
		d.dirs.forEach(sort);
	};
	sort(root);
	return root;
}

/** All folders that contain `path` ('' excluded), outermost first. */
export function ancestors(path: string): string[] {
	const segs = path.split('/');
	const out: string[] = [];
	for (let i = 1; i < segs.length; i++) {
		out.push(segs.slice(0, i).join('/'));
	}
	return out;
}

/**
 * Filter for the explorer's filter box: every whitespace-separated term must occur in the path
 * (case-insensitive). Results are ordered by: basename match first, then shorter paths.
 */
export function filterPaths(paths: Iterable<string>, query: string, limit = 500): { matches: string[]; more: boolean } {
	const terms = query.toLowerCase().split(/\s+/).filter(Boolean);
	if (terms.length === 0) {
		return { matches: [], more: false };
	}
	const scored: { p: string; s: number }[] = [];
	for (const p of paths) {
		const lp = p.toLowerCase();
		if (!terms.every(t => lp.includes(t))) {
			continue;
		}
		const base = lp.slice(lp.lastIndexOf('/') + 1);
		const s = (terms.every(t => base.includes(t)) ? 0 : 100000) + p.length;
		scored.push({ p, s });
	}
	scored.sort((a, b) => a.s - b.s || compareNames(a.p, b.p));
	return { matches: scored.slice(0, limit).map(x => x.p), more: scored.length > limit };
}
