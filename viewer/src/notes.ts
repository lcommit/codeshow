// Comments drawn in a CodeMirror view (D211): the commented lines highlighted, the note itself as a
// block under the last line, and the viewer's own line selection (for a new comment). The note's
// text, name and buttons are built with textContent only: comment text is never HTML.

import { StateEffect, StateField, type EditorState } from '@codemirror/state';
import { Decoration, EditorView, WidgetType, type DecorationSet } from '@codemirror/view';
import { el } from './dom.ts';

export interface Note {
	key: string; // stable id (a draft's id, or the comment's index in a link)
	line: number; // 1-based
	end: number;
	text: string;
	label: string; // "Comment 2 of 5 · alice" / "Your comment"
	time?: number; // unix seconds
	active?: boolean;
	editable?: boolean; // the viewer's own draft: Edit / Delete buttons
	stale?: string; // shown above the text (e.g. "the file changed; this was on line 12")
}

export interface NoteActions {
	edit?(key: string): void;
	remove?(key: string): void;
	select?(key: string): void;
}

export interface LineSel {
	from: number; // 1-based, from ≤ to
	to: number;
}

export const setNotes = StateEffect.define<{ notes: Note[]; actions: NoteActions }>();
export const setLineSel = StateEffect.define<LineSel | null>();

/** URLs in comment text stay text; they are only split out so long ones can wrap anywhere. */
export function noteBody(text: string): HTMLElement {
	return el('div', { class: 'cs-note-text', dir: 'auto' }, text);
}

export function formatTime(t: number | undefined): string {
	if (!t) {
		return '';
	}
	const d = new Date(t * 1000);
	return d.toLocaleString(undefined, { year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
}

class NoteWidget extends WidgetType {
	readonly notes: Note[];
	readonly actions: NoteActions;
	constructor(notes: Note[], actions: NoteActions) {
		super();
		this.notes = notes;
		this.actions = actions;
	}
	eq(o: NoteWidget) {
		return o.notes.length === this.notes.length && o.notes.every((n, i) => {
			const m = this.notes[i];
			return n.key === m.key && n.text === m.text && n.label === m.label && n.active === m.active && n.stale === m.stale && n.line === m.line && n.end === m.end;
		});
	}
	toDOM() {
		const wrap = el('div', { class: 'cs-notes' });
		for (const n of this.notes) {
			const lines = n.end > n.line ? `Lines ${n.line}–${n.end}` : `Line ${n.line}`;
			const head = el('div', { class: 'cs-note-head' },
				el('span', { class: 'cs-note-label', dir: 'auto' }, n.label),
				el('span', { class: 'cs-note-lines' }, lines),
				n.time ? el('time', { class: 'cs-note-time', datetime: new Date(n.time * 1000).toISOString() }, formatTime(n.time)) : null);
			const card = el('div', {
				class: `cs-note${n.active ? ' cs-note-active' : ''}${n.editable ? ' cs-note-draft' : ''}`,
				'data-note': n.key, role: 'note', 'aria-label': `${n.label}, ${lines}`,
			}, head, n.stale ? el('div', { class: 'cs-note-stale' }, n.stale) : null, noteBody(n.text));
			if (n.editable) {
				const edit = el('button', { class: 'cs-btn cs-note-btn', type: 'button' }, 'Edit');
				const del = el('button', { class: 'cs-btn cs-note-btn', type: 'button' }, 'Delete');
				edit.addEventListener('click', () => this.actions.edit?.(n.key));
				del.addEventListener('click', () => this.actions.remove?.(n.key));
				card.append(el('div', { class: 'cs-note-actions' }, edit, del));
			}
			card.addEventListener('click', e => {
				if (!(e.target as HTMLElement).closest('button')) {
					this.actions.select?.(n.key);
				}
			});
			wrap.append(card);
		}
		return wrap;
	}
	ignoreEvent() {
		return true; // clicks and selection inside notes are the note's own
	}
	get estimatedHeight() {
		return 60 * this.notes.length;
	}
}

const lineHl = Decoration.line({ class: 'cs-cmt-line' });
const lineHlActive = Decoration.line({ class: 'cs-cmt-line cs-cmt-active' });
const selHl = Decoration.line({ class: 'cs-csel' });

function build(state: EditorState, notes: Note[], actions: NoteActions, sel: LineSel | null): DecorationSet {
	const n = state.doc.lines;
	const clamp = (x: number) => Math.max(1, Math.min(n, x));
	type Item = { pos: number; side: number; deco: Decoration };
	const items: Item[] = [];
	const active = new Set<number>();
	const lines = new Set<number>();
	const byEnd = new Map<number, Note[]>();
	for (const note of notes) {
		const a = clamp(note.line);
		const b = clamp(Math.max(note.line, note.end));
		for (let i = a; i <= b && i - a < 5000; i++) {
			lines.add(i);
			if (note.active) {
				active.add(i);
			}
		}
		const list = byEnd.get(b) || [];
		list.push(note);
		byEnd.set(b, list);
	}
	const selLines = new Set<number>();
	if (sel) {
		for (let i = clamp(sel.from); i <= clamp(sel.to); i++) {
			selLines.add(i);
		}
	}
	for (const i of new Set([...lines, ...selLines])) {
		const from = state.doc.line(i).from;
		if (selLines.has(i)) {
			items.push({ pos: from, side: -2, deco: selHl });
		} else {
			items.push({ pos: from, side: -1, deco: active.has(i) ? lineHlActive : lineHl });
		}
	}
	for (const [b, list] of byEnd) {
		items.push({ pos: state.doc.line(b).to, side: 1, deco: Decoration.widget({ widget: new NoteWidget(list, actions), block: true, side: 1 }) });
	}
	return Decoration.set(items.map(it => it.deco.range(it.pos)), true);
}

interface NotesState {
	notes: Note[];
	actions: NoteActions;
	sel: LineSel | null;
	deco: DecorationSet;
}

export const notesField = StateField.define<NotesState>({
	create: () => ({ notes: [], actions: {}, sel: null, deco: Decoration.none }),
	update(v, tr) {
		let { notes, actions, sel } = v;
		let changed = tr.docChanged;
		for (const e of tr.effects) {
			if (e.is(setNotes)) {
				notes = e.value.notes;
				actions = e.value.actions;
				changed = true;
			} else if (e.is(setLineSel)) {
				sel = e.value;
				changed = true;
			}
		}
		if (!changed) {
			return v;
		}
		return { notes, actions, sel, deco: build(tr.state, notes, actions, sel) };
	},
	provide: f => EditorView.decorations.from(f, v => v.deco),
});
