// Writing comments in the viewer (D211): select lines → "Comment" → a plain-text note. Drafts stay
// in this browser (localStorage) until the viewer shares them as one link (src/comments.ts) or
// discards them. Nothing here talks to the network: the link is built and copied locally.

import type { App } from './app.ts';
import type { EditorPane } from './editor.ts';
import type { LineSel, Note } from './notes.ts';
import { LIMITS, LINK_BUDGET, canCompress, cleanLine, cleanText, fitLink, newestVersions, type CommentSource, type DraftComment, type DraftFile, type Fitted } from './comments.ts';
import { el, icon } from './dom.ts';

export const NAME_KEY = 'codeshow.comments.name';
const DRAFT_PREFIX = 'codeshow.comments.v1:';
const KEEP_DAYS = 30;
export const MAX_TEXT_CHARS = 2000;
export const MAX_NAME_CHARS = 64;

interface StoredComment extends DraftComment {
	id: string;
}

interface StoredFile extends DraftFile {
	comments: StoredComment[];
}

interface Stored {
	v: 1;
	title: string;
	manifest?: string; // live sessions: the newest manifest a comment was written on
	updated: number; // ms
	files: StoredFile[];
}

function storage(): Storage | undefined {
	try {
		return window.localStorage;
	} catch {
		return undefined; // blocked (some embedded or private contexts): drafts live in memory only
	}
}

function randomId(): string {
	const b = new Uint8Array(6);
	crypto.getRandomValues(b);
	return [...b].map(x => x.toString(16).padStart(2, '0')).join('');
}

/** Removes drafts not touched for 30 days (they are on the viewer's device only). */
function prune(st: Storage) {
	const old = Date.now() - KEEP_DAYS * 86400_000;
	for (let i = st.length - 1; i >= 0; i--) {
		const k = st.key(i);
		if (!k || !k.startsWith(DRAFT_PREFIX)) {
			continue;
		}
		try {
			const d = JSON.parse(st.getItem(k) || '');
			if (!d || typeof d.updated !== 'number' || d.updated < old) {
				st.removeItem(k);
			}
		} catch {
			st.removeItem(k);
		}
	}
}

function validStored(d: any): d is Stored {
	return d && d.v === 1 && Array.isArray(d.files) && d.files.every((f: any) => f && typeof f.path === 'string' && typeof f.sha256 === 'string' &&
		Array.isArray(f.comments) && f.comments.every((c: any) => c && typeof c.id === 'string' && Number.isSafeInteger(c.line) &&
			Number.isSafeInteger(c.end) && typeof c.text === 'string' && Array.isArray(c.lines)));
}

export class Annotator {
	private app: App;
	/** Where links point (the viewer's own address); undefined: links cannot be made here. */
	private base: string | undefined;
	private discord: boolean;
	private key = '';
	private source: CommentSource | undefined;
	private data: Stored = { v: 1, title: '', updated: 0, files: [] };
	private overlay: HTMLElement | undefined;
	private listeners: (() => void)[] = [];
	readonly bar: HTMLElement;
	private barText: HTMLElement;
	private barBtn: HTMLButtonElement;
	private onStorage = (e: StorageEvent) => {
		if (e.key === this.key) {
			this.load();
			this.changed();
		}
	};

	constructor(app: App, base: string | undefined, discord: boolean) {
		this.app = app;
		this.base = base;
		this.discord = discord;
		this.barText = el('span', { class: 'cs-selbar-text', role: 'status', 'aria-live': 'polite' });
		this.barBtn = el('button', { class: 'cs-btn cs-primary cs-selbar-go', type: 'button' }, icon('comment'), el('span', {}, 'Comment'));
		const clear = el('button', { class: 'cs-btn cs-icon-btn cs-selbar-clear', type: 'button', 'aria-label': 'Clear the selection', title: 'Clear the selection' }, icon('close'));
		this.bar = el('div', { class: 'cs-selbar', hidden: true }, this.barText, this.barBtn, clear);
		this.barBtn.addEventListener('click', () => this.compose());
		clear.addEventListener('click', () => this.app.activePane()?.select(null));
		const st = storage();
		if (st) {
			try {
				prune(st);
			} catch { }
		}
		window.addEventListener('storage', this.onStorage);
	}

	dispose() {
		window.removeEventListener('storage', this.onStorage);
		this.closeOverlay();
		this.bar.remove();
	}

	onChange(fn: () => void) {
		this.listeners.push(fn);
	}

	private changed() {
		for (const fn of this.listeners) {
			fn();
		}
	}

