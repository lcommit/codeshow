// The viewer application: one source (a frozen snapshot or a live session), the tab model, one
// EditorPane per tab, the explorer, and a layout (desktop dockview or phone).

import { EditorPane } from './editor.ts';
import { Explorer } from './explorer.ts';
import { Follower, TabModel, cursorLines, type Cursor, type CursorStatus, type Tab } from './tabs.ts';
import { LiveSession, type Connection } from './live.ts';
import { IntegrityError, type Snapshot, type Fetcher } from './verify.ts';
import { el, icon } from './dom.ts';

export interface Site {
	mode?: string;
	home?: string;
	report?: string;
	terms?: string;
	data?: string; // static exports: where snapshots/ and live/ are, relative to the page (src/site.ts)
}

export interface Layout {
	mount(app: App): void;
	/** Reflect the tab model (tabs added, removed, replaced, activated). */
	sync(): void;
	/** Detach everything the app owns (explorer, panes, header) and remove the layout. */
	destroy(): void;
	/** Close the file drawer (phone). */
	closeDrawer?(): void;
}

export type Source = { kind: 'frozen'; id: string } | { kind: 'live'; id: string };

const README = /^readme(\.md|\.markdown|\.txt|\.rst)?$/i;

export class App {
	readonly root: HTMLElement;
	readonly model = new TabModel();
	readonly follower = new Follower(this.model);
	readonly panes = new Map<number, EditorPane>();
	readonly explorer: Explorer;
	readonly header: Header;
	readonly banner: HTMLElement;
	snapshot: Snapshot | undefined;
	source: Source;
	live: LiveSession | undefined;
	cursor: Cursor | undefined;
	cursorState: CursorStatus = { kind: 'none' };
	wrap: boolean;
	private layout: Layout | undefined;
	private base: URL;
	private fetcher: Fetcher;
	private site: Site;
	private integrityError = '';
	private connection: Connection | 'frozen' = 'connecting';
	private title = '';
	private onFatal: (title: string, lines: string[]) => void;
	private onGone: () => void;
	/** The live session is a throwaway one (deleted when the stream ends). */
	throwaway = false;
	/** dispose() ran: nothing is shown or loaded any more. */
	disposed = false;
	private onKey = (e: KeyboardEvent) => {
		if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === 'f') {
			const pane = this.activePane();
			if (pane?.view) {
				e.preventDefault();
				pane.toggleSearch();
			}
		}
	};

	constructor(opts: {
		root: HTMLElement; base: URL; fetcher: Fetcher; site: Site; source: Source; wrap: boolean;
		onFatal: (title: string, lines: string[]) => void; onGone: () => void;
	}) {
		this.root = opts.root;
		this.base = opts.base;
		this.fetcher = opts.fetcher;
		this.site = opts.site;
		this.source = opts.source;
		this.wrap = opts.wrap;
		this.onFatal = opts.onFatal;
		this.onGone = opts.onGone;
		this.explorer = new Explorer(path => this.userOpen(path));
		this.header = new Header(this);
		this.banner = el('div', { class: 'cs-banner', role: 'status', 'aria-live': 'polite', hidden: true });
		this.model.onChange(() => this.onTabs());
		document.addEventListener('keydown', this.onKey);
	}

	/**
	 * Tears the app down for good: stops the live session, destroys the layout, every editor and
	 * the explorer, and forgets the snapshot, so no file name or content stays in the DOM. The
	 * caller then shows a full-page message in `root`.
	 */
	private disposers: (() => void)[] = [];

	/** Runs fn when the app is disposed. */
	onDispose(fn: () => void) {
		this.disposers.push(fn);
	}

	dispose() {
		if (this.disposed) {
			return;
		}
		this.disposed = true;
		for (const fn of this.disposers.splice(0)) {
			fn();
		}
		this.live?.stop();
		this.live = undefined;
		document.removeEventListener('keydown', this.onKey);
		this.layout?.destroy();
		this.layout = undefined;
		for (const p of this.panes.values()) {
			p.destroy();
		}
		this.panes.clear();
		this.explorer.setFiles([]);
		this.explorer.dom.remove();
		this.banner.replaceChildren();
		this.banner.remove();
		this.header.setTitle('');
		this.snapshot = undefined;
		this.cursor = undefined;
		this.cursorState = { kind: 'none' };
		for (const k of Object.keys(this.root.dataset)) {
			delete this.root.dataset[k];
		}
		this.root.replaceChildren();
	}

	get snapshotBase(): string {
		return new URL('snapshots/', this.base).href;
	}

	get liveBase(): string {
		return new URL('live/', this.base).href;
	}

	reportUrl(): string | undefined {
		if (typeof this.site.report !== 'string') {
			return undefined;
		}
		try {
			const u = new URL(this.site.report, this.base);
			if (u.protocol !== 'https:' && u.protocol !== 'http:') {
				return undefined;
			}
			u.searchParams.set(this.source.kind === 'live' ? 'live' : 's', this.source.id);
			return u.href;
		} catch {
			return undefined;
		}
	}

	termsUrl(): string | undefined {
		if (typeof this.site.terms !== 'string') {
			return undefined;
		}
		try {
			const u = new URL(this.site.terms, this.base);
			return u.protocol === 'https:' || u.protocol === 'http:' ? u.href : undefined;
		} catch {
			return undefined;
		}
	}

	setLayout(l: Layout) {
		if (this.disposed) {
			return; // e.g. a resize after the session ended: never mount again
		}
		this.layout?.destroy();
		this.layout = l;
		l.mount(this);
		l.sync();
		this.renderStatus();
	}

	activePane(): EditorPane | undefined {
		return this.model.active === null ? undefined : this.panes.get(this.model.active);
	}

	// ---- starting ---------------------------------------------------------------------------------

	async startFrozen(id: string, snap: Snapshot) {
		this.source = { kind: 'frozen', id };
		this.connection = 'frozen';
		this.setSnapshot(snap);
		this.setTitle(snap.manifest.title);
		const readme = [...snap.files.keys()].filter(p => !p.includes('/') && README.test(p)).sort()[0];
		if (readme && this.model.tabs.length === 0) {
			this.model.open(readme, false);
		}
		this.renderStatus();
	}

	startLive(live: LiveSession) {
		this.source = { kind: 'live', id: live.id };
		this.live = live;
		let opened = false;
		live.on(e => {
			if (this.disposed) {
				return;
			}
			switch (e.kind) {
				case 'snapshot':
					this.integrityError = '';
					this.setSnapshot(e.snapshot);
					break;
				case 'state':
					this.throwaway = e.state.throwaway === true;
					this.setTitle(e.state.title);
					this.cursor = e.state.cursor;
					this.applyCursor();
					if (!opened) {
						opened = true;
						if (this.model.tabs.length === 0 && this.snapshot) {
							const readme = [...this.snapshot.files.keys()].filter(p => !p.includes('/') && README.test(p)).sort()[0];
							if (readme) {
								this.model.open(readme, true);
							}
						}
					}
					break;
				case 'connection':
					this.connection = e.connection;
					break;
				case 'ended':
					void this.switchToFrozen(e.final);
					break;
				case 'gone':
					// A throwaway session was deleted (or live.json is 404): nothing may stay on screen.
					this.onGone();
					return;
				case 'error':
					if (e.fatal) {
						this.onFatal(e.error instanceof IntegrityError ? 'Live session failed verification' : 'Live session unavailable', [e.error.message]);
						return;
					}
					if (e.error instanceof IntegrityError) {
						this.integrityError = `A live update failed verification and was not shown (${e.error.message}). Showing the last verified version.`;
					}
					break;
			}
			this.renderStatus();
		});
		void live.run();
	}

	/** The stream ended: verify the frozen snapshot, keep the open tabs, switch the URL. */
	async switchToFrozen(final: string) {
		this.connection = 'ended';
		this.renderStatus();
		try {
			const snap = await LiveSession.loadFrozen(final, this.snapshotBase, this.fetcher, {
				onRetry: err => {
					this.integrityError = '';
					this.frozenRetry = `The stream ended; loading its frozen snapshot failed (${err.message}). Retrying…`;
					this.renderStatus();
				},
			});
			this.frozenRetry = '';
			this.live = undefined;
			this.cursor = undefined;
			this.cursorState = { kind: 'none' };
			// Our own URL change; a hashchange from the user reloads the page instead.
			history.replaceState(null, '', `#s=${final}`);
			this.source = { kind: 'frozen', id: final };
			this.connection = 'frozen';
			this.ended = true;
			for (const p of this.panes.values()) {
				p.setMark(null);
			}
			this.setSnapshot(snap);
			this.setTitle(snap.manifest.title || this.title);
		} catch (err: any) {
			if (err instanceof IntegrityError) {
				this.frozenRetry = '';
				this.integrityError = `The frozen snapshot failed verification and was not shown (${err.message}).`;
			} else {
				this.frozenRetry = `The stream ended, but its frozen snapshot could not be loaded: ${err.message}`;
			}
		}
		this.renderStatus();
	}

	ended = false;
	private frozenRetry = '';

	// ---- state changes ------------------------------------------------------------------------------

	private setTitle(t: string) {
		this.title = typeof t === 'string' ? t : '';
		document.title = `${this.title ? this.title + ' — ' : ''}codeshow${this.source.kind === 'live' ? ' live' : ''}`;
		this.header.setTitle(this.title || (this.source.kind === 'live' ? 'Live session' : 'Snapshot'));
	}

	private setSnapshot(snap: Snapshot) {
		this.snapshot = snap;
		this.explorer.setFiles([...snap.files.keys()]);
		for (const t of this.model.tabs) {
			void this.panes.get(t.key)?.show(t.path, snap);
		}
		this.applyCursor();
	}

	private applyCursor() {
		if (!this.snapshot || !this.live) {
			this.explorer.setStreamer(undefined);
			return;
		}
		const { status, reveal } = this.follower.update(this.cursor, this.snapshot.files);
		this.cursorState = status;
		this.explorer.setStreamer(status.kind === 'file' ? status.path : undefined);
		this.markPanes();
		if (reveal && this.cursor) {
			this.panes.get(reveal.key)?.reveal(cursorLines(this.cursor, Number.MAX_SAFE_INTEGER));
		}
		this.renderStatus();
	}

	private markPanes() {
		const c = this.cursor;
		const target = this.cursorState.kind === 'file' ? this.cursorState.path : undefined;
		for (const t of this.model.tabs) {
			const pane = this.panes.get(t.key);
			pane?.setMark(c && target && t.path === target ? cursorLines(c, Number.MAX_SAFE_INTEGER) : null);
		}
	}

	/** Tabs changed: create/destroy panes, load replaced files, update the layout. */
	private onTabs() {
		if (this.disposed) {
			return;
		}
		const keys = new Set(this.model.tabs.map(t => t.key));
		for (const [k, pane] of this.panes) {
			if (!keys.has(k)) {
				pane.destroy();
				this.panes.delete(k);
			}
		}
		for (const t of this.model.tabs) {
			let pane = this.panes.get(t.key);
			if (!pane) {
				pane = new EditorPane(this.wrap);
				this.panes.set(t.key, pane);
			}
			if (this.snapshot && (pane.path !== t.path || !pane.view)) {
				void pane.show(t.path, this.snapshot);
			}
		}
		this.markPanes();
		this.layout?.sync();
		this.explorer.setActive(this.model.activeTab?.path);
		this.renderStatus();
	}

	// ---- user actions ----------------------------------------------------------------------------------

	userOpen(path: string) {
		if (this.live && this.follower.following && path === this.follower.target) {
			this.model.open(path, false); // the streamer's file: pin it, keep following
		} else {
			this.follower.userOpen(path);
		}
		this.layout?.closeDrawer?.();
		this.renderStatus();
	}

	userActivate(key: number) {
		this.follower.userActivate(key);
		this.renderStatus();
	}

	userClose(key: number) {
		this.follower.userClose(key);
		this.renderStatus();
	}

	userPin(key: number) {
		this.model.pin(key);
	}

	setFollowing(on: boolean) {
		this.follower.following = on;
		if (on) {
			this.applyCursor();
		}
		this.renderStatus();
	}

	setWrap(on: boolean) {
		this.wrap = on;
		for (const p of this.panes.values()) {
			p.setWrap(on);
		}
		this.renderStatus();
	}

	// ---- status ---------------------------------------------------------------------------------------

	renderStatus() {
		if (this.disposed) {
			return;
		}
		const live = this.source.kind === 'live' && !!this.live;
		// Plain state on the root element (handy for tests and for user styles; never sensitive).
		const ds = this.root.dataset;
		ds.active = this.model.activeTab?.path || '';
		ds.tabs = String(this.model.tabs.length);
		ds.following = String(live && this.follower.following);
		ds.source = this.source.kind;
		ds.connection = this.connection;
		this.header.render({
			connection: this.connection,
			live,
			ended: this.ended,
			following: this.follower.following,
			wrap: this.wrap,
			fileCount: this.snapshot ? this.snapshot.files.size : 0,
			id: this.source.id,
			hasEditor: !!this.activePane()?.view,
			integrity: !!this.integrityError,
			throwaway: live && this.throwaway,
		});
		const msgs: [string, string][] = [];
		if (this.integrityError) {
			msgs.push([this.integrityError, 'error']);
		}
		if (this.frozenRetry) {
			msgs.push([this.frozenRetry, 'warn']);
		}
		if (live && this.connection === 'reconnecting') {
			msgs.push(['Connection lost. Reconnecting…', 'warn']);
		}
		if (this.ended && !this.integrityError) {
			msgs.push(['The stream has ended. This is its frozen snapshot.', 'info']);
		}
		if (live && this.cursorState.kind === 'private') {
			msgs.push(["The streamer is in a file that isn't shared.", 'info']);
		}
		if (live && !this.follower.following && this.cursorState.kind === 'file' && this.model.activeTab?.path !== this.cursorState.path) {
			msgs.push([`Browsing on your own. The streamer is in ${this.cursorState.path}.`, 'browse']);
		}
		if (live && this.snapshot && this.snapshot.files.size === 0) {
			msgs.push(['Waiting for the streamer to share files…', 'info']);
		}
		this.banner.replaceChildren(...msgs.map(([t, k]) => el('div', { class: `cs-msg cs-msg-${k}` }, t)));
		this.banner.hidden = msgs.length === 0;
	}
}

