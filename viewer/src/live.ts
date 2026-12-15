// Live sessions: long-poll live.json, load each new manifest as a verified Snapshot, and report
// manifest, cursor, connection and end events. Same protocol and behaviour as the old viewer
// (docs/PROTOCOL.md): `?after=<seq>&wait=25`, backoff 1 s → 10 s, 404/451 are fatal, an ended
// session names its final (frozen) manifest.
//
// Throwaway sessions are deleted when they end: waiting viewers get `{ended: true, throwaway:
// true}` once (no final), and afterwards live.json answers 404, exactly like an id that never
// existed. Both are reported as one 'gone' event, so the page shown for a deleted session and
// for a dead or made-up link is the same.

import { HEX64, HttpError, IntegrityError, Snapshot, httpMessage, type Fetcher } from './verify.ts';
import type { Cursor } from './tabs.ts';

export interface LiveState {
	version: 1;
	session: string;
	title: string;
	started: string;
	updated: string;
	seq: number;
	manifest?: string;
	cursor?: Cursor;
	/** "closed" while the streamer's editor is not connected (no cursor is sent then). */
	editor?: 'closed';
	ended: boolean;
	final?: string;
	/** A throwaway session: deleted (not frozen) when the stream ends. */
	throwaway?: boolean;
	/** The live layer: its own counter and the unsaved buffers' versions (path → version). */
	live?: { seq: number; buffers?: Record<string, number> };
}

/**
 * The streamer's unsaved text of one shared file (live typing). Not part of any manifest, so it is
 * not hash-verified: the viewer says "unsaved".
 */
export interface LiveBuffer {
	v: number;
	lines: string[];
}

/** A line-range edit: lines [s, e) were replaced by `lines` (0-based). */
export interface LiveEdit {
	s: number;
	e: number;
	lines: string[];
}

/** The text a buffer stands for (as a saved file: a final newline). */
export function bufferText(b: LiveBuffer): string {
	return b.lines.join('\n') + '\n';
}

/** Applies an edit to a buffer in place. False: it does not fit (the caller resyncs). */
export function applyEdit(b: LiveBuffer, v: number, ed: LiveEdit): boolean {
	if (v !== b.v + 1 || ed.s < 0 || ed.e < ed.s || ed.e > b.lines.length) {
		return false;
	}
	b.lines.splice(ed.s, ed.e - ed.s, ...ed.lines);
	if (b.lines.length === 0) {
		b.lines.push('');
	}
	b.v = v;
	return true;
}

/** The smallest WebSocket surface the session needs (tests pass a fake). */
export interface WSLike {
	onopen: ((ev: any) => void) | null;
	onmessage: ((ev: { data: any }) => void) | null;
	onclose: ((ev: { code: number; reason?: string }) => void) | null;
	onerror: ((ev: any) => void) | null;
	close(code?: number, reason?: string): void;
}

/** The page shown when a session is gone (a deleted throwaway session, or a dead/unknown link). */
export const GONE_TITLE = "This stream's code session has ended";
export const GONE_TEXT = 'Its code is no longer available here.';

export type Connection = 'connecting' | 'live' | 'reconnecting' | 'ended' | 'failed';

export type LiveEvent =
	| { kind: 'snapshot'; snapshot: Snapshot; previous: Snapshot | undefined }
	| { kind: 'state'; state: LiveState }
	| { kind: 'connection'; connection: Connection }
	| { kind: 'ended'; final: string }
	| { kind: 'gone' }
	| { kind: 'error'; error: Error; fatal: boolean }
	/** Live typing: a buffer changed (edit: just these lines), appeared, or went away (undefined). */
	| { kind: 'buffer'; path: string; buffer: LiveBuffer | undefined; edit?: LiveEdit }
	/** The live cursor moved (without a new state). */
	| { kind: 'cursor'; cursor: Cursor | undefined };

