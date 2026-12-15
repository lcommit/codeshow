// Showing a comment link (…#c=<payload>, D212): the commented files with every comment in place,
// each file fetched by its sha256 and verified; if the code is gone, changed or does not verify,
// the excerpts saved in the link are shown instead. The payload never leaves the page: only the
// snapshot / session / blob it names are requested, like any viewer link would.

import { EditorPane } from './editor.ts';
import { allComments, decodePayload, type CommentFile, type CommentSet, CommentLinkError } from './comments.ts';
import { HEX64, HttpError, IntegrityError, Snapshot, type Fetcher } from './verify.ts';
import { el, icon, revealIn } from './dom.ts';
import { formatTime, noteBody, type Note } from './notes.ts';
import { showMessage } from './boot.ts';

export interface CommentPageOptions {
	root: HTMLElement;
	payload: string;
	data: URL; // where snapshots/ and live/ are
	fetcher: Fetcher;
	viewerBase: string;
	desktop: boolean;
}

export type FileStatus =
	| { kind: 'verified'; bytes: Uint8Array; manifest: string; title: string }
	| { kind: 'changed' | 'gone' | 'tampered' | 'unavailable' | 'takendown' | 'discord'; detail?: string };

export const STATUS_TEXT: Record<Exclude<FileStatus['kind'], 'verified'>, string> = {
	changed: 'This file has changed since the comments were written, and the version they were written on is no longer available.',
	gone: 'The code is no longer available (the session ended or was deleted).',
	tampered: 'Warning: the server sent content for this file that does not match the hash in the link, so it is not shown.',
	unavailable: 'The code could not be loaded right now.',
	takendown: 'This code was taken down by the server operator.',
	discord: 'This was written in a Discord Activity: its code is only visible inside Discord.',
};

/**
 * Finds the commented content of each file: a verified manifest (its hash checked) must list the
 * path with the link's sha256, and the blob must hash to it. Candidates: the snapshot in the link;
 * for a live session the manifest in the link, then the session's current manifest (or its frozen
 * snapshot once it ended).
 */
export class Resolver {
	private snaps = new Map<string, Promise<Snapshot | number>>();
	private liveState: Promise<{ manifest?: string; final?: string } | number> | undefined;
	private set: CommentSet;
	private data: URL;
	private fetcher: Fetcher;

	constructor(set: CommentSet, data: URL, fetcher: Fetcher) {
		this.set = set;
		this.data = data;
		this.fetcher = fetcher;
	}

	private snapshot(id: string): Promise<Snapshot | number> {
		let p = this.snaps.get(id);
		if (!p) {
			p = Snapshot.load(id, new URL('snapshots/', this.data).href, this.fetcher).catch(err => {
				if (err instanceof IntegrityError) {
					return -1;
				}
				return err instanceof HttpError ? err.status : 0;
			});
			this.snaps.set(id, p);
		}
		return p;
	}

	private live(id: string): Promise<{ manifest?: string; final?: string } | number> {
		this.liveState ||= (async () => {
			try {
				const r = await this.fetcher(new URL(`live/${id}/live.json`, this.data).href, { credentials: 'omit', cache: 'no-store' });
				if (!r.ok) {
					return r.status;
				}
				const j = await r.json();
				return {
					manifest: typeof j?.manifest === 'string' && HEX64.test(j.manifest) ? j.manifest : undefined,
					final: typeof j?.final === 'string' && HEX64.test(j.final) ? j.final : undefined,
				};
			} catch {
				return 0;
			}
		})();
		return this.liveState;
	}