interface HeaderState {
	connection: Connection | 'frozen';
	live: boolean;
	ended: boolean;
	following: boolean;
	wrap: boolean;
	fileCount: number;
	id: string;
	hasEditor: boolean;
	integrity: boolean;
	throwaway: boolean;
}

export const THROWAWAY_NOTE = 'disappears when the stream ends';

/** Header pieces; each layout places them where it wants. */
export class Header {
	readonly menuBtn: HTMLButtonElement;
	readonly titleEl: HTMLElement;
	readonly badge: HTMLElement;
	/** "Throwaway" (live throwaway sessions only); the note is visible on desktop, screen-reader text on phones. */
	readonly throwawayBadge: HTMLElement;
	/** The LIVE/Snapshot badge and the throwaway badge, side by side. */
	readonly badges: HTMLElement;
	readonly followBtn: HTMLButtonElement;
	readonly searchBtn: HTMLButtonElement;
	readonly wrapBtn: HTMLButtonElement;
	readonly links: HTMLElement;
	private app: App;

	constructor(app: App) {
		this.app = app;
		this.menuBtn = el('button', { class: 'cs-btn cs-icon-btn cs-menu', type: 'button', 'aria-label': 'Files', title: 'Files' }, icon('menu'));
		this.titleEl = el('h1', { class: 'cs-title' });
		this.badge = el('span', { class: 'cs-badge' });
		this.throwawayBadge = el('span', {
			class: 'cs-throwaway', hidden: true,
			title: `Throwaway session: it ${THROWAWAY_NOTE}. Nothing is kept afterwards.`,
		}, 'Throwaway', el('span', { class: 'cs-throwaway-note' }, ` · ${THROWAWAY_NOTE}`));
		this.badges = el('span', { class: 'cs-badges' }, this.badge, this.throwawayBadge);
		this.followBtn = el('button', { class: 'cs-btn cs-follow', type: 'button' });
		this.searchBtn = el('button', { class: 'cs-btn cs-icon-btn cs-search', type: 'button', 'aria-label': 'Find in file', title: 'Find in file (Ctrl/Cmd+F)' }, icon('search'));
		this.wrapBtn = el('button', { class: 'cs-btn cs-icon-btn cs-wrap', type: 'button', 'aria-label': 'Wrap long lines', title: 'Wrap long lines' }, icon('wrap'));
		this.links = el('nav', { class: 'cs-links', 'aria-label': 'Links' });
		this.followBtn.addEventListener('click', () => app.setFollowing(!app.follower.following));
		this.searchBtn.addEventListener('click', () => app.activePane()?.toggleSearch());
		this.wrapBtn.addEventListener('click', () => app.setWrap(!app.wrap));
	}

