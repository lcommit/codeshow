// Tabs and Follow/Browse logic, independent of the DOM (unit-tested).
//
// - Tabs are the files the viewer has open. At most one tab is a *preview* tab (VS Code style):
//   following the streamer opens their file there, and the next jump replaces it, unless the
//   viewer pinned it (double-click / pin button) or opened the file themselves.
// - Following: each cursor update opens (or focuses) the streamer's file and reveals their lines.
//   Browsing: no automatic jumps. Opening or switching to another file yourself switches to
//   Browsing; one tap on "Follow" goes back.

export interface Tab {
	key: number; // stable identity; a preview tab keeps its key when its file is replaced
	path: string;
	preview: boolean;
}

export class TabModel {
	tabs: Tab[] = [];
	active: number | null = null;
	private nextKey = 1;
	private listeners: (() => void)[] = [];

	onChange(fn: () => void) {
		this.listeners.push(fn);
	}

	private changed() {
		for (const fn of this.listeners) {
			fn();
		}
	}

	get activeTab(): Tab | undefined {
		return this.tabs.find(t => t.key === this.active);
	}

	byPath(path: string): Tab | undefined {
		return this.tabs.find(t => t.path === path);
	}

	byKey(key: number): Tab | undefined {
		return this.tabs.find(t => t.key === key);
	}

	/**
	 * Opens `path` and makes it active. An open tab is reused (and pinned when opened as a
	 * non-preview). A preview open replaces the existing preview tab, keeping its key and place.
	 */
	open(path: string, preview: boolean): Tab {
		let t = this.byPath(path);
		if (t && this.active === t.key && (preview || !t.preview)) {
			return t; // already open and active: nothing changes (the live cursor moves 20 times a second)
		}
		if (t) {
			if (!preview) {
				t.preview = false;
			}
		} else if (preview && (t = this.tabs.find(x => x.preview))) {
			t.path = path;
		} else {
			t = { key: this.nextKey++, path, preview };
			const i = this.tabs.findIndex(x => x.key === this.active);
			this.tabs.splice(i < 0 ? this.tabs.length : i + 1, 0, t);
		}
		this.active = t.key;
		this.changed();
		return t;
	}

	pin(key: number) {
		const t = this.byKey(key);
		if (t && t.preview) {
			t.preview = false;
			this.changed();
		}
	}

	activate(key: number) {
		if (this.byKey(key) && this.active !== key) {
			this.active = key;
			this.changed();
		}
	}

	close(key: number) {
		const i = this.tabs.findIndex(t => t.key === key);
		if (i < 0) {
			return;
		}
		this.tabs.splice(i, 1);
		if (this.active === key) {
			const next = this.tabs[i] || this.tabs[i - 1];
			this.active = next ? next.key : null;
		}
		this.changed();
	}
}

/** The streamer's cursor as sent in live.json (unverified: it is only a position). */
export interface Cursor {
	file?: string;
	line?: number;
	col?: number;
	top?: number;
	bottom?: number;
	private?: boolean;
	/** The visual selection (live cursor; 1-based lines, Neovim byte columns; mode v, V or b). */
	sel?: { line: number; col: number; end_line: number; end_col: number; mode?: string };
}

export type CursorStatus =
	| { kind: 'none' } // no cursor (not started, or the editor has no file)
	| { kind: 'closed' } // the streamer's editor is closed: they are in no file at all
	| { kind: 'private' } // the streamer is in a file that isn't shared
	| { kind: 'missing'; path: string } // a file not in the current manifest (yet)
	| { kind: 'file'; path: string };

export function cursorStatus(c: Cursor | null | undefined, files: { has(p: string): boolean }): CursorStatus {
	if (!c || typeof c !== 'object') {
		return { kind: 'none' };
	}
	if (c.private === true) {
		return { kind: 'private' };
	}
	if (typeof c.file !== 'string' || c.file === '') {
		// The server sends a cursor without a file only when the file is excluded (it never reveals
		// the name); a missing cursor means "nothing to show".
		return { kind: 'private' };
	}
	return files.has(c.file) ? { kind: 'file', path: c.file } : { kind: 'missing', path: c.file };
}

/** 1-based line numbers from a cursor, clamped to [1, lineCount]. */
export function cursorLines(c: Cursor, lineCount: number): { line: number; top: number; bottom: number } {
	const clamp = (n: unknown) => Math.max(1, Math.min(lineCount, Number.isSafeInteger(n) && (n as number) > 0 ? (n as number) : 1));
	const line = clamp(c.line);
	const top = clamp(c.top || c.line);
	const bottom = Math.max(top, clamp(c.bottom || c.line));
	return { line, top, bottom };
}

export class Follower {
	following = true;
	/** The path the last jump went to (the streamer's file). */
	target: string | undefined;
	private model: TabModel;

	constructor(model: TabModel) {
		this.model = model;
	}

	/**
	 * A new cursor (or manifest). When following, opens the streamer's file in the preview tab
	 * (or focuses it if it is open) and returns the tab to reveal the cursor in. While the
	 * streamer's editor is closed there is nothing to follow: any cursor is ignored and the last
	 * target is forgotten (the next one comes with the editor).
	 */
	update(c: Cursor | null | undefined, files: { has(p: string): boolean }, editorClosed = false): { status: CursorStatus; reveal?: Tab } {
		if (editorClosed) {
			this.target = undefined;
			return { status: { kind: 'closed' } };
		}
		const status = cursorStatus(c, files);
		if (status.kind !== 'file') {
			return { status };
		}
		this.target = status.path;
		if (!this.following) {
			return { status };
		}
		return { status, reveal: this.model.open(status.path, true) };
	}

	/** The viewer opened a file themselves (explorer, filter). */
	userOpen(path: string): Tab {
		this.following = false;
		return this.model.open(path, false);
	}

	/** The viewer switched tabs themselves. Returns true if that switched to Browsing. */
	userActivate(key: number): boolean {
		const t = this.model.byKey(key);
		this.model.activate(key);
		if (this.following && t && t.path !== this.target) {
			this.following = false;
			return true;
		}
		return false;
	}

	/** The viewer closed a tab. Closing the followed file switches to Browsing (no instant reopen). */
	userClose(key: number): boolean {
		const t = this.model.byKey(key);
		this.model.close(key);
		if (this.following && t && t.path === this.target) {
			this.following = false;
			return true;
		}
		return false;
	}
}
