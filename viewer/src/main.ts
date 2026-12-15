// codeshow viewer entry point.
//
//   …/#s=<sha256 of manifest.json>   a frozen snapshot
//   …/#live=<session id>              a live session (switches to #s=<final> when it ends; a
//                                     throwaway session, or a dead link, shows the "ended" page)
//   …/#c=<payload>                    a viewer's comments (src/comments.ts, src/commentpage.ts):
//                                     everything is in the fragment, which is never sent anywhere
//
// Every URL is derived from the page's own folder, so the viewer works under any sub-path
// (e.g. GitHub Pages at /codeshow/) and never talks to another origin. A static export that puts
// the viewer in view/ says {"data": "../"} in site.json: snapshots/ and live/ are then read from
// the folder above (see src/site.ts).

import { type App, type Site } from './app.ts';
import { LiveSession, sessionGone } from './live.ts';
import { HEX64, IntegrityError, LIVE_ID, Snapshot, type Fetcher } from './verify.ts';
import { el } from './dom.ts';
import { DESKTOP, mountApp, showGone as gone, showMessage } from './boot.ts';
import { dataBase } from './site.ts';

const base = new URL('./', location.href);
const root = document.getElementById('app')!;
const fetcher: Fetcher = (url, init) => fetch(url, init);

function show(title: string, lines: (string | Node)[], isError: boolean) {
	showMessage(root, title, lines, isError);
}

function showGone() {
	gone(root);
}

// Any change of the link by the user means a different snapshot or session: start over.
window.addEventListener('hashchange', () => location.reload());

async function loadSite(): Promise<Site> {
	try {
		const r = await fetch(new URL('site.json', base).href, { credentials: 'omit', cache: 'no-store' });
		const j = r.ok ? await r.json() : {};
		return j && typeof j === 'object' ? j : {};
	} catch {
		return {};
	}
}

// Comment links point at this very page (its address without query or fragment).
const commentBase = location.origin + location.pathname;

function startApp(site: Site, data: URL, source: { kind: 'frozen' | 'live'; id: string }): Promise<App> {
	return mountApp({
		root, base: data, fetcher, site, source, commentBase,
		onFatal: (title, lines) => show(title, lines, true),
		onGone: () => showGone(),
	});
}

async function main() {
	if (matchMedia(DESKTOP).matches) {
		void import('./desktop.ts'); // start fetching the desktop layout while the manifest loads
	}
	const params = new URLSearchParams(location.hash.replace(/^#/, ''));
	const id = (params.get('s') || '').toLowerCase();
	const liveId = (params.get('live') || '').toLowerCase();
	const sitePromise = loadSite();

	if (params.has('c')) {
		// A comment link. The payload stays in this page: only the code it names is fetched.
		const { showCommentLink } = await import('./commentpage.ts');
		const site = await sitePromise;
		await showCommentLink({ root, payload: params.get('c') || '', data: dataBase(site.data, base), fetcher, viewerBase: commentBase, desktop: matchMedia(DESKTOP).matches });
		return;
	}

	if (!params.has('live') && !params.has('s')) {
		const site = await sitePromise;
		if (!location.hash && typeof site.home === 'string') {
			try {
				const home = new URL(site.home, base);
				if (home.protocol === 'https:' || home.protocol === 'http:') {
					location.replace(home.href); // a hosted server's home page
					return;
				}
			} catch { /* fall through */ }
		}
		show('codeshow', ['This link does not name a snapshot or a live session.', 'Links look like …/#s=<64 hex characters> or …/#live=<session>.'], false);
		return;
	}
	if (!globalThis.crypto || !crypto.subtle) {
		show('Cannot verify this page', ['This page must be served over https (or from localhost) so the browser can check hashes.'], true);
		return;
	}

	if (params.has('live')) {
		if (!LIVE_ID.test(liveId)) {
			show('codeshow', ['This live link is not valid.'], true);
			return;
		}
		const site = await sitePromise;
		const data = dataBase(site.data, base);
		// The live WebSocket (live typing, the live cursor) where a server answers it; a static
		// export has none. If it cannot be opened (a proxy), long-polls carry the same state.
		const ws = site.mode !== 'static' && typeof WebSocket === 'function' && !/[?&]transport=poll\b/.test(location.search)
			? (url: string) => new WebSocket(url) as any
			: false;
		const live = new LiveSession(liveId, new URL('live/', data).href, new URL('snapshots/', data).href, { fetcher, webSocket: ws });
		// Wait for the first state so a dead link shows a clear page instead of an empty viewer.
		let first: any;
		try {
			first = await live.fetchState(undefined);
		} catch (err: any) {
			if (sessionGone(err)) {
				showGone(); // 404: deleted or never existed (the same page either way)
			} else {
				show('Could not load live session', [String(err?.message || err)], true);
			}
			return;
		}
		if (sessionGone(first)) {
			showGone();
			return;
		}
		if (first.ended && first.final) {
			location.replace(`#s=${first.final}`); // the stream is over: its frozen snapshot
			return;
		}
		const app = await startApp(site, data, { kind: 'live', id: liveId });
		app.startLive(live);
		return;
	}

	if (!HEX64.test(id)) {
		show('codeshow', ['This link does not name a snapshot.', 'Snapshot links look like …/#s=<64 hex characters>.'], false);
		return;
	}
	const site = await sitePromise;
	const data = dataBase(site.data, base);
	let snap: Snapshot;
	try {
		snap = await Snapshot.load(id, new URL('snapshots/', data).href, fetcher);
	} catch (err: any) {
		if (err instanceof IntegrityError) {
			show('Snapshot failed verification', ['The manifest does not match the hash in the link, so nothing was shown.', el('code', {}, err.message)], true);
		} else {
			show('Could not load snapshot', [String(err?.message || err)], true);
		}
		return;
	}
	const app = await startApp(site, data, { kind: 'frozen', id });
	await app.startFrozen(id, snap);
}

main().catch(err => show('codeshow failed to start', [String(err?.stack || err)], true));
