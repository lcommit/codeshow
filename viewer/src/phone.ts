// Phone layout (< 768 px wide, or < 500 px tall: phones in landscape): header, a horizontally scrollable tab strip, the code full-width, and
// the file tree in a slide-out drawer. Touch targets are at least 44 px.

import type { App, Layout } from './app.ts';
import { el, icon, revealIn } from './dom.ts';

const baseName = (p: string) => p.slice(p.lastIndexOf('/') + 1);

export class PhoneLayout implements Layout {
	private app!: App;
	private dom!: HTMLElement;
	private strip!: HTMLElement;
	private stage!: HTMLElement;
	private drawer!: HTMLElement;
	private backdrop!: HTMLElement;
	private empty!: HTMLElement;
	private onKey = (e: KeyboardEvent) => {
		if (e.key === 'Escape' && this.dom.classList.contains('cs-drawer-open')) {
			this.closeDrawer();
		}
	};

	mount(app: App) {
		this.app = app;
		const h = app.header;
		this.strip = el('div', { class: 'cs-strip', role: 'tablist', 'aria-label': 'Open files' });
		this.stage = el('main', { class: 'cs-stage' });
		this.empty = el('div', { class: 'cs-empty' }, 'Open a file from the ', el('strong', {}, 'Files'), ' menu.');
		this.backdrop = el('div', { class: 'cs-backdrop' });
		const closeBtn = el('button', { class: 'cs-btn cs-icon-btn', type: 'button', 'aria-label': 'Close files' }, icon('close'));
		this.drawer = el('aside', { class: 'cs-drawer', 'aria-label': 'Files', inert: true },
			el('div', { class: 'cs-drawer-head' }, el('span', { class: 'cs-drawer-title' }, 'Files'), closeBtn),
			app.explorer.dom,
			h.links);
		this.dom = el('div', { class: 'cs-phone' },
			el('header', { class: 'cs-header' }, h.menuBtn, el('div', { class: 'cs-title-block' }, h.titleEl, h.badges), h.followBtn),
			app.banner,
			el('div', { class: 'cs-strip-row' }, this.strip, h.commentBtn, h.searchBtn, h.wrapBtn),
			this.stage, this.backdrop, this.drawer);
		app.root.append(this.dom);
		h.menuBtn.onclick = () => this.openDrawer();
		closeBtn.addEventListener('click', () => this.closeDrawer());
		this.backdrop.addEventListener('click', () => this.closeDrawer());
		document.addEventListener('keydown', this.onKey);
		this.strip.addEventListener('click', e => {
			const target = e.target as HTMLElement;
			const tab = target.closest<HTMLElement>('.cs-ptab');
			const key = Number(tab?.dataset.key);
			if (!tab || Number.isNaN(key)) {
				return;
			}
			if (target.closest('.cs-tab-close')) {
				app.userClose(key);
			} else if (target.closest('.cs-tab-pin')) {
				app.userPin(key);
			} else if (key !== app.model.active) {
				app.userActivate(key);
			}
		});
		this.strip.addEventListener('dblclick', e => {
			const key = Number((e.target as HTMLElement).closest<HTMLElement>('.cs-ptab')?.dataset.key);
			if (!Number.isNaN(key)) {
				app.userPin(key);
			}
		});
	}

	openDrawer() {
		this.dom.classList.add('cs-drawer-open');
		this.drawer.inert = false;
		this.app.header.menuBtn.setAttribute('aria-expanded', 'true');
	}

	closeDrawer() {
		this.dom.classList.remove('cs-drawer-open');
		this.drawer.inert = true;
		this.app.header.menuBtn.setAttribute('aria-expanded', 'false');
	}

	sync() {
		const app = this.app;
		const items: HTMLElement[] = [];
		for (const t of app.model.tabs) {
			const active = t.key === app.model.active;
			const unsaved = app.isUnsaved(t.path);
			const tab = el('div', {
				class: `cs-ptab${active ? ' cs-active' : ''}${t.preview ? ' cs-preview' : ''}${unsaved ? ' cs-unsaved' : ''}`,
				'data-key': String(t.key), title: t.path + (unsaved ? ' (unsaved: the streamer is typing)' : ''),
			},
			el('button', { class: 'cs-ptab-main', type: 'button', role: 'tab', 'aria-selected': String(active) }, baseName(t.path)),
			t.preview ? el('button', { class: 'cs-tab-btn cs-tab-pin', type: 'button', 'aria-label': `Keep ${baseName(t.path)} open` }, icon('pin')) : null,
			el('button', { class: 'cs-tab-btn cs-tab-close', type: 'button', 'aria-label': `Close ${baseName(t.path)}` }, icon('close')),
			);
			items.push(tab);
		}
		this.strip.replaceChildren(...items);
		// Panes: all attached, only the active one visible (keeps scroll positions).
		const want = new Set<HTMLElement>();
		for (const t of app.model.tabs) {
			const pane = app.panes.get(t.key);
			if (!pane) {
				continue;
			}
			want.add(pane.dom);
			if (pane.dom.parentElement !== this.stage) {
				this.stage.append(pane.dom);
			}
			pane.dom.hidden = t.key !== app.model.active;
		}
		for (const c of [...this.stage.children]) {
			if (c !== this.empty && !want.has(c as HTMLElement)) {
				c.remove();
			}
		}
		if (app.model.tabs.length === 0) {
			this.stage.append(this.empty);
		} else {
			this.empty.remove();
		}
		revealIn(this.strip, this.strip.querySelector<HTMLElement>('.cs-active'));
		app.activePane()?.view?.requestMeasure();
	}

	destroy() {
		document.removeEventListener('keydown', this.onKey);
		this.app.header.menuBtn.onclick = null;
		this.app.explorer.dom.remove();
		for (const p of this.app.panes.values()) {
			p.dom.remove();
			p.dom.hidden = false;
		}
		this.dom.remove();
	}
}