	async resolve(file: CommentFile): Promise<FileStatus> {
		const src = this.set.source;
		if (src.kind === 'discord') {
			return { kind: 'discord' };
		}
		const candidates = [src.kind === 'snapshot' ? src.id : src.manifest];
		let changed = false;
		let tampered = false;
		let takenDown = false;
		let failed = false;
		const tryManifest = async (id: string): Promise<FileStatus | undefined> => {
			const snap = await this.snapshot(id);
			if (typeof snap === 'number') {
				takenDown ||= snap === 451;
				tampered ||= snap === -1;
				failed ||= snap === 0 || (snap >= 500 && snap !== 451) || snap === 429;
				return undefined;
			}
			const entry = snap.files.get(file.path);
			if (!entry) {
				return undefined;
			}
			if (entry.sha256 !== file.sha256) {
				changed = true;
				return undefined;
			}
			try {
				return { kind: 'verified', bytes: await snap.readBlob(file.sha256), manifest: id, title: snap.manifest.title };
			} catch (err) {
				if (err instanceof IntegrityError) {
					tampered = true;
				} else if (err instanceof HttpError) {
					takenDown ||= err.status === 451;
					failed ||= err.status === 0 || err.status >= 500 || err.status === 429;
				}
				return undefined;
			}
		};
		for (const id of candidates) {
			const r = await tryManifest(id);
			if (r) {
				return r;
			}
		}
		if (src.kind === 'live' && !tampered) {
			const st = await this.live(src.id);
			if (typeof st === 'number') {
				takenDown ||= st === 451;
				failed ||= st === 0 || st >= 500 || st === 429;
			} else {
				for (const id of [st.final, st.manifest]) {
					if (id && !candidates.includes(id)) {
						candidates.push(id);
						const r = await tryManifest(id);
						if (r) {
							return r;
						}
					}
				}
			}
		}
		if (tampered) {
			return { kind: 'tampered' };
		}
		if (takenDown) {
			return { kind: 'takendown' };
		}
		if (changed) {
			return { kind: 'changed' };
		}
		return { kind: failed ? 'unavailable' : 'gone' };
	}
}

function bannerFor(set: CommentSet): HTMLElement {
	const who = set.author
		? [el('bdi', { class: 'cs-cauthor' }, set.author), ' (name not verified)']
		: ['a viewer who gave no name'];
	return el('div', { class: 'cs-cbanner', role: 'note' }, icon('comment'), el('span', {}, 'Comments by ', ...who, ' · written by a viewer'));
}

function sourceLine(set: CommentSet): HTMLElement {
	const s = set.source;
	const title = set.title ? el('span', {}, '(named ', el('bdi', {}, `“${set.title}”`), ' in the link)') : null;
	if (s.kind === 'snapshot') {
		return el('div', { class: 'cs-csource' }, 'On the snapshot ', title, title ? ' ' : '', '· ', el('a', { href: `#s=${s.id}`, class: 'cs-link' }, 'Open the snapshot'));
	}
	if (s.kind === 'live') {
		return el('div', { class: 'cs-csource' }, 'On the live session ', title, title ? ' ' : '', '· ', el('a', { href: `#live=${s.id}`, class: 'cs-link' }, 'Open the session'));
	}
	return el('div', { class: 'cs-csource' }, 'From a Discord Activity session ', title);
}

/** The excerpt saved with a comment, with its line numbers. */
function excerptBlock(line: number, excerpt: string): HTMLElement {
	if (!excerpt) {
		return el('div', { class: 'cs-cexcerpt-none' }, '(no code excerpt was saved in the link)');
	}
	const label = el('div', { class: 'cs-cexcerpt-label' }, 'Code excerpt from the link (not verified)');
	const rows = excerpt.split('\n').map((l, i) => el('div', { class: 'cs-cx-row' }, el('span', { class: 'cs-cx-num' }, String(line + i)), el('span', { class: 'cs-cx-code' }, l)));
	return el('div', {}, label, el('div', { class: 'cs-cexcerpt', dir: 'ltr' }, ...rows));
}

export async function showCommentLink(o: CommentPageOptions) {
	let set: CommentSet;
	try {
		set = await decodePayload(o.payload);
	} catch (err) {
		const msg = err instanceof CommentLinkError ? err.message : 'the comment link could not be read';
		showMessage(o.root, 'This comment link cannot be opened', [`${msg[0].toUpperCase()}${msg.slice(1)}.`, 'Nothing was loaded. Ask for the link again (it may have been cut off when it was pasted).'], true);
		o.root.dataset.comments = 'error';
		return;
	}
	const page = new CommentPage(o, set);
	page.mount();
}

class CommentPage {
	private o: CommentPageOptions;
	private set: CommentSet;
	private all: ReturnType<typeof allComments>;
	private resolver: Resolver;
	private statuses = new Map<string, Promise<FileStatus>>();
	private done = new Map<string, FileStatus>();
	private current = 0;
	private shownPath = '';
	private pane: EditorPane | undefined;
	private stage = el('main', { class: 'cs-cstage' });
	private status = el('div', { class: 'cs-cstatus', role: 'status' });
	private navText = el('span', { class: 'cs-cnav-text', 'aria-live': 'polite' });
	private prevBtn = el('button', { class: 'cs-btn', type: 'button', 'aria-label': 'Previous comment' }, '‹ Previous');
	private nextBtn = el('button', { class: 'cs-btn', type: 'button', 'aria-label': 'Next comment' }, 'Next ›');
	private chips = el('div', { class: 'cs-cfiles', role: 'tablist', 'aria-label': 'Commented files' });
	private seq = 0;

