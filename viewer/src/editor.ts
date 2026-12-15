// One read-only CodeMirror view per open tab.

import { Compartment, EditorSelection, EditorState, RangeSetBuilder, StateEffect, StateField, type Extension } from '@codemirror/state';
import { Decoration, EditorView, RectangleMarker, keymap, layer, lineNumbers, type DecorationSet } from '@codemirror/view';
import { syntaxHighlighting } from '@codemirror/language';
import { classHighlighter, tagHighlighter, tags as t } from '@lezer/highlight';
import { openSearchPanel, search, searchKeymap, closeSearchPanel, searchPanelOpen } from '@codemirror/search';
import { loadLanguage } from './langs.ts';
import { IntegrityError, type Snapshot } from './verify.ts';
import { el } from './dom.ts';
import { diffRange } from './diff.ts';
import { byteColToIndex, formatSize, looksBinary } from './text.ts';
import { bufferText, type LiveBuffer, type LiveEdit } from './live.ts';
import { notesField, setLineSel, setNotes, type LineSel, type Note, type NoteActions } from './notes.ts';

export interface Mark {
	line: number; // 1-based
	top: number;
	bottom: number;
}

// classHighlighter's tok-* classes, plus function names and control keywords (coloured by CSS).
const extraHighlighter = tagHighlighter([
	{ tag: [t.function(t.variableName), t.function(t.propertyName), t.function(t.definition(t.variableName))], class: 'tok-function' },
	{ tag: t.controlKeyword, class: 'tok-control' },
	{ tag: [t.constant(t.variableName), t.standard(t.variableName)], class: 'tok-constant' },
]);

const setMark = StateEffect.define<Mark | null>();

const markField = StateField.define<DecorationSet>({
	create: () => Decoration.none,
	update(deco, tr) {
		deco = deco.map(tr.changes);
		for (const e of tr.effects) {
			if (e.is(setMark)) {
				deco = e.value ? buildMark(tr.state, e.value) : Decoration.none;
			}
		}
		return deco;
	},
	provide: f => EditorView.decorations.from(f),
});

/** The streamer's caret and selection (live cursor), in document positions. */
export interface Caret {
	head: number; // the caret
	sel: { from: number; to: number }[]; // selected ranges (none: no selection)
}

const setCaret = StateEffect.define<Caret | null>();

const caretField = StateField.define<Caret | null>({
	create: () => null,
	update(c, tr) {
		for (const e of tr.effects) {
			if (e.is(setCaret)) {
				return e.value;
			}
		}
		if (c && tr.docChanged) {
			return {
				head: tr.changes.mapPos(c.head, 1),
				sel: c.sel.map(r => ({ from: tr.changes.mapPos(r.from, 1), to: tr.changes.mapPos(r.to, -1) })),
			};
		}
		return c;
	},
});

const selMark = Decoration.mark({ class: 'cs-sel' });
const selField = EditorView.decorations.compute([caretField], state => {
	const c = state.field(caretField);
	if (!c || c.sel.length === 0) {
		return Decoration.none;
	}
	const len = state.doc.length;
	const ranges = c.sel
		.map(r => ({ from: Math.max(0, Math.min(len, r.from)), to: Math.max(0, Math.min(len, r.to)) }))
		.filter(r => r.to > r.from)
		.sort((a, b) => a.from - b.from)
		.map(r => selMark.range(r.from, r.to));
	return Decoration.set(ranges, true);
});

/**
 * The caret is drawn in a layer: the same element is moved (not redrawn) as the streamer types, so
 * a CSS transition makes it glide instead of jump.
 */
const caretLayer = layer({
	above: true,
	class: 'cs-caret-layer',
	update: (u: any) => u.docChanged || u.viewportChanged || u.geometryChanged ||
		u.transactions.some((tr: any) => tr.effects.some((e: any) => e.is(setCaret))),
	markers(view) {
		const c = view.state.field(caretField);
		if (!c) {
			return [];
		}
		const pos = Math.max(0, Math.min(view.state.doc.length, c.head));
		return RectangleMarker.forRange(view, 'cs-caret', EditorSelection.cursor(pos));
	},
});