export const POLL_WAIT_S = 25;
/** Short polling (the fallback when long-polls keep failing): one plain read this often. */
export const POLL_INTERVAL_MS = 2000;
/** Long-polls that must fail in a row (while plain reads work) before falling back to polling. */
export const LONG_POLL_FAILURES = 2;
/** A live WebSocket that has said nothing after this long is held by something in between. */
export const WS_FIRST_MS = 4000;

/**
 * True when there is nothing (left) to show: live.json answered 404 (the session was deleted, or
 * never existed), or the session ended as a throwaway session (deleted, no frozen snapshot).
 */
export function sessionGone(x: LiveState | unknown): boolean {
	if (x instanceof HttpError) {
		return x.fatal && x.status === 404; // only live.json's own 404 is fatal (a pruned manifest is not)
	}
	const st = x as LiveState | undefined;
	return !!st && typeof st === 'object' && st.ended === true && !st.final && st.throwaway === true;
}

export interface LiveOptions {
	fetcher: Fetcher;
	sleep?: (ms: number) => Promise<void>;
	pollIntervalMs?: number;
	/**
	 * A failed long-poll counts towards the polling fallback only if it was held at least this
	 * long (default 2 s): a proxy cutting held requests, not a server that is down or restarting.
	 */
	heldMs?: number;
	/**
	 * Opens the live WebSocket (`live/<id>/ws`); absent or false: long-poll only (static exports,
	 * the Discord Activity, whose requests carry a token header a browser WebSocket cannot send).
	 */
	webSocket?: ((url: string) => WSLike) | false;
	/** WebSocket opens that must fail in a row before falling back to long-polls (default 2). */
	wsAttempts?: number;
	/** How long a new WebSocket may stay silent before it counts as hung (tests). */
	wsFirstMs?: number;
}

/** How live state arrives: the WebSocket, or long-polls of live.json (the fallback). */
export type Transport = 'ws' | 'poll';

export class LiveSession {
	readonly id: string;
	state: LiveState | undefined;
	snapshot: Snapshot | undefined;
	connection: Connection = 'connecting';
	private url: string;
	private snapshotBase: string;
	private fetcher: Fetcher;
	private sleep: (ms: number) => Promise<void>;
	private stopped = false;
	private listeners: ((e: LiveEvent) => void)[] = [];
	private abort: AbortController | undefined;
	/**
	 * Short polling instead of long-polls: set when long-polls keep failing while plain reads
	 * work (a proxy that cuts or buffers held requests, e.g. inside a Discord Activity). The
	 * viewer never needs SSE.
	 */
	polling = false;
	private pollIntervalMs: number;
	private heldMs: number;
	private wsFactory: ((url: string) => WSLike) | undefined;
	private wsAttempts: number;
	private wsFirstMs: number;
	private ws: WSLike | undefined;
	readonly wsUrl: string;
	private buffersUrl: string;
	/** The streamer's unsaved buffers (live typing), by path. */
	readonly buffers = new Map<string, LiveBuffer>();
	transport: Transport = 'poll';
	/** The live layer's counter last seen (long-poll: `lafter`). */
	private lseq = -1;

	constructor(id: string, liveBase: string, snapshotBase: string, opts: LiveOptions) {
		this.id = id;
		this.url = new URL(`${id}/live.json`, liveBase).href;
		this.buffersUrl = new URL(`${id}/buffers.json`, liveBase).href;
		const w = new URL(`${id}/ws`, liveBase);
		w.protocol = w.protocol === 'https:' ? 'wss:' : 'ws:';
		this.wsUrl = w.href;
		this.wsFactory = opts.webSocket || undefined;
		this.wsAttempts = opts.wsAttempts ?? 2;
		this.wsFirstMs = opts.wsFirstMs ?? WS_FIRST_MS;
		this.snapshotBase = snapshotBase;
		this.fetcher = opts.fetcher;
		this.sleep = opts.sleep || (ms => new Promise(r => setTimeout(r, ms)));
		this.pollIntervalMs = opts.pollIntervalMs ?? POLL_INTERVAL_MS;
		this.heldMs = opts.heldMs ?? 2000;
	}

