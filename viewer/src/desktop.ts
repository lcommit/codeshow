// Desktop/tablet layout (≥ 768 px wide and ≥ 500 px tall): a header and a dockview with the explorer on the left and one
// panel per open tab. Users can split and drag; the layout is not persisted.

import { createDockview, themeDark, themeLight, type DockviewApi, type IContentRenderer, type ITabRenderer, type IDockviewPanel } from 'dockview-core';
import type { App, Layout } from './app.ts';
import { el, icon } from './dom.ts';

const EXPLORER = 'explorer';
const panelId = (key: number) => `tab-${key}`;
const keyOf = (id: string) => (id.startsWith('tab-') ? Number(id.slice(4)) : NaN);
const baseName = (p: string) => p.slice(p.lastIndexOf('/') + 1);

class EditorTab implements ITabRenderer {
	readonly element: HTMLElement;
	private label: HTMLElement;
	private pinBtn: HTMLButtonElement;
	private app: App;
	private key: number;
	constructor(app: App, key: number) {
		this.app = app;
		this.key = key;
		this.label = el('span', { class: 'cs-tab-label' });
		this.pinBtn = el('button', { class: 'cs-tab-btn cs-tab-pin', type: 'button', 'aria-label': 'Keep this tab open', title: 'Keep open (pin): the next jump opens a new tab' }, icon('pin'));
		const close = el('button', { class: 'cs-tab-btn cs-tab-close', type: 'button', 'aria-label': 'Close', title: 'Close' }, icon('close'));
		this.element = el('div', { class: 'cs-dtab' }, this.label, this.pinBtn, close);
		const stop = (e: Event) => e.stopPropagation();
		for (const b of [this.pinBtn, close]) {
			b.addEventListener('pointerdown', stop);
			b.addEventListener('mousedown', stop);
		}
		this.pinBtn.addEventListener('click', e => { stop(e); this.app.userPin(this.key); });
		close.addEventListener('click', e => { stop(e); this.app.userClose(this.key); });
		this.element.addEventListener('dblclick', () => this.app.userPin(this.key));
		this.element.addEventListener('auxclick', e => { if (e.button === 1) { this.app.userClose(this.key); } });
		this.update();
	}
	init() { }
	update() {
		const t = this.app.model.byKey(this.key);
		if (!t) {
			return;
		}
		this.label.textContent = baseName(t.path);
		const unsaved = this.app.isUnsaved(t.path);
		this.element.classList.toggle('cs-unsaved', unsaved);
		this.element.title = t.path + (unsaved ? ' (unsaved: the streamer is typing)' : '') +
			(t.preview ? ' (preview: replaced by the next jump; double-click to keep it open)' : '');
		this.element.classList.toggle('cs-preview', t.preview);
		this.pinBtn.hidden = !t.preview;
	}
}

class StaticTab implements ITabRenderer {
	readonly element = el('div', { class: 'cs-dtab cs-dtab-static' }, 'Explorer');
	init() { }
}

export class DesktopLayout implements Layout {
	private app!: App;
	private dom!: HTMLElement;
	private dv!: DockviewApi;
	private dock!: HTMLElement;
	private tabs = new Map<number, EditorTab>();
	private syncing = false;
	private mql = matchMedia('(prefers-color-scheme: dark)');
	private onScheme = () => this.dv.updateOptions({ theme: this.mql.matches ? themeDark : themeLight });

	mount(app: App) {
		this.app = app;
		const h = app.header;
		const bar = el('header', { class: 'cs-header' },
			el('div', { class: 'cs-title-block' }, h.titleEl, h.badges),
			el('div', { class: 'cs-actions' }, h.commentBtn, h.searchBtn, h.wrapBtn, h.followBtn, h.links));
		const dock = (this.dock = el('div', { class: 'cs-dock' }));
		this.dom = el('div', { class: 'cs-desktop' }, bar, app.banner, dock);
		app.root.append(this.dom);
		this.dv = createDockview(dock, {
			theme: this.mql.matches ? themeDark : themeLight,
			defaultRenderer: 'always', // keep editors in the DOM so scroll positions survive tab switches
			disableFloatingGroups: true,
			createComponent: ({ id, name }): IContentRenderer => {
				if (name === EXPLORER) {
					return { element: el('div', { class: 'cs-panel-host' }, app.explorer.dom), init() { } };
				}
				const pane = app.panes.get(keyOf(id));
				return { element: el('div', { class: 'cs-panel-host' }, pane ? pane.dom : 'This tab is closed.'), init() { } };
			},
			createTabComponent: ({ id, name }): ITabRenderer => {
				if (name === EXPLORER) {
					return new StaticTab();
				}
				const t = new EditorTab(app, keyOf(id));
				this.tabs.set(keyOf(id), t);
				return t;
			},
		});
		this.mql.addEventListener('change', this.onScheme);
		this.dv.addPanel({ id: EXPLORER, component: EXPLORER, tabComponent: EXPLORER, title: 'Explorer', initialWidth: 280, minimumWidth: 160 });
		this.dv.onDidActivePanelChange(e => {
			if (this.syncing || !e.panel) {
				return;
			}
			const key = keyOf(e.panel.id);
			if (!Number.isNaN(key) && key !== app.model.active) {
				app.userActivate(key);
			}
		});
		this.dv.onDidRemovePanel(p => {
			// Removed by dockview itself (e.g. a group closed): keep the model in step.
			const key = keyOf(p.id);
			this.tabs.delete(key);
			if (!this.syncing && app.model.byKey(key)) {
				app.userClose(key);
			}
		});
	}

	private editorGroupRef(): IDockviewPanel | undefined {
		const active = this.dv.activePanel;
		if (active && active.id !== EXPLORER) {
			return active;
		}
		return this.dv.panels.find(p => p.id !== EXPLORER);
	}

	sync() {
		const app = this.app;
		this.syncing = true;
		try {
			const want = new Set(app.model.tabs.map(t => panelId(t.key)));
			for (const p of [...this.dv.panels]) {
				if (p.id !== EXPLORER && !want.has(p.id)) {
					this.dv.removePanel(p);
				}
			}
			for (const t of app.model.tabs) {
				const id = panelId(t.key);
				const existing = this.dv.getPanel(id);
				if (!existing) {
					const ref = this.editorGroupRef();
					this.dv.addPanel({
						id, component: 'editor', tabComponent: 'editor', title: baseName(t.path),
						position: ref ? { referenceGroup: ref.group } : { referencePanel: EXPLORER, direction: 'right' },
						inactive: t.key !== app.model.active,
					});
					if (!ref) {
						// The first editor group splits the explorer's space: give the explorer its width back.
						this.dv.getPanel(EXPLORER)?.group.api.setSize({ width: Math.min(300, Math.round(this.dock.clientWidth * 0.3)) });
					}
				} else if (existing.title !== baseName(t.path)) {
					existing.api.setTitle(baseName(t.path));
				}
				this.tabs.get(t.key)?.update();
			}
			const active = app.model.active === null ? undefined : this.dv.getPanel(panelId(app.model.active));
			if (active && !active.api.isActive) {
				active.api.setActive();
			}
		} finally {
			this.syncing = false;
		}
	}

	destroy() {
		this.mql.removeEventListener('change', this.onScheme);
		this.app.explorer.dom.remove();
		for (const p of this.app.panes.values()) {
			p.dom.remove();
		}
		this.syncing = true;
		this.dv.dispose();
		this.dom.remove();
	}
}
