// Content verification: every byte the viewer shows is checked against a sha256 first.
//
//   snapshots/<id>/manifest.json   sha256(bytes) MUST equal <id> (from the link or live.json)
//   snapshots/<id>/blobs/<sha>     sha256(bytes) MUST equal <sha> (from the verified manifest)
//
// A mismatch is an IntegrityError and the content is never rendered. See docs/SNAPSHOT-FORMAT.md.

export const HEX64 = /^[0-9a-f]{64}$/;
export const LIVE_ID = /^[a-z2-7]{16,64}$/;

export class IntegrityError extends Error {
	constructor(message: string) {
		super(message);
		this.name = 'IntegrityError';
	}
}

/** An HTTP failure; status 0 = network error. */
export class HttpError extends Error {
	status: number;
	fatal: boolean;
	constructor(status: number, message: string, fatal = false) {
		super(message);
		this.name = 'HttpError';
		this.status = status;
		this.fatal = fatal;
	}
}

export type Fetcher = (url: string, init?: RequestInit) => Promise<Response>;

export async function sha256Hex(bytes: Uint8Array): Promise<string> {
	const d = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes as Uint8Array<ArrayBuffer>));
	let out = '';
	for (const b of d) {
		out += b.toString(16).padStart(2, '0');
	}
	return out;
}

/** A manifest path must be relative, '/'-separated and free of '.', '..' and empty segments. */
export function isSafeRelativePath(p: unknown): p is string {
	if (typeof p !== 'string' || p.length === 0 || p.length > 4096) {
		return false;
	}
	if (p.startsWith('/') || p.includes('\\') || p.includes('\0')) {
		return false;
	}
	return p.split('/').every(seg => seg !== '' && seg !== '.' && seg !== '..');
}

export interface FileEntry {
	path: string;
	sha256: string;
	size: number;
}

export interface Manifest {
	version: 1;
	title: string;
	started?: string;
	ended?: string;
	files: FileEntry[];
}

/** Parses and validates manifest bytes that have ALREADY been hash-checked. */
export function parseManifest(bytes: Uint8Array): Manifest {
	let m: any;
	try {
		m = JSON.parse(new TextDecoder().decode(bytes));
	} catch {
		throw new IntegrityError('manifest is not valid JSON');
	}
	if (!m || m.version !== 1 || !Array.isArray(m.files)) {
		throw new IntegrityError('manifest has an unsupported format (expected version 1 with a files array)');
	}
	const seen = new Set<string>();
	const dirs = new Set<string>();
	const files: FileEntry[] = [];
	for (const f of m.files) {
		if (!f || !isSafeRelativePath(f.path) || typeof f.sha256 !== 'string' || !HEX64.test(f.sha256)
			|| !Number.isSafeInteger(f.size) || f.size < 0) {
			throw new IntegrityError(`manifest has an invalid entry: ${JSON.stringify(f && f.path)}`);
		}
		if (seen.has(f.path)) {
			throw new IntegrityError(`manifest lists ${f.path} twice`);
		}
		seen.add(f.path);
		const segs = f.path.split('/');
		for (let i = 1; i < segs.length; i++) {
			dirs.add(segs.slice(0, i).join('/'));
		}
		files.push({ path: f.path, sha256: f.sha256, size: f.size });
	}
	for (const d of dirs) {
		if (seen.has(d)) {
			throw new IntegrityError(`manifest uses ${d} as both a file and a folder`);
		}
	}
	return {
		version: 1,
		title: typeof m.title === 'string' ? m.title : '',
		started: typeof m.started === 'string' ? m.started : undefined,
		ended: typeof m.ended === 'string' ? m.ended : undefined,
		files,
	};
}

export function httpMessage(status: number, what: string): string {
	if (status === 404) {
		return `${what} not found (HTTP 404)`;
	}
	if (status === 451) {
		return `This ${what} was taken down by the server operator (HTTP 451).`;
	}
	if (status === 429) {
		return 'Too many requests right now (HTTP 429). Try again in a minute.';
	}
	if (status === 0) {
		return 'Network error: the server could not be reached.';
	}
	return `HTTP ${status}`;
}

