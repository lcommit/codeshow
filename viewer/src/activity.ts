// The Discord Activity's logic without the DOM or the SDK (unit-tested): the relay's API
// (docs/DISCORD-RELAY.md), the instance long-poll with its polling fallback, and which screen to
// show for an instance state.

import type { Fetcher } from './verify.ts';

export interface ActivityUser { id: string; name: string }

export interface InstanceSession {
	id: string;
	title: string;
	started: string;
	user: ActivityUser;
	mine: boolean;
}

export interface InstanceState {
	etag: string;
	instance: string;
	you: { id: string; name: string; streamer: boolean; live: string[]; bound: string[] };
	sessions: InstanceSession[];
}

export type View =
	| { kind: 'waiting'; streamer: boolean; binding: boolean }
	| { kind: 'session'; session: InstanceSession }
	| { kind: 'picker'; sessions: InstanceSession[] }
	| { kind: 'ended'; next: boolean };

/**
 * What to show. `current` is the session on screen (it stays there while it is live, even when
 * another streamer joins), `picked` the one the viewer chose in the picker. `ended` is a session
 * that ended while on screen and `endedBy` its streamer's Discord id: its ended page stays until
 * that streamer starts a new session (then it is shown) or the viewer asks for another stream.
 * Other streamers' sessions never take over on their own, however late the viewer learns of them.
 */
export function choose(st: InstanceState, o: { current?: string; picked?: string; ended?: string; endedBy?: string }): View {
	const live = st.sessions.filter(s => s.id !== o.ended);
	const byId = (id?: string) => (id ? live.find(s => s.id === id) : undefined);
	if (o.ended) {
		const again = o.endedBy ? live.find(s => s.user.id === o.endedBy) : undefined;
		if (again) {
			return { kind: 'session', session: again }; // the streamer started again
		}
		return { kind: 'ended', next: live.length > 0 };
	}
	const picked = byId(o.picked) || byId(o.current);
	if (picked) {
		return { kind: 'session', session: picked };
	}
	if (live.length === 0) {
		const binding = st.you.live.some(id => !st.you.bound.includes(id));
		return { kind: 'waiting', streamer: st.you.streamer, binding };
	}
	const mine = live.filter(s => s.mine);
	if (live.length === 1 || mine.length === 1) {
		return { kind: 'session', session: mine.length === 1 ? mine[0] : live[0] }; // a streamer sees their own
	}
	return { kind: 'picker', sessions: live };
}

/** The caller's live sessions not shown here yet (the Activity binds them on its own). */
export function toBind(st: InstanceState): string[] {
	return st.you.live.filter(id => !st.you.bound.includes(id));
}

export class ApiError extends Error {
	status: number;
	constructor(status: number, message: string) {
		super(message);
		this.name = 'ApiError';
		this.status = status;
	}
}

/** The relay's Activity API. `base` is where /discord/ is mapped (inside Discord: /.proxy/). */
export class ActivityApi {
	readonly base: URL;
	private raw: Fetcher;
	token = '';
	/** Called on a 401 to get a fresh token (refresh, else sign in again); then the request is retried once. */
	reauth: (() => Promise<void>) | undefined;

	constructor(base: URL, fetcher: Fetcher) {
		this.base = base;
		this.raw = fetcher;
	}

	url(p: string): string {
		return new URL(p, this.base).href;
	}

	/** A fetcher that adds the Activity token (for the viewer's live.json, manifests and blobs). */
	readonly fetcher: Fetcher = async (url, init = {}) => {
		const go = () => this.raw(url, { ...init, credentials: 'omit', headers: { ...(init.headers as Record<string, string> || {}), Authorization: `Bearer ${this.token}` } });
		let res = await go();
		if (res.status === 401 && this.reauth) {
			await this.reauth();
			res = await go();
		}
		return res;
	};

	async call<T>(method: 'GET' | 'POST', p: string, body?: unknown, auth = true, signal?: AbortSignal): Promise<T> {
		const init: RequestInit = { method, cache: 'no-store', credentials: 'omit', signal };
		if (body !== undefined) {
			init.body = JSON.stringify(body);
			init.headers = { 'Content-Type': 'application/json' };
		}
		let res: Response;
		try {
			res = await (auth ? this.fetcher : this.raw)(this.url(p), init);
		} catch (err: any) {
			if (err?.name === 'AbortError') {
				throw err;
			}
			throw new ApiError(0, 'Network error: the codeshow server could not be reached.');
		}
		let j: any = {};
		try {
			j = await res.json();
		} catch { /* not JSON */ }
		if (!res.ok) {
			throw new ApiError(res.status, typeof j?.error === 'string' ? j.error : `HTTP ${res.status}`);
		}
		return j as T;
	}