	constructor(o: CommentPageOptions, set: CommentSet) {
		this.o = o;
		this.set = set;
		for (const f of set.files) {
			f.comments.sort((a, b) => a.line - b.line || a.end - b.end || a.time - b.time);
		}
		this.all = allComments(set);
		this.resolver = new Resolver(set, o.data, o.fetcher);
	}

	mount() {
		const o = this.o;
		const n = this.all.length;
		document.title = `Comments${this.set.title ? ` on ${this.set.title}` : ''} — codeshow`;
		const title = el('h1', { class: 'cs-title', dir: 'auto' }, this.set.title || 'Comments');
		title.title = this.set.title;
		const header = el('header', { class: 'cs-header' },
			el('div', { class: 'cs-title-block' }, title, el('span', { class: 'cs-badges' }, el('span', { class: 'cs-badge cs-badge-comments' }, `${n} comment${n === 1 ? '' : 's'}`))));
		const nav = el('nav', { class: 'cs-cnav', 'aria-label': 'Comments' }, this.prevBtn, this.navText, this.nextBtn);
		o.root.replaceChildren(el('div', { class: `cs-cpage${o.desktop ? ' cs-cpage-desktop' : ''}` },
			header, bannerFor(this.set), sourceLine(this.set), nav, this.chips, this.status, this.stage));
		o.root.dataset.comments = 'shown';
		o.root.dataset.count = String(n);
		this.prevBtn.addEventListener('click', () => this.go(this.current - 1));
		this.nextBtn.addEventListener('click', () => this.go(this.current + 1));
		document.addEventListener('keydown', e => {
			const t = e.target as HTMLElement;
			if (e.metaKey || e.ctrlKey || e.altKey || t.closest('input, textarea, .cm-panels')) {
				return;
			}
			if (e.key === 'n' || e.key === 'j') {
				this.go(this.current + 1);
			} else if (e.key === 'p' || e.key === 'k') {
				this.go(this.current - 1);
			}
		});
		for (const f of this.set.files) {
			const p = this.resolver.resolve(f);
			this.statuses.set(f.path, p);
			void p.then(st => {
				this.done.set(f.path, st);
				this.renderChips();
			});
		}
		this.renderChips();
		this.go(0);
	}

	private renderChips() {
		const active = this.all[this.current]?.file.path;
		this.chips.replaceChildren(...this.set.files.map(f => {
			const st = this.done.get(f.path);
			const mark = !st ? '…' : st.kind === 'verified' ? '✓' : st.kind === 'tampered' ? '⚠' : '–';
			const b = el('button', {
				class: `cs-btn cs-cchip${f.path === active ? ' cs-active' : ''} cs-cchip-${st ? st.kind : 'loading'}`, type: 'button', role: 'tab',
				'aria-selected': String(f.path === active), title: f.path, 'data-path': f.path,
			}, el('span', { class: 'cs-cchip-mark', 'aria-hidden': 'true' }, mark), el('span', { class: 'cs-cchip-name' }, f.path), el('span', { class: 'cs-count-badge' }, String(f.comments.length)));
			b.addEventListener('click', () => this.go(this.all.findIndex(x => x.file === f)));
			return b;
		}));
	}

	private go(i: number) {
		const n = this.all.length;
		if (n === 0) {
			return;
		}
		this.current = (i + n) % n;
		const { file, comment } = this.all[this.current];
		this.navText.textContent = `Comment ${this.current + 1} of ${n} · ${file.path}, ${comment.end > comment.line ? `lines ${comment.line}–${comment.end}` : `line ${comment.line}`}`;
		this.prevBtn.disabled = this.nextBtn.disabled = n < 2;
		this.o.root.dataset.current = String(this.current + 1);
		this.renderChips();
		void this.showFile(file);
	}

