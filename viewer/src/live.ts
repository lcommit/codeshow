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
	ended: boolean;
	final?: string;
	/** A throwaway session: deleted (not frozen) when the stream ends. */
	throwaway?: boolean;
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
	| { kind: 'error'; error: Error; fatal: boolean };

export const POLL_WAIT_S = 25;
/** Short polling (the fallback when long-polls keep failing): one plain read this often. */
export const POLL_INTERVAL_MS = 2000;
/** Long-polls that must fail in a row (while plain reads work) before falling back to polling. */
export const LONG_POLL_FAILURES = 2;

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
}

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

	constructor(id: string, liveBase: string, snapshotBase: string, opts: LiveOptions) {
		this.id = id;
		this.url = new URL(`${id}/live.json`, liveBase).href;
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
	}

	async fetchState(after: number | undefined): Promise<LiveState> {
		const u = after === undefined || this.polling ? this.url : `${this.url}?after=${after}&wait=${POLL_WAIT_S}`;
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
					await this.apply(st);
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