	// ---- the source and its drafts ----------------------------------------------------------------

	/** The snapshot or session comments are about. Moving to a new key keeps existing drafts. */
	setSource(src: CommentSource, storeKey: string, title: string) {
		const oldKey = this.key;
		const oldData = this.data;
		this.source = src;
		this.key = DRAFT_PREFIX + storeKey;
		if (oldKey === this.key) {
			this.data.title = title || this.data.title;
			return;
		}
		this.load();
		this.data.title = title || this.data.title;
		if (oldKey && oldData.files.length) {
			// The stream ended: its drafts move to the frozen snapshot (same files, same hashes).
			for (const f of oldData.files) {
				for (const c of f.comments) {
					this.fileOf(f.path, f.sha256).comments.push(c);
				}
			}
			this.save();
			try {
				storage()?.removeItem(oldKey);
			} catch { }
		}
		this.changed();
	}

	private load() {
		this.data = { v: 1, title: '', updated: Date.now(), files: [] };
		try {
			const raw = storage()?.getItem(this.key);
			const d = raw ? JSON.parse(raw) : undefined;
			if (validStored(d)) {
				this.data = d;
			}
		} catch { }
	}

	private save() {
		this.data.updated = Date.now();
		const st = storage();
		if (!st) {
			return;
		}
		try {
			if (this.count === 0) {
				st.removeItem(this.key);
			} else {
				st.setItem(this.key, JSON.stringify(this.data));
			}
		} catch { }
	}

	get count(): number {
		return this.data.files.reduce((n, f) => n + f.comments.length, 0);
	}

	private fileOf(path: string, sha: string): StoredFile {
		let f = this.data.files.find(x => x.path === path && x.sha256 === sha);
		if (!f) {
			f = { path, sha256: sha, comments: [] };
			this.data.files.push(f);
		}
		return f;
	}

	private find(id: string): { file: StoredFile; c: StoredComment } | undefined {
		for (const file of this.data.files) {
			const c = file.comments.find(x => x.id === id);
			if (c) {
				return { file, c };
			}
		}
		return undefined;
	}

	add(path: string, sha: string, sel: LineSel, text: string, lines: string[]) {
		const c: StoredComment = {
			id: randomId(), line: sel.from, end: sel.to, time: Math.floor(Date.now() / 1000), text,
			lines: lines.slice(0, 3).map(l => l.slice(0, 200)),
		};
		this.fileOf(path, sha).comments.push(c);
		const snap = this.app.snapshot;
		if (snap?.id) {
			this.data.manifest = snap.id;
		}
		this.save();
		this.changed();
	}

	edit(id: string, text: string) {
		const f = this.find(id);
		if (f) {
			f.c.text = text;
			this.save();
			this.changed();
		}
	}

	remove(id: string) {
		const f = this.find(id);
		if (f) {
			f.file.comments = f.file.comments.filter(c => c.id !== id);
			this.data.files = this.data.files.filter(x => x.comments.length > 0);
			this.save();
			this.changed();
		}
	}

	/** Removes the drafts that went into a link; drafts on older versions of a file stay. */
	private clearShared() {
		const { left } = newestVersions(this.data.files);
		if (left.length === 0) {
			return this.clear();
		}
		this.data.files = left;
		this.save();
		this.changed();
	}

	clear() {
		this.data.files = [];
		this.data.manifest = undefined;
		this.save();
		this.changed();
	}

	/** The viewer's notes for a pane showing path at sha (drafts on other versions are listed in Share). */
	notesFor(path: string, sha: string): Note[] {
		const f = this.data.files.find(x => x.path === path && x.sha256 === sha);
		if (!f) {
			return [];
		}
		return [...f.comments].sort((a, b) => a.line - b.line).map(c => ({
			key: c.id, line: c.line, end: c.end, text: c.text, label: 'Your comment (draft)', time: c.time, editable: true,
		}));
	}

	refreshPane(p: EditorPane) {
		p.setNotes(p.sha ? this.notesFor(p.path, p.sha) : [], {
			edit: id => this.compose(id),
			remove: id => this.remove(id),
		});
	}

	// ---- the selection bar ------------------------------------------------------------------------

	/** Shows the bar in the active pane when it has a selection. */
	syncBar() {
		const p = this.app.activePane();
		const sel = p?.selection;
		if (!p || !sel) {
			this.bar.hidden = true;
			return;
		}
		if (this.bar.parentElement !== p.dom) {
			p.dom.append(this.bar);
		}
		const lines = sel.to > sel.from ? `Lines ${sel.from}–${sel.to}` : `Line ${sel.from}`;
		this.barText.replaceChildren(el('strong', {}, lines), el('span', { class: 'cs-selbar-hint' }, ' · tap or shift-click another line number to extend'));
		this.bar.hidden = false;
	}