	private notesOf(file: CommentFile): Note[] {
		const n = this.all.length;
		const who = this.set.author ? ` · ${this.set.author}` : '';
		return this.all.filter(x => x.file === file).map(x => ({
			key: String(x.index), line: x.comment.line, end: x.comment.end, text: x.comment.text, time: x.comment.time,
			label: `Comment ${x.index + 1} of ${n}${who}`, active: x.index === this.current,
		}));
	}

	private async showFile(file: CommentFile) {
		const my = ++this.seq;
		const cur = this.all[this.current];
		if (this.shownPath === file.path) {
			this.focusCurrent(file);
			return;
		}
		this.status.className = 'cs-cstatus';
		this.status.textContent = `Loading ${file.path}…`;
		this.o.root.dataset.status = 'loading';
		const st = await this.statuses.get(file.path)!;
		if (my !== this.seq) {
			return;
		}
		this.shownPath = file.path;
		this.pane?.destroy();
		this.pane = undefined;
		this.o.root.dataset.status = st.kind;
		this.o.root.dataset.file = file.path;
		if (st.kind === 'verified') {
			this.status.className = 'cs-cstatus cs-cstatus-ok';
			// "Verified" proves the code is the one in the link, stored on this server; anyone who can
			// share code here can make such a link. So the title shown is the snapshot's own (from its
			// verified manifest), never the one the link's author wrote.
			this.status.replaceChildren(el('strong', {}, '✓ Verified'),
				': this is exactly the code the comments were written on (', file.path, ', sha256 ', `${file.sha256.slice(0, 12)}… matches the link), from the shared code `,
				st.title ? el('bdi', {}, `“${st.title}”`) : 'with no title', ` (snapshot ${st.manifest.slice(0, 12)}…) on this server.`);
			if (st.title !== this.set.title) {
				this.status.append(' ', el('span', { class: 'cs-cstatus-note' }, 'The link names it ', this.set.title ? el('bdi', {}, `“${this.set.title}”`) : 'nothing', ': that name was written by the viewer.'));
			}
			const pane = new EditorPane(!this.o.desktop);
			pane.selectable = false;
			this.pane = pane;
			pane.onShown = () => {
				pane.setNotes(this.notesOf(file), { select: key => this.go(Number(key)) });
			};
			this.stage.replaceChildren(pane.dom);
			const fake = {
				files: new Map([[file.path, { path: file.path, sha256: file.sha256, size: st.bytes.byteLength }]]),
				readBlob: async () => st.bytes,
			} as unknown as Snapshot;
			await pane.show(file.path, fake);
			if (my === this.seq) {
				pane.scrollToLine(cur.comment.line);
			}
			return;
		}
		this.status.className = `cs-cstatus ${st.kind === 'tampered' ? 'cs-cstatus-error' : 'cs-cstatus-warn'}`;
		this.status.replaceChildren(el('strong', {}, STATUS_TEXT[st.kind]), ' Showing the code excerpts saved in the link: they were written into it by the viewer and could not be checked.');
		const list = el('div', { class: 'cs-clist' });
		for (const x of this.all.filter(y => y.file === file)) {
			const c = x.comment;
			const lines = c.end > c.line ? `Lines ${c.line}–${c.end}` : `Line ${c.line}`;
			const card = el('article', { class: `cs-note cs-ccard${x.index === this.current ? ' cs-note-active' : ''}`, 'data-note': String(x.index) },
				el('div', { class: 'cs-note-head' },
					el('span', { class: 'cs-note-label' }, `Comment ${x.index + 1} of ${this.all.length}`),
					el('span', { class: 'cs-note-lines' }, lines),
					c.time ? el('time', { class: 'cs-note-time' }, formatTime(c.time)) : null),
				excerptBlock(c.line, c.excerpt),
				noteBody(c.text));
			card.addEventListener('click', () => this.go(x.index));
			list.append(card);
		}
		this.stage.replaceChildren(list);
		this.focusCurrent(file);
	}

	private focusCurrent(file: CommentFile) {
		const cur = this.all[this.current];
		if (this.pane) {
			this.pane.setNotes(this.notesOf(file), { select: key => this.go(Number(key)) });
			this.pane.scrollToLine(cur.comment.line);
			return;
		}
		for (const c of this.stage.querySelectorAll<HTMLElement>('.cs-ccard')) {
			c.classList.toggle('cs-note-active', c.dataset.note === String(cur.index));
		}
		const card = this.stage.querySelector<HTMLElement>(`.cs-ccard[data-note="${cur.index}"]`);
		revealIn(this.stage, card);
	}
}