const rangeLine = Decoration.line({ class: 'cs-range' });
const rangeTop = Decoration.line({ class: 'cs-range cs-range-top' });
const cursorLine = Decoration.line({ class: 'cs-range cs-cursor', attributes: { title: "The streamer's cursor" } });

function buildMark(state: EditorState, m: Mark): DecorationSet {
	const n = state.doc.lines;
	const clamp = (x: number) => Math.max(1, Math.min(n, x));
	const b = new RangeSetBuilder<Decoration>();
	const top = clamp(m.top);
	const bottom = clamp(Math.max(m.top, m.bottom));
	const line = clamp(m.line);
	for (let i = top; i <= bottom; i++) {
		b.add(state.doc.line(i).from, state.doc.line(i).from, i === line ? cursorLine : i === top ? rangeTop : rangeLine);
	}
	if (line < top || line > bottom) {
		// cursor outside the reported range (should not happen): mark it alone
		return Decoration.set([cursorLine.range(state.doc.line(line).from)]);
	}
	return b.finish();
}

const decoder = new TextDecoder('utf-8');

export class EditorPane {
	readonly dom: HTMLElement;
	path = '';
	sha = '';
	view: EditorView | undefined;
	private host: HTMLElement;
	private notice: HTMLElement;
	private lang = new Compartment();
	private wrap = new Compartment();
	private wrapOn: boolean;
	private loadSeq = 0;
	private mark: Mark | null = null;
	private pendingReveal: Mark | null = null;
	/** The verified saved text shown (the blob), kept to go back to when live typing ends. */
	private savedText: string | undefined;
	/** The streamer's unsaved buffer for this file (live typing), shown instead of the saved text. */
	private liveBuf: LiveBuffer | undefined;
	private caret: { line: number; col: number; sel?: { line: number; col: number; end_line: number; end_col: number; mode?: string } } | null = null;
	private unsavedNote: HTMLElement;
	/** The viewer scrolled this pane themselves (wheel, touch, keys): follow mode pauses. */
	onUserScroll: (() => void) | undefined;
	/** Comments shown in this pane (D211) and the viewer's line selection for a new one. */
	private notes: Note[] = [];
	private noteActions: NoteActions = {};
	private lineSel: LineSel | null = null;
	private anchor = 0;
	/** The viewer selected lines (null: cleared). */
	onLineSel: ((sel: LineSel | null) => void) | undefined;
	/** A file was shown (verified) or went back to its saved text: comments can be placed again. */
	onShown: (() => void) | undefined;
	/** Whether line selection for comments is on (off in the comment link page). */
	selectable = true;
	private lastTouch = 0;
	private press: { timer: ReturnType<typeof setTimeout> | undefined; x: number; y: number; active: boolean } | undefined;

	constructor(wrap: boolean) {
		this.wrapOn = wrap;
		this.notice = el('div', { class: 'cs-notice', role: 'status' });
		this.host = el('div', { class: 'cs-cm' });
		this.unsavedNote = el('div', { class: 'cs-unsaved-note', role: 'status', hidden: true },
			'Unsaved changes, live as the streamer types (not verified until saved)');
		this.dom = el('div', { class: 'cs-pane' }, this.notice, this.unsavedNote, this.host);
		const user = () => this.onUserScroll?.();
		this.host.addEventListener('wheel', user, { passive: true });
		this.host.addEventListener('touchmove', user, { passive: true });
		this.host.addEventListener('keydown', e => {
			if (['PageUp', 'PageDown', 'ArrowUp', 'ArrowDown', 'Home', 'End', ' '].includes(e.key)) {
				user();
			}
		});
		// Phones: a long press on a line selects it; keep the finger down and drag to extend.
		this.host.addEventListener('touchstart', e => this.touchStart(e), { passive: true });
		this.host.addEventListener('touchmove', e => this.touchMove(e), { passive: false });
		this.host.addEventListener('touchend', () => this.touchEnd());
		this.host.addEventListener('touchcancel', () => this.touchEnd(true));
		this.host.addEventListener('contextmenu', e => {
			if (this.press?.active) {
				e.preventDefault();
			}
		});
	}