	// ---- dialogs ----------------------------------------------------------------------------------

	private closeOverlay() {
		this.overlay?.remove();
		this.overlay = undefined;
		document.removeEventListener('keydown', this.onOverlayKey, true);
	}

	private onOverlayKey = (e: KeyboardEvent) => {
		if (e.key === 'Escape' && this.overlay) {
			e.preventDefault();
			e.stopPropagation();
			const back = this.returnFocus;
			this.closeOverlay();
			back?.focus();
		}
	};

	private returnFocus: HTMLElement | null = null;

	private openOverlay(dialog: HTMLElement, label: string) {
		this.closeOverlay();
		this.returnFocus = document.activeElement as HTMLElement | null;
		dialog.setAttribute('role', 'dialog');
		dialog.setAttribute('aria-modal', 'true');
		dialog.setAttribute('aria-label', label);
		const overlay = el('div', { class: 'cs-overlay' }, dialog);
		overlay.addEventListener('mousedown', e => {
			if (e.target === overlay) {
				this.closeOverlay();
			}
		});
		this.app.root.append(overlay);
		this.overlay = overlay;
		document.addEventListener('keydown', this.onOverlayKey, true);
	}

	/** A hint when the viewer pressed "Comment" with nothing selected. */
	hint() {
		this.app.flash('To comment, select lines: click or drag the line numbers (on a phone, long-press a line, then drag).');
	}