	on(fn: (e: LiveEvent) => void) {
		this.listeners.push(fn);
	}

	private emit(e: LiveEvent) {
		for (const fn of this.listeners) {
			fn(e);
		}
	}

	private setConnection(c: Connection) {
		if (this.connection !== c) {
			this.connection = c;
			this.emit({ kind: 'connection', connection: c });
		}
	}

	stop() {
		this.stopped = true;
		this.abort?.abort();
		try {
			this.ws?.close(1000);
		} catch { }
	}

	async fetchState(after: number | undefined): Promise<LiveState> {
		const u = after === undefined || this.polling ? this.url : `${this.url}?after=${after}&wait=${POLL_WAIT_S}${this.lseq >= 0 ? `&lafter=${this.lseq}` : ''}`;
		this.abort = typeof AbortController === 'function' ? new AbortController() : undefined;
		let res: Response;
		try {
			res = await this.fetcher(u, { credentials: 'omit', cache: 'no-store', signal: this.abort?.signal });
		} catch {
			throw new HttpError(0, httpMessage(0, 'live session'));
		}
		if (!res.ok) {
			throw new HttpError(res.status, httpMessage(res.status, 'live session'), res.status === 404 || res.status === 451);
		}
		let st: any;
		try {
			st = await res.json();
		} catch {
			throw new HttpError(res.status, 'unexpected live.json (not JSON)');
		}
		if (!st || st.version !== 1 || typeof st.seq !== 'number') {
			throw new HttpError(res.status, 'unexpected live.json');
		}
		if ((st.manifest && !HEX64.test(st.manifest)) || (st.final && !HEX64.test(st.final))) {
			throw new IntegrityError('live.json names an invalid manifest hash');
		}
		return st as LiveState;
	}

	/** Applies a state: loads (and verifies) a new manifest first, then reports. */
	async apply(st: LiveState): Promise<void> {
		if (st.ended) {
			// The stream is over; its live manifests are gone. The frozen snapshot is next.
			this.state = st;
			this.stopped = true;
			this.setConnection('ended');
			if (st.final) {
				this.emit({ kind: 'ended', final: st.final });
			} else if (sessionGone(st)) {
				this.emit({ kind: 'gone' }); // a throwaway session: deleted, nothing is kept
			} else {
				// Not something the server sends; stop rather than poll an ended session in a loop.
				this.emit({ kind: 'error', error: new HttpError(200, 'The stream ended without a frozen snapshot.', true), fatal: true });
			}
			return;
		}
		const prev = this.snapshot;
		if (!prev || (st.manifest || '') !== prev.id) {
			const next = st.manifest
				? await Snapshot.load(st.manifest, this.snapshotBase, this.fetcher)
				: Snapshot.empty(this.fetcher);
			this.snapshot = next;
			this.emit({ kind: 'snapshot', snapshot: next, previous: prev });
		}
		this.state = st;
		this.emit({ kind: 'state', state: st });
	}

	/**
	 * Loads (and verifies) the frozen snapshot of an ended session. Network and server errors are
	 * retried with backoff (1 s → 10 s) until `cancelled()`; a hash mismatch, 404 or 451 is final.
	 * `onRetry` reports each failed attempt.
	 */
	static async loadFrozen(final: string, snapshotBase: string, fetcher: Fetcher, opts: {
		sleep?: (ms: number) => Promise<void>; cancelled?: () => boolean; onRetry?: (err: Error) => void;
	} = {}): Promise<Snapshot> {
		const sleep = opts.sleep || (ms => new Promise(r => setTimeout(r, ms)));
		let delay = 1000;
		for (;;) {
			try {
				return await Snapshot.load(final, snapshotBase, fetcher);
			} catch (err: any) {
				const permanent = err instanceof IntegrityError || (err instanceof HttpError && (err.status === 404 || err.status === 451));
				if (permanent || opts.cancelled?.()) {
					throw err;
				}
				opts.onRetry?.(err);
				await sleep(delay);
				delay = Math.min(delay * 2, 10000);
			}
		}
	}