	// ---- line selection (comments) -----------------------------------------------------------------

	/** Can the viewer comment here? Only on verified, saved text. */
	get canComment(): boolean {
		return !!this.view && !!this.sha && !this.liveBuf && this.selectable;
	}

	get selection(): LineSel | null {
		return this.lineSel;
	}

	/** Sets (or clears) the selected lines and tells the app. */
	select(sel: LineSel | null, notify = true) {
		if (sel && !this.canComment) {
			sel = null;
		}
		const n = this.view?.state.doc.lines || 1;
		if (sel) {
			const a = Math.max(1, Math.min(n, Math.min(sel.from, sel.to)));
			const b = Math.max(1, Math.min(n, Math.max(sel.from, sel.to)));
			sel = { from: a, to: b };
		}
		const same = sel === this.lineSel || (!!sel && !!this.lineSel && sel.from === this.lineSel.from && sel.to === this.lineSel.to);
		this.lineSel = sel;
		this.applyNotes();
		if (notify && !same) {
			this.onLineSel?.(sel);
		}
	}

	private lineAtY(clientY: number): number {
		const v = this.view!;
		const block = v.lineBlockAtHeight(clientY - v.documentTop);
		return v.state.doc.lineAt(Math.max(0, Math.min(v.state.doc.length, block.from))).number;
	}

	/** Mouse: press on a line number selects it, drag to extend, shift-click extends. */
	private gutterMouseDown(line: number, e: MouseEvent): boolean {
		if (!this.canComment || e.button !== 0 || Date.now() - this.lastTouch < 1000) {
			return false;
		}
		e.preventDefault();
		if (e.shiftKey && this.lineSel) {
			this.select({ from: this.anchor || this.lineSel.from, to: line });
		} else {
			this.anchor = line;
			this.select({ from: line, to: line });
		}
		const move = (ev: MouseEvent) => this.select({ from: this.anchor, to: this.lineAtY(ev.clientY) });
		const up = () => {
			window.removeEventListener('mousemove', move);
			window.removeEventListener('mouseup', up);
		};
		window.addEventListener('mousemove', move);
		window.addEventListener('mouseup', up);
		return true;
	}

	/** Touch: a tap on a line number selects that line, or extends the selection to it. */
	private gutterTap(line: number): boolean {
		if (!this.canComment || Date.now() - this.lastTouch > 1000) {
			return false;
		}
		const s = this.lineSel;
		if (s && (line < s.from || line > s.to)) {
			this.select({ from: Math.min(s.from, line), to: Math.max(s.to, line) });
		} else {
			this.anchor = line;
			this.select({ from: line, to: line });
		}
		return true;
	}

	private touchStart(e: TouchEvent) {
		this.lastTouch = Date.now();
		this.touchEnd(true);
		if (e.touches.length !== 1 || !this.canComment || (e.target as HTMLElement).closest?.('.cs-notes, .cm-panels')) {
			return;
		}
		const t = e.touches[0];
		const press = { timer: undefined as ReturnType<typeof setTimeout> | undefined, x: t.clientX, y: t.clientY, active: false };
		press.timer = setTimeout(() => {
			press.active = true;
			this.host.classList.add('cs-pressing');
			window.getSelection()?.removeAllRanges();
			const line = this.lineAtY(press.y);
			this.anchor = line;
			this.select({ from: line, to: line });
			navigator.vibrate?.(10);
		}, 450);
		this.press = press;
	}

	private touchMove(e: TouchEvent) {
		const p = this.press;
		if (!p) {
			return;
		}
		const t = e.touches[0];
		if (!p.active) {
			if (Math.hypot(t.clientX - p.x, t.clientY - p.y) > 10) {
				this.touchEnd(true); // a scroll, not a press
			}
			return;
		}
		e.preventDefault(); // dragging extends the selection instead of scrolling
		this.select({ from: this.anchor, to: this.lineAtY(t.clientY) });
	}