	config() {
		return this.call<{ application_id: string; scope: string[]; viewer?: string }>('GET', 'api/config', undefined, false);
	}

	async exchange(code: string, instanceId: string) {
		const r = await this.call<{ access_token: string; token: string; expires_in: number; user: ActivityUser }>('POST', 'api/token', { code, instance_id: instanceId }, false);
		this.token = r.token;
		return r;
	}

	async refresh() {
		const r = await this.call<{ token: string; expires_in: number }>('POST', 'api/refresh', {});
		this.token = r.token;
		return r;
	}

	instance(after: string, wait: number, signal?: AbortSignal) {
		const q = after && wait > 0 ? `?after=${encodeURIComponent(after)}&wait=${wait}` : '';
		return this.call<InstanceState>('GET', `api/instance${q}`, undefined, true, signal);
	}

	bind(session?: string) {
		return this.call<InstanceState>('POST', 'api/bind', session ? { session } : {});
	}

	unbind(session: string) {
		return this.call<InstanceState>('POST', 'api/unbind', { session });
	}

	report(session: string, reason: string, details: string) {
		return this.call<{ ok: boolean }>('POST', 'api/report', { session, reason, details });
	}
}

/**
 * Watches the instance: long-polls api/instance, falls back to short polling when held requests
 * keep failing (like LiveSession), and calls onState for every new state.
 */
export class InstanceWatcher {
	polling = false;
	private stopped = false;
	private api: ActivityApi;
	private onState: (st: InstanceState) => void;
	private onError: (err: Error) => void;
	private sleep: (ms: number) => Promise<void>;
	private heldMs: number;
	private pollMs: number;

	constructor(api: ActivityApi, onState: (st: InstanceState) => void, onError: (err: Error) => void,
		opts: { sleep?: (ms: number) => Promise<void>; heldMs?: number; pollMs?: number } = {}) {
		this.api = api;
		this.onState = onState;
		this.onError = onError;
		this.sleep = opts.sleep || (ms => new Promise(r => setTimeout(r, ms)));
		this.heldMs = opts.heldMs ?? 2000;
		this.pollMs = opts.pollMs ?? 2000;
	}

	stop() {
		this.stopped = true;
	}

	async run(): Promise<void> {
		let etag = '';
		let delay = 1000;
		let failures = 0;
		while (!this.stopped) {
			const held = !!etag && !this.polling;
			const started = Date.now();
			try {
				const st = await this.api.instance(this.polling ? '' : etag, 25);
				if (this.stopped) {
					return;
				}
				if (st.etag !== etag) {
					etag = st.etag;
					this.onState(st);
				}
				delay = 1000;
				if (held) {
					failures = 0;
				} else if (!this.polling && failures >= 2) {
					this.polling = true;
				}
				if (this.polling) {
					await this.sleep(this.pollMs);
				}
			} catch (err: any) {
				if (this.stopped) {
					return;
				}
				if (held && Date.now() - started >= this.heldMs) {
					failures++;
				}
				this.onError(err);
				if (err instanceof ApiError && (err.status === 401 || err.status === 403)) {
					return; // signed out or not in this Activity: the page says so
				}
				etag = ''; // the next request is a plain read of the current state
				await this.sleep(delay);
				delay = Math.min(delay * 2, 10000);
			}
		}
	}
}

/** Where the relay is, seen from the Activity's page. */
export function apiBase(loc: { origin: string; href: string; search: string }): URL {
	const q = new URLSearchParams(loc.search);
	// Inside Discord (frame_id present) every request goes through Discord's proxy. The `/`
	// URL mapping points at <server>/discord; '/.proxy/' reaches the same mapping and is kept by
	// Discord indefinitely (D120), so the Activity always uses it there.
	if (q.has('frame_id')) {
		return new URL('/.proxy/', loc.origin);
	}
	return new URL('./', loc.href);
}
