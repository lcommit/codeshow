// Mounting the viewer: shared by the web viewer (main.ts) and the Discord Activity (discord.ts),
// so the Activity is the same viewer, not a fork. Every URL is relative to `base` and every
// request goes through `fetcher` (the Activity adds its bearer token there).

import { App, type Layout, type Site, type Source } from './app.ts';
import { PhoneLayout } from './phone.ts';
import { GONE_TEXT, GONE_TITLE } from './live.ts';
import { clearBlobCache, type Fetcher } from './verify.ts';
import { el } from './dom.ts';

// Phones in landscape (e.g. 844×390) are wide but short: they keep the phone layout.
export const DESKTOP = '(min-width: 768px) and (min-height: 500px)'; // keep in sync with web/index.html (dockview stylesheet media)

/** A full-page message in root (loading, errors, the ended page). Text only, never HTML. */
export function showMessage(root: HTMLElement, title: string, lines: (string | Node)[], isError: boolean, setTitle = true) {
	root.replaceChildren(el('div', { class: `cs-message${isError ? ' error' : ''}`, role: isError ? 'alert' : 'status' },
		el('h1', {}, title),
		...lines.map(l => el('p', {}, l))));
	if (setTitle) {
		document.title = `codeshow — ${title}`;
	}
}

/**
 * The live session is gone: deleted when its (throwaway) stream ended, or the link is dead or was
 * never valid. One fixed page with no content, identical in every case, so it tells nobody
 * whether the link ever existed. Verified file contents are dropped from memory too.
 */
export function showGone(root: HTMLElement, extra: (string | Node)[] = []) {
	clearBlobCache();
	for (const k of Object.keys(root.dataset)) {
		delete root.dataset[k];
	}
	showMessage(root, GONE_TITLE, [GONE_TEXT, ...extra], false);
}

export interface MountOptions {
	root: HTMLElement;
	base: URL;
	fetcher: Fetcher;
	site: Site;
	source: Source;
	onFatal: (title: string, lines: string[]) => void;
	onGone: () => void;
	/** Where comment links point (D211); undefined: the viewer cannot make them. */
	commentBase?: string;
	discord?: boolean;
}

/** Creates the App and gives it the desktop (dockview, a separate chunk) or the phone layout. */
export async function mountApp(o: MountOptions): Promise<App> {
	const mql = matchMedia(DESKTOP);
	const app = new App({
		root: o.root, base: o.base, fetcher: o.fetcher, site: o.site, source: o.source, wrap: !mql.matches,
		commentBase: o.commentBase, discord: o.discord,
		onFatal: (title, lines) => {
			app.dispose();
			o.onFatal(title, lines);
		},
		onGone: () => {
			app.dispose();
			o.onGone();
		},
	});
	let n = 0;
	const pick = async () => {
		const seq = ++n;
		// The desktop layout (dockview) is a separate chunk: phones never download it.
		const layout: Layout = mql.matches ? new (await import('./desktop.ts')).DesktopLayout() : new PhoneLayout();
		if (seq === n) {
			app.setLayout(layout);
		}
	};
	o.root.replaceChildren();
	await pick();
	const onChange = () => void pick();
	mql.addEventListener('change', onChange);
	app.onDispose(() => mql.removeEventListener('change', onChange));
	return app;
}