	/** The composer: a new comment on the active pane's selection, or editing draft `id`. */
	compose(id?: string) {
		const existing = id ? this.find(id) : undefined;
		const pane = this.app.activePane();
		let target: { path: string; sha: string; sel: LineSel; lines: string[] } | undefined;
		if (existing) {
			target = { path: existing.file.path, sha: existing.file.sha256, sel: { from: existing.c.line, to: existing.c.end }, lines: existing.c.lines };
		} else if (pane && pane.selection && pane.canComment) {
			const sel = pane.selection;
			target = { path: pane.path, sha: pane.sha, sel, lines: pane.lineTexts(sel.from, sel.to, 3) };
		}
		if (!target) {
			this.hint();
			return;
		}
		if (this.app.live && this.app.follower.following) {
			this.app.setFollowing(false); // writing: the streamer's cursor must not switch the tab away
		}
		const t = target;
		const lines = t.sel.to > t.sel.from ? `lines ${t.sel.from}–${t.sel.to}` : `line ${t.sel.from}`;
		const ta = el('textarea', {
			class: 'cs-input cs-textarea', rows: '5', maxlength: String(MAX_TEXT_CHARS), placeholder: 'Your comment (plain text)',
			'aria-label': 'Comment', spellcheck: 'true',
		});
		ta.value = existing ? existing.c.text : '';
		const count = el('span', { class: 'cs-count' });
		const save = el('button', { class: 'cs-btn cs-primary', type: 'button' }, existing ? 'Save' : 'Save comment');
		const cancel = el('button', { class: 'cs-btn', type: 'button' }, 'Cancel');
		const update = () => {
			count.textContent = `${ta.value.length} / ${MAX_TEXT_CHARS}`;
			save.disabled = cleanText(ta.value) === '';
		};
		ta.addEventListener('input', update);
		update();
		const done = () => {
			const text = cleanText(ta.value, LIMITS.text);
			if (!text) {
				return;
			}
			if (existing) {
				this.edit(existing.c.id, text);
			} else {
				this.add(t.path, t.sha, t.sel, text, t.lines);
				this.app.activePane()?.select(null);
			}
			this.closeOverlay();
		};
		save.addEventListener('click', done);
		cancel.addEventListener('click', () => this.closeOverlay());
		ta.addEventListener('keydown', e => {
			if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
				e.preventDefault();
				done();
			}
		});
		const excerpt = t.lines.length ? el('pre', { class: 'cs-excerpt' }, t.lines.join('\n') + (t.sel.to - t.sel.from + 1 > t.lines.length ? '\n…' : '')) : null;
		const dialog = el('div', { class: 'cs-dialog cs-compose' },
			el('h2', { class: 'cs-dialog-title' }, existing ? 'Edit your comment' : 'Comment'),
			el('div', { class: 'cs-dialog-sub' }, `${t.path}, ${lines}`),
			excerpt,
			ta,
			el('div', { class: 'cs-dialog-row' }, count, el('span', { class: 'cs-grow' }), cancel, save),
			el('p', { class: 'cs-fine' }, 'Plain text. Your comments stay in this browser until you share them as one link; nothing is sent to the server.'));
		this.openOverlay(dialog, existing ? 'Edit your comment' : 'Comment');
		ta.focus();
	}

	/** The share dialog: all drafts, the name, the link and its length. */
	share() {
		if (this.count === 0) {
			this.hint();
			return;
		}
		const st = storage();
		const nameIn = el('input', { class: 'cs-input', type: 'text', maxlength: String(MAX_NAME_CHARS), autocomplete: 'nickname', placeholder: 'e.g. your chat name', 'aria-label': 'Your name (optional)' });
		try {
			nameIn.value = st?.getItem(NAME_KEY) || '';
		} catch { }
		const list = el('div', { class: 'cs-share-list' });
		const budget = el('div', { class: 'cs-budget', role: 'status', 'aria-live': 'polite' });
		const out = el('textarea', { class: 'cs-input cs-link-out', readonly: true, rows: '3', 'aria-label': 'Comment link', spellcheck: 'false' });
		const copyBtn = el('button', { class: 'cs-btn cs-primary', type: 'button' }, 'Copy link');
		const shareBtn = el('button', { class: 'cs-btn', type: 'button', hidden: this.discord || typeof navigator.share !== 'function' }, 'Share…'); // the Activity's frame has no web-share permission
		const preview = el('a', { class: 'cs-btn cs-link-btn', target: '_blank', rel: 'noopener noreferrer' }, 'Preview');
		const discard = el('button', { class: 'cs-btn cs-danger', type: 'button' }, 'Discard all');
		const close = el('button', { class: 'cs-btn', type: 'button' }, 'Close');
		const after = el('p', { class: 'cs-fine', role: 'status' });
		let fitted: Fitted | undefined;
		let seq = 0;
		const src = this.linkSource();
		const render = async () => {
			const my = ++seq;
			list.replaceChildren(...this.data.files.map(f => el('div', { class: 'cs-share-file' },
				el('div', { class: 'cs-share-path' }, f.path),
				...[...f.comments].sort((a, b) => a.line - b.line).map(c => {
					const go = el('button', { class: 'cs-btn cs-share-go', type: 'button', title: 'Show this comment' },
						el('span', { class: 'cs-share-lines' }, c.end > c.line ? `${c.line}–${c.end}` : `${c.line}`),
						el('span', { class: 'cs-share-text', dir: 'auto' }, c.text));
					const del = el('button', { class: 'cs-btn cs-icon-btn', type: 'button', 'aria-label': `Delete the comment on line ${c.line}`, title: 'Delete' }, icon('close'));
					go.addEventListener('click', () => {
						this.closeOverlay();
						this.app.showLine(f.path, c.line);
					});
					del.addEventListener('click', () => {
						this.remove(c.id);
						if (this.count === 0) {
							this.closeOverlay();
						} else {
							void render();
						}
					});
					return el('div', { class: 'cs-share-item' }, go, del);
				}))));
			if (!this.base || !src) {
				budget.textContent = 'Links cannot be made here.';
				copyBtn.disabled = true;
				return;
			}
			if (!canCompress()) {
				budget.textContent = 'This browser cannot make comment links (it needs CompressionStream: Safari 16.4, Chrome 103, Firefox 113 or newer).';
				copyBtn.disabled = true;
				return;
			}
			const f = await fitLink(this.base, src, this.data.title, nameIn.value, this.data.files);
			if (my !== seq) {
				return;
			}
			fitted = f;
			out.value = f.fits ? f.link : '';
			preview.hidden = !f.fits;
			if (f.fits) {
				preview.setAttribute('href', f.link);
			}
			copyBtn.disabled = !f.fits;
			shareBtn.disabled = !f.fits;
			const left = LINK_BUDGET - f.length;
			const parts: (string | Node)[] = [];
			if (f.fits) {
				parts.push(el('strong', {}, `${f.length.toLocaleString('en-US')} / ${LINK_BUDGET.toLocaleString('en-US')} characters`), ` · ${left.toLocaleString('en-US')} left (fits in a Discord message)`);
				if (f.excerpts === 'short') {
					parts.push(el('br'), 'The code excerpts saved with each comment were shortened to one line to fit.');
				} else if (f.excerpts === 'none') {
					parts.push(el('br'), 'The code excerpts were left out to fit: if the code is deleted later, only your comments and line numbers remain.');
				}
			} else {
				parts.push(el('strong', {}, `Too long: ${f.length.toLocaleString('en-US')} characters, ${(-left).toLocaleString('en-US')} over the ${LINK_BUDGET.toLocaleString('en-US')} that fit in a Discord message`),
					el('br'), 'The code excerpts are already left out. Delete some comments or make them shorter.');
			}
			const { left: older } = newestVersions(this.data.files);
			if (older.length) {
				const n = older.reduce((k, x) => k + x.comments.length, 0);
				parts.push(el('br'), `${n} comment${n === 1 ? ' is' : 's are'} on an older version of ${older.map(x => x.path).join(', ')} (it changed after you wrote ${n === 1 ? 'it' : 'them'}) and ${n === 1 ? 'is' : 'are'} not in this link; ${n === 1 ? 'it stays' : 'they stay'} here as drafts.`);
			}
			budget.replaceChildren(...parts);
			budget.dataset.older = String(older.length);
			budget.classList.toggle('cs-over', !f.fits);
			budget.dataset.length = String(f.length);
			budget.dataset.fits = String(f.fits);
			budget.dataset.excerpts = f.excerpts;
		};
		let t: ReturnType<typeof setTimeout> | undefined;
		nameIn.addEventListener('input', () => {
			try {
				const v = cleanLine(nameIn.value, LIMITS.author);
				if (v) {
					st?.setItem(NAME_KEY, v);
				} else {
					st?.removeItem(NAME_KEY);
				}
			} catch { }
			clearTimeout(t);
			t = setTimeout(() => void render(), 120);
		});
		const finish = (how: string) => {
			this.clearShared();
			const kept = this.count;
			after.textContent = `${how} The shared drafts are cleared from this browser: the link is now the only copy of those comments.` +
				(kept ? ` ${kept} comment${kept === 1 ? '' : 's'} on an older version of a file stay${kept === 1 ? 's' : ''} here as drafts.` : '');
			list.replaceChildren();
			discard.hidden = true;
		};
		copyBtn.addEventListener('click', async () => {
			if (!fitted?.fits) {
				return;
			}
			let ok = false;
			try {
				await navigator.clipboard.writeText(fitted.link);
				ok = true;
			} catch {
				out.focus();
				out.select();
				try {
					ok = document.execCommand('copy');
				} catch { }
			}
			if (ok) {
				finish('Copied.');
			} else {
				after.textContent = 'Copying is blocked here: select the link above and copy it yourself.';
				out.focus();
				out.select();
			}
		});
		shareBtn.addEventListener('click', async () => {
			if (!fitted?.fits) {
				return;
			}
			try {
				await navigator.share({ title: `Comments on ${this.data.title || 'code'}`, url: fitted.link });
				finish('Shared.');
			} catch { /* cancelled */ }
		});
		let armed = false;
		discard.addEventListener('click', () => {
			if (!armed) {
				armed = true;
				discard.textContent = `Discard ${this.count} comment${this.count === 1 ? '' : 's'}?`;
				return;
			}
			this.clear();
			this.closeOverlay();
		});
		close.addEventListener('click', () => this.closeOverlay());
		const n = this.count;
		const files = this.data.files.length;
		const dialog = el('div', { class: 'cs-dialog cs-share' },
			el('h2', { class: 'cs-dialog-title' }, 'Share your comments'),
			el('p', { class: 'cs-dialog-sub' }, `${n} comment${n === 1 ? '' : 's'} in ${files} file${files === 1 ? '' : 's'}. The link holds everything: the server never sees or stores your comments.`),
			el('label', { class: 'cs-label' }, 'Your name (optional; shown as "not verified")', nameIn),
			list,
			budget,
			out,
			el('div', { class: 'cs-dialog-row cs-wrap-row' }, copyBtn, shareBtn, preview, el('span', { class: 'cs-grow' }), discard, close),
			after,
			this.discord ? el('p', { class: 'cs-fine' }, 'Discord sessions are not public: people who open this link see your comments with the code excerpts saved in it.') : null);
		this.openOverlay(dialog, 'Share your comments');
		void render();
		copyBtn.focus();
	}

	/** The source written into links. */
	private linkSource(): CommentSource | undefined {
		const s = this.source;
		if (!s) {
			return undefined;
		}
		if (s.kind === 'live') {
			const m = this.data.manifest || this.app.snapshot?.id || '';
			return /^[0-9a-f]{64}$/.test(m) ? { kind: 'live', id: s.id, manifest: m } : undefined;
		}
		return s;
	}
}