	/** Runs until the session ends, fails fatally, or stop() is called. */
	async run(): Promise<void> {
		if (this.wsFactory && !this.polling) {
			if (await this.runWS()) {
				return;
			}
			this.transport = 'poll'; // the WebSocket cannot be opened here (a proxy): long-poll
		}
		await this.runPoll();
	}

	private setBuffer(path: string, b: LiveBuffer | undefined, edit?: LiveEdit) {
		if (b) {
			this.buffers.set(path, b);
		} else if (!this.buffers.delete(path)) {
			return;
		}
		this.emit({ kind: 'buffer', path, buffer: b, edit });
	}

	private clearBuffers() {
		for (const p of [...this.buffers.keys()]) {
			this.setBuffer(p, undefined);
		}
	}

	/**
	 * Long-poll: the state's live summary changed. Reads buffers.json when the versions differ, and
	 * reports a cursor that moved without a new state.
	 */
	private async applyLive(st: LiveState, cursorOnly: boolean) {
		const want = st.live?.buffers || {};
		const differs = Object.keys(want).length !== this.buffers.size ||
			Object.entries(want).some(([p, v]) => this.buffers.get(p)?.v !== v);
		if (differs) {
			let got: { buffers?: Record<string, { v: number; text: string }> } = {};
			if (Object.keys(want).length > 0) {
				try {
					const res = await this.fetcher(this.buffersUrl, { credentials: 'omit', cache: 'no-store' });
					got = res.ok ? await res.json() : {};
				} catch {
					got = {};
				}
			}
			const bufs = got.buffers && typeof got.buffers === 'object' ? got.buffers : {};
			for (const p of [...this.buffers.keys()]) {
				if (!bufs[p]) {
					this.setBuffer(p, undefined);
				}
			}
			for (const [p, b] of Object.entries(bufs)) {
				if (b && typeof b.text === 'string' && typeof b.v === 'number' && this.buffers.get(p)?.v !== b.v) {
					const lines = b.text.endsWith('\n') ? b.text.slice(0, -1).split('\n') : b.text.split('\n');
					this.setBuffer(p, { v: b.v, lines });
				}
			}
		}
		this.lseq = st.live?.seq ?? 0;
		if (cursorOnly) {
			if (this.state) {
				this.state = { ...this.state, cursor: st.cursor, live: st.live };
			}
			this.emit({ kind: 'cursor', cursor: st.cursor });
		}
	}

	/**
	 * The WebSocket: the server sends the state, every unsaved buffer, "ready", then each change.
	 * Returns true when the session is over (ended, gone, fatal, stopped); false to fall back to
	 * long-polls (the socket never opened, twice in a row).
	 */
	private async runWS(): Promise<boolean> {
		let failedOpens = 0;
		let delay = 1000;
		while (!this.stopped) {
			const r = await this.wsOnce();
			if (r === 'done' || this.stopped) {
				return true;
			}
			if (r === 'never-opened' || r === 'hung') {
				// A socket that hangs (a proxy that swallows the upgrade) counts as both attempts.
				failedOpens = r === 'hung' ? this.wsAttempts : failedOpens + 1;
				// Long-poll only when plain HTTP reaches the server (a proxy that refuses WebSockets).
				// When it does not, the network or the server is down: keep trying the WebSocket.
				if (failedOpens >= this.wsAttempts && await this.reachable()) {
					return false;
				}
			} else {
				failedOpens = 0;
				delay = 1000;
			}
			this.setConnection('reconnecting');
			await this.sleep(delay);
			delay = Math.min(delay * 2, 10000);
		}
		return true;
	}