	private touchEnd(cancel = false) {
		const p = this.press;
		if (!p) {
			return;
		}
		clearTimeout(p.timer);
		this.press = undefined;
		this.host.classList.remove('cs-pressing');
		if (p.active && !cancel) {
			window.getSelection()?.removeAllRanges();
		}
	}

	/** The text of lines from..to (1-based), at most `max` lines. */
	lineTexts(from: number, to: number, max = 3): string[] {
		const v = this.view;
		if (!v) {
			return [];
		}
		const out: string[] = [];
		for (let i = from; i <= Math.min(to, v.state.doc.lines) && out.length < max; i++) {
			out.push(v.state.doc.line(i).text);
		}
		return out;
	}

	get lineCount(): number {
		return this.view?.state.doc.lines || 0;
	}

	/** Comments to show (none while the streamer's unsaved text is on screen: lines may differ). */
	setNotes(notes: Note[], actions: NoteActions) {
		this.notes = notes;
		this.noteActions = actions;
		this.applyNotes();
	}

	private applyNotes() {
		const v = this.view;
		if (!v) {
			return;
		}
		const off = !!this.liveBuf;
		v.dispatch({ effects: [setNotes.of({ notes: off ? [] : this.notes, actions: this.noteActions }), setLineSel.of(off ? null : this.lineSel)] });
	}

	/** Scrolls so that `line` is in the middle (a comment link's "next comment"). */
	scrollToLine(line: number) {
		const v = this.view;
		if (!v) {
			return;
		}
		const l = v.state.doc.line(Math.max(1, Math.min(v.state.doc.lines, line)));
		v.dispatch({ effects: EditorView.scrollIntoView(l.from, { y: 'center' }) });
	}

	private say(text: string, kind: '' | 'error' | 'info' = '') {
		this.notice.textContent = text;
		this.notice.className = `cs-notice ${kind}`;
		this.notice.hidden = !text;
	}

	/**
	 * Shows `path` from `snap`. Nothing is rendered until the blob's sha256 matched the verified
	 * manifest; a mismatch shows an error instead of the file.
	 */
	async show(path: string, snap: Snapshot): Promise<void> {
		const f = snap.files.get(path);
		const seq = ++this.loadSeq;
		if (!f) {
			if (this.path === path && this.view) {
				this.say('The streamer deleted or stopped sharing this file. This is its last shared version.', 'info');
			} else {
				this.reset(path);
				this.say('This file is not part of the shared files.', 'info');
			}
			return;
		}
		if (this.path === path && this.sha === f.sha256 && this.view) {
			this.say('');
			return;
		}
		if (this.path !== path) {
			this.liveBuf = undefined;
			this.caret = null;
		}
		if (this.path !== path) {
			this.reset(path);
			this.say('Loading…');
		}
		let text: string;
		let langExt: Extension;
		try {
			const [bytes, ext] = await Promise.all([snap.readBlob(f.sha256), loadLanguage(path)]);
			if (seq === this.loadSeq && looksBinary(bytes)) {
				// Verified, but not text: rendering it would only show noise (and can be slow).
				this.reset(path);
				this.sha = f.sha256;
				this.say(`This looks like a binary file (${formatSize(bytes.byteLength)}), so it is not shown.`, 'info');
				return;
			}
			text = decoder.decode(bytes);
			langExt = ext;
		} catch (err: any) {
			if (seq !== this.loadSeq) {
				return;
			}
			if (err instanceof IntegrityError) {
				// Never show unverified bytes: drop whatever this pane showed.
				this.reset(path);
				this.dom.classList.add('cs-integrity');
				this.say(`Verification failed: this file was not shown. ${err.message}`, 'error');
			} else {
				this.say(`Could not load ${path}: ${err && err.message || err}`, 'error');
			}
			return;
		}
		if (seq !== this.loadSeq) {
			return;
		}
		this.dom.classList.remove('cs-integrity');
		this.say('');
		this.sha = f.sha256;
		this.savedText = text;
		if (this.liveBuf) {
			text = bufferText(this.liveBuf); // the streamer's unsaved text stays on screen until it is dropped
		}
		if (this.view) {
			const change = diffRange(this.view.state.doc.toString(), text);
			if (change) {
				this.view.dispatch({ changes: change });
			}
		} else {
			this.view = new EditorView({
				parent: this.host,
				state: EditorState.create({ doc: text, extensions: this.extensions(langExt) }),
			});
		}
		this.applyMark();
		this.applyCaret();
		this.applyNotes();
		this.onShown?.();
		if (this.pendingReveal) {
			const r = this.pendingReveal;
			this.pendingReveal = null;
			this.reveal(r);
		}
	}