async function fetchBytes(fetcher: Fetcher, url: string, what: string, init: RequestInit = {}): Promise<Uint8Array> {
	let res: Response;
	try {
		res = await fetcher(url, { credentials: 'omit', ...init });
	} catch (err) {
		throw new HttpError(0, httpMessage(0, what));
	}
	if (!res.ok) {
		throw new HttpError(res.status, httpMessage(res.status, what));
	}
	return new Uint8Array(await res.arrayBuffer());
}

// Verified blobs, shared by all snapshots (content-addressed, so sharing is safe).
const MAX_BLOB_CACHE_BYTES = 64 * 1024 * 1024;
const blobCache = new Map<string, Uint8Array>(); // insertion order = LRU order
let blobCacheBytes = 0;

function remember(sha: string, bytes: Uint8Array) {
	if (bytes.byteLength > MAX_BLOB_CACHE_BYTES / 4 || blobCache.has(sha)) {
		return;
	}
	blobCache.set(sha, bytes);
	blobCacheBytes += bytes.byteLength;
	for (const [k, v] of blobCache) {
		if (blobCacheBytes <= MAX_BLOB_CACHE_BYTES) {
			break;
		}
		blobCache.delete(k);
		blobCacheBytes -= v.byteLength;
	}
}

/** For tests. */
export function clearBlobCache() {
	blobCache.clear();
	blobCacheBytes = 0;
}

/** A verified snapshot: the manifest was checked against `id` before this object exists. */
export class Snapshot {
	readonly id: string;
	readonly manifest: Manifest;
	readonly files: Map<string, FileEntry>;
	private readonly root: string;
	private readonly fetcher: Fetcher;
	private readonly inflight = new Map<string, Promise<Uint8Array>>();

	private constructor(id: string, root: string, manifest: Manifest, fetcher: Fetcher) {
		this.id = id;
		this.root = root;
		this.manifest = manifest;
		this.fetcher = fetcher;
		this.files = new Map(manifest.files.map(f => [f.path, f]));
	}

	/** An empty snapshot (a live session before its first upload). */
	static empty(fetcher: Fetcher): Snapshot {
		return new Snapshot('', '', { version: 1, title: '', files: [] }, fetcher);
	}

	/** Fetches snapshots/<id>/manifest.json and verifies it. Throws IntegrityError or HttpError. */
	static async load(id: string, snapshotBase: string, fetcher: Fetcher): Promise<Snapshot> {
		if (!HEX64.test(id)) {
			throw new IntegrityError(`not a snapshot id: ${JSON.stringify(id)}`);
		}
		const root = new URL(`${id}/`, snapshotBase).href;
		const bytes = await fetchBytes(fetcher, root + 'manifest.json', 'snapshot');
		const actual = await sha256Hex(bytes);
		if (actual !== id) {
			throw new IntegrityError(`manifest hash mismatch: the link says ${id}, the content hashes to ${actual}`);
		}
		return new Snapshot(id, root, parseManifest(bytes), fetcher);
	}

	/** The verified bytes of a file listed in the manifest. */
	async read(path: string): Promise<Uint8Array> {
		const f = this.files.get(path);
		if (!f) {
			throw new HttpError(404, `${path} is not in this snapshot`);
		}
		return this.readBlob(f.sha256);
	}

	async readBlob(sha: string): Promise<Uint8Array> {
		const cached = blobCache.get(sha);
		if (cached) {
			blobCache.delete(sha);
			blobCache.set(sha, cached);
			return cached;
		}
		let p = this.inflight.get(sha);
		if (!p) {
			p = (async () => {
				const bytes = await fetchBytes(this.fetcher, `${this.root}blobs/${sha}`, 'file');
				const actual = await sha256Hex(bytes);
				if (actual !== sha) {
					throw new IntegrityError(`file hash mismatch: expected ${sha}, the content hashes to ${actual}`);
				}
				remember(sha, bytes);
				return bytes;
			})();
			this.inflight.set(sha, p);
			p.finally(() => this.inflight.delete(sha)).catch(() => { });
		}
		return p;
	}
}