	/** Does live.json answer (any answer from the codeshow server, even 404 or 451)? */
	private async reachable(): Promise<boolean> {
		if (this.stopped) {
			return true;
		}
		try {
			await this.fetchState(undefined);
			return true;
		} catch (err: any) {
			// 0: no connection; 502–504: a proxy is up but the server behind it is not.
			return !(err instanceof HttpError) || !(err.status === 0 || (err.status >= 502 && err.status <= 504));
		}
	}

	private wsOnce(): Promise<'done' | 'never-opened' | 'lost' | 'hung'> {
		return new Promise(resolve => {
			let ws: WSLike;
			try {
				ws = this.wsFactory!(this.wsUrl);
			} catch {
				resolve('never-opened');
				return;
			}
			this.ws = ws;
			let opened = false;
			let done = false;
			let chain: Promise<void> = Promise.resolve();
			let seen = new Set<string>();
			// The server sends the state as soon as the socket is up: nothing within WS_FIRST_MS
			// means something in between holds the upgrade (it never opens, or opens and stays mute).
			let gotMessage = false;
			const hung = setTimeout(() => { if (!gotMessage) { finish('hung'); } }, this.wsFirstMs);
			const finish = (r: 'done' | 'never-opened' | 'lost' | 'hung') => {
				clearTimeout(hung);
				if (!done) {
					done = true;
					try {
						ws.close(1000);
					} catch { }
					resolve(r);
				}
			};
			ws.onopen = () => {
				opened = true;
				this.transport = 'ws';
			};
			ws.onerror = () => { };
			ws.onmessage = ev => {
				gotMessage = true;
				chain = chain.then(async () => {
					if (done || this.stopped) {
						return;
					}
					let m: any;
					try {
						m = JSON.parse(typeof ev.data === 'string' ? ev.data : '');
					} catch {
						return;
					}
					try {
						const over = await this.onWSMessage(m, seen);
						if (m && m.t === 'ready') {
							seen = new Set();
						}
						if (over) {
							finish('done');
						}
					} catch (err: any) {
						const fatal = err instanceof HttpError && err.fatal;
						if (sessionGone(err)) {
							this.stopped = true;
							this.setConnection('ended');
							this.emit({ kind: 'gone' });
							finish('done');
						} else if (fatal || (!this.snapshot && err instanceof IntegrityError)) {
							this.stopped = true;
							this.setConnection('failed');
							this.emit({ kind: 'error', error: err, fatal: true });
							finish('done');
						} else {
							// A bad update (a pruned manifest, a failed verification): start over.
							this.emit({ kind: 'error', error: err, fatal: false });
							finish('lost');
						}
					}
				});
			};
			ws.onclose = ev => {
				void chain.then(async () => {
					if (done) {
						return;
					}
					if (ev.code === 4404 || ev.code === 4451) {
						// Gone or taken down: live.json says which, with the usual errors.
						try {
							const st = await this.fetchState(undefined);
							await this.apply(st);
							if (st.ended) {
								return finish('done');
							}
						} catch (err: any) {
							if (sessionGone(err)) {
								this.stopped = true;
								this.setConnection('ended');
								this.emit({ kind: 'gone' });
								return finish('done');
							}
							if (err instanceof HttpError && err.fatal) {
								this.stopped = true;
								this.setConnection('failed');
								this.emit({ kind: 'error', error: err, fatal: true });
								return finish('done');
							}
						}
					}
					if (this.state?.ended) {
						return finish('done');
					}
					finish(opened ? 'lost' : 'never-opened');
				});
			};
		});
	}