	private reset(path: string) {
		if (this.lineSel) {
			this.lineSel = null;
			this.onLineSel?.(null);
		}
		this.savedText = undefined;
		this.view?.destroy();
		this.view = undefined;
		this.path = path;
		this.dom.dataset.path = path;
		this.sha = '';
		this.pendingReveal = null;
	}

	private extensions(langExt: Extension): Extension[] {
		return [
			lineNumbers({
				domEventHandlers: {
					mousedown: (view, block, e) => this.gutterMouseDown(view.state.doc.lineAt(block.from).number, e as MouseEvent),
					click: (view, block) => this.gutterTap(view.state.doc.lineAt(block.from).number),
				},
			}),
			notesField,
			EditorState.readOnly.of(true),
			EditorView.editable.of(false),
			EditorView.contentAttributes.of({ tabindex: '0', 'aria-label': `${this.path} (read-only)` }),
			syntaxHighlighting(classHighlighter),
			syntaxHighlighting(extraHighlighter),
			search({ top: true }),
			keymap.of(searchKeymap),
			markField,
			caretField,
			selField,
			caretLayer,
			this.lang.of(langExt),
			this.wrap.of(this.wrapOn ? EditorView.lineWrapping : []),
		];
	}

	setWrap(on: boolean) {
		this.wrapOn = on;
		this.view?.dispatch({ effects: this.wrap.reconfigure(on ? EditorView.lineWrapping : []) });
	}

	toggleSearch() {
		if (!this.view) {
			return;
		}
		if (searchPanelOpen(this.view.state)) {
			closeSearchPanel(this.view);
		} else {
			openSearchPanel(this.view);
		}
	}

	/** Marks the streamer's visible range and cursor line (null clears). */
	setMark(m: Mark | null) {
		this.mark = m;
		this.applyMark();
	}

	private applyMark() {
		this.view?.dispatch({ effects: setMark.of(this.mark) });
	}

	/** Is the streamer's unsaved text shown here? */
	get unsaved(): boolean {
		return !!this.liveBuf;
	}

	/**
	 * Live typing: show the streamer's unsaved text for this file (an edit is applied in place), or
	 * go back to the saved, verified text (undefined).
	 */
	setLive(buf: LiveBuffer | undefined, edit?: LiveEdit) {
		const was = this.liveBuf;
		this.liveBuf = buf ? { v: buf.v, lines: buf.lines } : undefined;
		this.dom.classList.toggle('cs-live', !!buf);
		this.dom.dataset.unsaved = buf ? 'true' : '';
		this.unsavedNote.hidden = !buf;
		const v = this.view;
		if (!v || this.savedText === undefined) {
			return; // shown once the saved text has loaded
		}
		if (!!was !== !!buf) {
			if (buf && this.lineSel) {
				this.lineSel = null;
				this.onLineSel?.(null);
			}
			queueMicrotask(() => {
				this.applyNotes();
				if (!buf) {
					this.onShown?.();
				}
			});
		}
		if (!buf) {
			if (was) {
				const change = diffRange(v.state.doc.toString(), this.savedText);
				if (change) {
					v.dispatch({ changes: change });
				}
			}
			return;
		}
		const doc = v.state.doc;
		// The document is the buffer's lines + a final newline: line i starts at doc.line(i + 1).
		if (edit && was && doc.lines === was.lines.length - (edit.lines.length - (edit.e - edit.s)) + 1) {
			const from = doc.line(Math.min(edit.s + 1, doc.lines)).from;
			const to = doc.line(Math.min(edit.e + 1, doc.lines)).from;
			const insert = edit.lines.map(l => l + '\n').join('');
			v.dispatch({ changes: { from, to, insert } });
			return;
		}
		const change = diffRange(doc.toString(), bufferText(buf));
		if (change) {
			v.dispatch({ changes: change });
		}
	}

