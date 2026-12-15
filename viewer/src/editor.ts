// One read-only CodeMirror view per open tab.

import { Compartment, EditorState, RangeSetBuilder, StateEffect, StateField, type Extension } from '@codemirror/state';
import { Decoration, EditorView, keymap, lineNumbers, type DecorationSet } from '@codemirror/view';
import { syntaxHighlighting } from '@codemirror/language';
import { classHighlighter, tagHighlighter, tags as t } from '@lezer/highlight';
import { openSearchPanel, search, searchKeymap, closeSearchPanel, searchPanelOpen } from '@codemirror/search';
import { loadLanguage } from './langs.ts';
import { IntegrityError, type Snapshot } from './verify.ts';
import { el } from './dom.ts';
import { diffRange } from './diff.ts';
import { formatSize, looksBinary } from './text.ts';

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

	constructor(wrap: boolean) {
		this.wrapOn = wrap;
		this.notice = el('div', { class: 'cs-notice', role: 'status' });
		this.host = el('div', { class: 'cs-cm' });
		this.dom = el('div', { class: 'cs-pane' }, this.notice, this.host);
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
		if (this.pendingReveal) {
			const r = this.pendingReveal;
			this.pendingReveal = null;
			this.reveal(r);
		}
	}

	private reset(path: string) {
		this.view?.destroy();
		this.view = undefined;
		this.path = path;
		this.dom.dataset.path = path;
		this.sha = '';
		this.pendingReveal = null;
	}

	private extensions(langExt: Extension): Extension[] {
		return [
			lineNumbers(),
			EditorState.readOnly.of(true),
			EditorView.editable.of(false),
			EditorView.contentAttributes.of({ tabindex: '0', 'aria-label': `${this.path} (read-only)` }),
			syntaxHighlighting(classHighlighter),
			syntaxHighlighting(extraHighlighter),
			search({ top: true }),
			keymap.of(searchKeymap),
			markField,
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
