// The explorer: a filter box and the file tree (from the verified manifest).

import { ancestors, buildTree, filterPaths, type DirNode } from './tree.ts';
import { el, icon, revealIn } from './dom.ts';

export class Explorer {
	readonly dom: HTMLElement;
	private list: HTMLElement;
	private filter: HTMLInputElement;
	private info: HTMLElement;
	private paths: string[] = [];
	private tree: DirNode = buildTree([]);
	private expanded = new Set<string>();
	private streamer: string | undefined;
	private active: string | undefined;
	private onOpen: (path: string) => void;

	constructor(onOpen: (path: string) => void) {
		this.onOpen = onOpen;
		this.filter = el('input', {
			class: 'cs-filter', type: 'search', placeholder: 'Filter files', 'aria-label': 'Filter files',
			autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', enterkeyhint: 'search',
		});
		this.info = el('div', { class: 'cs-explorer-info', role: 'status' });
		this.list = el('div', { class: 'cs-tree', role: 'tree', 'aria-label': 'Files' });
		this.dom = el('div', { class: 'cs-explorer' }, el('div', { class: 'cs-filter-row' }, this.filter), this.info, this.list);
		this.filter.addEventListener('input', () => this.render());
		this.filter.addEventListener('keydown', e => {
			if (e.key === 'Enter') {
				const first = this.list.querySelector<HTMLElement>('.cs-file');
				if (first?.dataset.path) {
					this.onOpen(first.dataset.path);
				}
			} else if (e.key === 'Escape') {
				this.filter.value = '';
				this.render();
			}
		});
		this.list.addEventListener('click', e => {
			const row = (e.target as HTMLElement).closest<HTMLElement>('.cs-row');
			const p = row?.dataset.path;
			if (!row || p === undefined) {
				return;
			}
			if (row.classList.contains('cs-dir')) {
				if (this.expanded.has(p)) {
					this.expanded.delete(p);
				} else {
					this.expanded.add(p);
				}
				this.render();
				this.list.querySelector<HTMLElement>(`.cs-row[data-path="${CSS.escape(p)}"]`)?.focus();
			} else {
				this.onOpen(p);
			}
		});
	}

	setFiles(paths: string[]) {
		this.paths = paths;
		this.tree = buildTree(paths);
		this.render();
	}

	setStreamer(path: string | undefined) {
		if (path !== this.streamer) {
			this.streamer = path;
			this.render();
		}
	}

	setActive(path: string | undefined) {
		if (path !== this.active) {
			this.active = path;
			if (path) {
				for (const a of ancestors(path)) {
					this.expanded.add(a);
				}
			}
			this.render();
			if (path) {
				revealIn(this.list, this.list.querySelector<HTMLElement>(`.cs-row[data-path="${CSS.escape(path)}"]`));
			}
		}
	}

	private row(kind: 'dir' | 'file', path: string, name: string, depth: number, detail?: string): HTMLElement {
		const isDir = kind === 'dir';
		const open = isDir && this.expanded.has(path);
		const classes = ['cs-row', isDir ? 'cs-dir' : 'cs-file'];
		if (!isDir && path === this.active) {
			classes.push('cs-active');
		}
		if (!isDir && path === this.streamer) {
			classes.push('cs-streamer');
		}
		if (isDir && !open && this.streamer && this.streamer.startsWith(path + '/')) {
			classes.push('cs-streamer-in');
		}
		const b = el('button', {
			class: classes.join(' '), type: 'button', role: 'treeitem', 'data-path': path,
			'aria-expanded': isDir ? String(open) : undefined,
			'aria-current': !isDir && path === this.active ? 'true' : undefined,
			title: path + (!isDir && path === this.streamer ? ' (the streamer is here)' : ''),
		},
		isDir ? icon('chevron', `cs-icon cs-chevron${open ? ' cs-open' : ''}`) : icon('file', 'cs-icon cs-file-icon'),
		el('span', { class: 'cs-name' }, name),
		detail ? el('span', { class: 'cs-detail' }, detail) : null,
		!isDir && path === this.streamer ? el('span', { class: 'cs-here', 'aria-label': 'streamer is here' }) : null,
		);
		b.style.setProperty('--depth', String(depth));
		return b;
	}

	private render() {
		const q = this.filter.value.trim();
		const frag = document.createDocumentFragment();
		if (q) {
			const { matches, more } = filterPaths(this.paths, q);
			for (const p of matches) {
				const i = p.lastIndexOf('/');
				frag.append(this.row('file', p, p.slice(i + 1), 0, i > 0 ? p.slice(0, i) : undefined));
			}
			this.info.textContent = matches.length === 0 ? 'No matching files.' : more ? `First ${matches.length} matches.` : '';
		} else {
			const walk = (d: DirNode, depth: number) => {
				for (const sub of d.dirs) {
					frag.append(this.row('dir', sub.path, sub.name, depth));
					if (this.expanded.has(sub.path)) {
						walk(sub, depth + 1);
					}
				}
				for (const f of d.files) {
					frag.append(this.row('file', f.path, f.name, depth));
				}
			};
			walk(this.tree, 0);
			this.info.textContent = this.paths.length === 0 ? 'No files shared yet.' : '';
		}
		this.info.hidden = !this.info.textContent;
		this.list.replaceChildren(frag);
	}

	focusFilter() {
		this.filter.focus();
	}
}