	/** One WebSocket message. Returns true when the session is over. */
	private async onWSMessage(m: any, seen: Set<string>): Promise<boolean> {
		if (!m || typeof m !== 'object') {
			return false;
		}
		switch (m.t) {
			case 'state': {
				const st = m.state;
				if (!st || st.version !== 1 || typeof st.seq !== 'number') {
					throw new HttpError(200, 'unexpected live state');
				}
				if ((st.manifest && !HEX64.test(st.manifest)) || (st.final && !HEX64.test(st.final))) {
					throw new IntegrityError('live state names an invalid manifest hash');
				}
				if (st.ended || st.editor === 'closed') {
					this.clearBuffers();
				}
				await this.apply(st as LiveState);
				if (!st.ended) {
					this.setConnection('live');
				}
				return !!st.ended;
			}
			case 'buf':
				if (typeof m.path === 'string' && Array.isArray(m.lines) && typeof m.v === 'number') {
					seen.add(m.path);
					this.setBuffer(m.path, { v: m.v, lines: m.lines.map(String) });
				}
				return false;
			case 'edit': {
				const b = this.buffers.get(m.path);
				const ed: LiveEdit = { s: m.s || 0, e: m.e || 0, lines: Array.isArray(m.lines) ? m.lines.map(String) : [] };
				if (!b || !applyEdit(b, m.v, ed)) {
					throw new Error('a live edit did not fit; reconnecting');
				}
				seen.add(m.path);
				this.emit({ kind: 'buffer', path: m.path, buffer: b, edit: ed });
				return false;
			}
			case 'drop':
				this.setBuffer(m.path, undefined);
				return false;
			case 'ready':
				// The initial burst is complete: buffers not in it were dropped while we were away.
				for (const p of [...this.buffers.keys()]) {
					if (!seen.has(p)) {
						this.setBuffer(p, undefined);
					}
				}
				return false;
			case 'cur':
				if (this.state) {
					this.state = { ...this.state, cursor: m.cursor || undefined };
				}
				this.emit({ kind: 'cursor', cursor: m.cursor || undefined });
				return false;
		}
		return false;
	}

	private async runPoll(): Promise<void> {
		let delay = 1000;
		let after: number | undefined;
		let longPollFailures = 0;
		while (!this.stopped) {
			const longPoll = after !== undefined && !this.polling;
			const started = Date.now();
			try {
				const st = await this.fetchState(after);
				if (this.stopped) {
					return;
				}
				if (after === undefined || st.seq > after || st.ended) {
					if (st.ended || st.editor === 'closed') {
						this.clearBuffers();
					}
					await this.apply(st);
					if (!st.ended) {
						await this.applyLive(st, false);
					}
				} else if ((st.live?.seq ?? 0) !== this.lseq) {
					await this.applyLive(st, true);
				}
				after = st.seq;
				if (!st.ended) {
					this.setConnection('live');
				}
				delay = 1000;
				if (longPoll) {
					longPollFailures = 0;
				} else if (!this.polling && longPollFailures >= LONG_POLL_FAILURES) {
					this.polling = true; // plain reads work, held ones do not: poll from now on
				}
				if (this.polling && !st.ended) {
					await this.sleep(this.pollIntervalMs);
				}
			} catch (err: any) {
				if (this.stopped) {
					return;
				}
				if (longPoll && !(err instanceof IntegrityError) && Date.now() - started >= this.heldMs) {
					longPollFailures++;
				}
				const fatal = err instanceof HttpError && err.fatal; // live.json itself is taken down (451)
				const first = !this.snapshot;
				if (sessionGone(err)) {
					// live.json is 404: deleted (a throwaway session we missed the end of) or never existed
					this.stopped = true;
					this.setConnection('ended');
					this.emit({ kind: 'gone' });
					return;
				}
				if (fatal || (first && err instanceof IntegrityError)) {
					this.stopped = true;
					this.setConnection('failed');
					this.emit({ kind: 'error', error: err, fatal: true });
					return;
				}
				this.emit({ kind: 'error', error: err, fatal: false });
				this.setConnection('reconnecting');
				// A pruned manifest (404 on the manifest), a network error, a bad update: re-read the
				// state from scratch, with backoff. The last verified snapshot stays on screen.
				after = undefined;
				await this.sleep(delay);
				delay = Math.min(delay * 2, 10000);
			}
		}
	}
}