	/**
	 * The streamer's live caret and selection (1-based lines, byte columns as Neovim reports
	 * them); null hides them.
	 */
	setCaret(c: { line?: number; col?: number; sel?: { line: number; col: number; end_line: number; end_col: number; mode?: string } } | null) {
		this.caret = c && typeof c.line === 'number' ? { line: c.line, col: c.col || 1, sel: c.sel } : null;
		this.applyCaret();
	}

	private applyCaret() {
		const v = this.view;
		if (!v) {
			return;
		}
		const c = this.caret;
		if (!c) {
			if (v.state.field(caretField, false)) {
				v.dispatch({ effects: setCaret.of(null) });
			}
			return;
		}
		const doc = v.state.doc;
		const at = (line: number, col: number) => {
			const l = doc.line(Math.max(1, Math.min(doc.lines, line)));
			return l.from + Math.min(l.length, byteColToIndex(l.text, col));
		};
		const sel: { from: number; to: number }[] = [];
		const s = c.sel;
		if (s && Number.isSafeInteger(s.line) && Number.isSafeInteger(s.end_line)) {
			if (s.mode === 'V') {
				const a = doc.line(Math.max(1, Math.min(doc.lines, s.line)));
				const b = doc.line(Math.max(1, Math.min(doc.lines, s.end_line)));
				sel.push({ from: a.from, to: b.to });
			} else if (s.mode === 'b') {
				const c1 = Math.min(s.col, s.end_col);
				const c2 = Math.max(s.col, s.end_col);
				for (let i = Math.max(1, s.line); i <= Math.min(doc.lines, s.end_line) && sel.length < 2000; i++) {
					const l = doc.line(i);
					sel.push({ from: at(i, c1), to: Math.min(l.to, at(i, c2) + 1) });
				}
			} else {
				const to = at(s.end_line, s.end_col);
				const l = doc.line(Math.max(1, Math.min(doc.lines, s.end_line)));
				sel.push({ from: at(s.line, s.col), to: Math.min(l.to, to + 1) }); // Neovim's selection includes the last character
			}
		}
		v.dispatch({ effects: setCaret.of({ head: at(c.line, c.col), sel }) });
	}

	/**
	 * Mirrors the streamer's scroll position: their top line at the top, unless their cursor would
	 * then fall below this (shorter) viewport, in which case the cursor is centred.
	 */
	reveal(m: Mark) {
		const v = this.view;
		if (!v) {
			this.pendingReveal = m;
			return;
		}
		const n = v.state.doc.lines;
		const line = Math.max(1, Math.min(n, m.line));
		const top = Math.max(1, Math.min(n, m.top));
		const visibleLines = Math.max(1, Math.floor(v.scrollDOM.clientHeight / (v.defaultLineHeight || 18)));
		if (line - top >= visibleLines - 1) {
			v.dispatch({ effects: EditorView.scrollIntoView(v.state.doc.line(line).from, { y: 'center' }) });
		} else {
			v.dispatch({ effects: EditorView.scrollIntoView(v.state.doc.line(top).from, { y: 'start' }) });
		}
	}

	destroy() {
		this.loadSeq++;
		this.view?.destroy();
		this.view = undefined;
		this.dom.remove();
	}
}