	setTitle(t: string) {
		this.titleEl.textContent = t;
		this.titleEl.title = t;
	}

	render(s: HeaderState) {
		let text: string;
		let cls: string;
		let tip: string;
		if (s.integrity) {
			text = 'Verification error';
			cls = 'error';
			tip = 'Something the server sent did not match its hash and was not shown.';
		} else if (s.live) {
			switch (s.connection) {
				case 'live': text = 'LIVE'; cls = 'live'; break;
				case 'reconnecting': text = 'Reconnecting…'; cls = 'warn'; break;
				case 'ended': text = 'Ended'; cls = 'ended'; break;
				case 'failed': text = 'Unavailable'; cls = 'error'; break;
				default: text = 'Connecting…'; cls = 'warn';
			}
			tip = `Live session: ${s.fileCount} files. Every file is checked against its sha256 before it is shown.`;
		} else {
			text = s.ended ? 'Ended · verified' : 'Snapshot · verified';
			cls = 'frozen';
			tip = `Frozen snapshot ${s.id}: ${s.fileCount} files. The manifest's sha256 matches the link; every file is checked before it is shown.`;
		}
		this.badge.textContent = text;
		this.badge.className = `cs-badge cs-badge-${cls}`;
		this.badge.title = tip;
		this.throwawayBadge.hidden = !s.throwaway;
		this.followBtn.hidden = !s.live || s.connection === 'ended' || s.connection === 'failed';
		this.followBtn.replaceChildren(icon(s.following ? 'eye' : 'compass'), el('span', {}, s.following ? 'Following' : 'Browsing'));
		this.followBtn.setAttribute('aria-pressed', String(s.following));
		this.followBtn.classList.toggle('cs-browsing', !s.following);
		this.followBtn.title = s.following
			? 'Following the streamer: their file and lines are shown. Click to browse on your own.'
			: 'Browsing on your own. Click to follow the streamer again.';
		this.wrapBtn.setAttribute('aria-pressed', String(s.wrap));
		this.searchBtn.disabled = !s.hasEditor;
		const items: HTMLElement[] = [];
		const report = this.app.reportUrl();
		if (report) {
			items.push(el('a', { class: 'cs-link', href: report, target: '_blank', rel: 'noopener noreferrer' }, 'Report'));
		}
		const terms = this.app.termsUrl();
		if (terms) {
			items.push(el('a', { class: 'cs-link', href: terms, target: '_blank', rel: 'noopener noreferrer' }, 'Terms'));
		}
		this.links.replaceChildren(...items);
		this.links.hidden = items.length === 0;
	}
}

export type { Tab };
