// The codeshow Discord Activity: the same viewer (boot.ts, app.ts), inside Discord.
//
//   1. ready → authorize (scope identify) → the relay exchanges the code server-side and checks
//      with Discord that this user is in this Activity instance → authenticate.
//   2. Watch the instance (api/instance). A streamer's own client binds their live session to the
//      instance; everyone in the instance then sees it. Several streamers → a picker. Nobody → a
//      "start one with :Codeshow discord" / "waiting for the streamer" screen.
//   3. The viewer follows the session with the Activity token on every request (no cookies), by
//      long-poll or, if held requests keep failing behind Discord's proxy, by polling. No SSE.
//
// Tokens live in memory only. Every request stays on the Activity's own origin (Discord's proxy).

import { DiscordSDK } from '@discord/embedded-app-sdk';
import type { App } from './app.ts';
import { ActivityApi, ApiError, InstanceWatcher, apiBase, choose, toBind, type InstanceSession, type InstanceState } from './activity.ts';
import { mountApp, showGone, showMessage } from './boot.ts';
import { LiveSession, sessionGone } from './live.ts';
import { el } from './dom.ts';

const root = document.getElementById('app')!;
const bar = document.getElementById('cs-bar')!;
const body = document.body;

function show(title: string, lines: (string | Node)[], isError = false) {
	showMessage(root, title, lines, isError);
}

function setView(v: string, session = '') {
	body.dataset.view = v;
	body.dataset.session = session;
}

const api = new ActivityApi(apiBase(location), (u, i) => fetch(u, i));
let sdk: DiscordSDK;
let instanceId = '';
let me = { id: '', name: '' };

// ---- sign-in ------------------------------------------------------------------------------------

async function signIn(clientId: string) {
	const { code } = await sdk.commands.authorize({
		client_id: clientId, response_type: 'code', state: '', prompt: 'none', scope: ['identify'],
	});
	const r = await api.exchange(code, instanceId);
	me = r.user;
	await sdk.commands.authenticate({ access_token: r.access_token });
	scheduleRefresh(r.expires_in);
}

let refreshTimer: ReturnType<typeof setTimeout> | undefined;
function scheduleRefresh(expiresIn: number) {
	clearTimeout(refreshTimer);
	refreshTimer = setTimeout(() => void reauth(), Math.max(30, expiresIn - 300) * 1000);
}

let reauthing: Promise<void> | undefined;
async function reauth(): Promise<void> {
	reauthing ||= (async () => {
		try {
			const r = await api.refresh();
			scheduleRefresh(r.expires_in);
		} catch {
			await signIn(clientIdOf);
		}
	})().finally(() => { reauthing = undefined; });
	return reauthing;
}
let clientIdOf = '';

// Comment links made in the Activity point at the server's public viewer (the relay's api/config
// says where): the Activity's own address only works inside Discord (D214).
let commentBase: string | undefined;
function viewerBase(v: unknown): string | undefined {
	if (typeof v !== 'string') {
		return undefined;
	}
	try {
		const u = new URL(v);
		return u.protocol === 'https:' || u.hostname === '127.0.0.1' || u.hostname === 'localhost' ? u.origin + u.pathname : undefined;
	} catch {
		return undefined;
	}
}

// ---- the top bar ----------------------------------------------------------------------------------

const barTitle = el('span', { class: 'cs-act-title' }, 'codeshow');
const switchBtn = el('button', { class: 'cs-btn cs-act-switch', type: 'button', hidden: true }, 'Switch stream');
const stopBtn = el('button', { class: 'cs-btn cs-act-unbind', type: 'button', hidden: true }, 'Stop showing here');
const reportBtn = el('button', { class: 'cs-btn cs-act-report', type: 'button', hidden: true }, 'Report');
bar.replaceChildren(el('span', { class: 'cs-act-brand' }, 'codeshow'), barTitle, el('span', { class: 'cs-act-spacer' }), switchBtn, stopBtn, reportBtn);

// ---- what is on screen ----------------------------------------------------------------------------

let state: InstanceState | undefined;
let current: InstanceSession | undefined;
let app: App | undefined;
let picked: string | undefined;
let ended: string | undefined;
let endedBy: string | undefined; // the streamer of `ended`
const binding = new Set<string>();

let openSeq = 0; // bumped by every open and close: a load that is no longer wanted stops

function closeApp() {
	openSeq++;
	app?.dispose();
	app = undefined;
	current = undefined;
}

async function openSession(s: InstanceSession) {
	if (current?.id === s.id) {
		return; // on screen, or loading
	}
	closeApp();
	const seq = openSeq;
	current = s;
	setView('session', s.id);
	show('Loading…', [`${s.user.name}'s code`]);
	const live = new LiveSession(s.id, api.url('live/'), api.url('snapshots/'), { fetcher: api.fetcher });
	let first;
	try {
		first = await live.fetchState(undefined);
	} catch (err: any) {
		if (seq !== openSeq) {
			return;
		}
		if (sessionGone(err)) {
			return markEnded(s.id);
		}
		show('Could not load the session', [String(err?.message || err)], true);
		current = undefined; // the next instance update tries again
		return;
	}
	if (seq !== openSeq) {
		return;
	}
	if (sessionGone(first)) {
		return markEnded(s.id);
	}
	const mounted = await mountApp({
		root, base: api.base, fetcher: api.fetcher, site: {}, source: { kind: 'live', id: s.id }, commentBase, discord: true,
		onFatal: (title, lines) => show(title, lines, true),
		onGone: () => markEnded(s.id),
	});
	if (seq !== openSeq) {
		mounted.dispose();
		return;
	}
	app = mounted;
	app.startLive(live);
	render();
}

function markEnded(id: string) {
	const by = (current?.id === id ? current : state?.sessions.find(s => s.id === id))?.user.id;
	if (current?.id === id) {
		closeApp();
	}
	ended = id;
	endedBy = by;
	if (picked === id) {
		picked = undefined;
	}
	render();
}

function render() {
	if (!state) {
		return;
	}
	if (current && !state.sessions.some(s => s.id === current!.id)) {
		// The session on screen left this instance (it ended, or its streamer stopped showing it
		// here): its ended page, with nothing of it left on screen.
		const { id, user } = current;
		closeApp();
		ended = id;
		endedBy = user.id;
		if (picked === id) {
			picked = undefined;
		}
	}
	const v = choose(state, { current: current?.id, picked, ended, endedBy });
	switchBtn.hidden = !(state.sessions.length > 1 && v.kind === 'session');
	reportBtn.hidden = v.kind !== 'session';
	stopBtn.hidden = !(v.kind === 'session' && v.session.mine);
	barTitle.textContent = v.kind === 'session' ? `${v.session.user.name} · ${v.session.title}` : '';
	switch (v.kind) {
		case 'session':
			ended = undefined;
			endedBy = undefined;
			void openSession(v.session);
			return;
		case 'ended': {
			closeApp();
			setView('ended', ended || '');
			let more: Node | string = 'When someone here shares their code again, it appears in this window.';
			if (v.next) {
				const b = el('button', { class: 'cs-btn cs-act-next', type: 'button' }, 'Watch another stream');
				b.addEventListener('click', () => { ended = undefined; endedBy = undefined; render(); });
				more = b;
			}
			showGone(root, [more]);
			return;
		}
		case 'picker':
			closeApp();
			setView('picker');
			root.replaceChildren(el('div', { class: 'cs-message cs-picker' },
				el('h1', {}, 'Who do you want to watch?'),
				el('p', {}, `${v.sessions.length} people are sharing their code in this Activity.`),
				el('ul', { class: 'cs-picker-list' }, ...v.sessions.map(s => {
					const b = el('button', { class: 'cs-btn cs-picker-item', type: 'button', 'data-session': s.id },
						el('strong', {}, s.user.name), el('span', {}, ` · ${s.title}`), s.mine ? el('em', {}, ' (you)') : null);
					b.addEventListener('click', () => { picked = s.id; render(); });
					return el('li', {}, b);
				}))));
			document.title = 'codeshow — choose a stream';
			return;
		case 'waiting':
			closeApp();
			setView('waiting');
			if (v.binding) {
				show('Showing your code here…', ['Your live session is being shown to everyone in this Activity.']);
			} else if (v.streamer) {
				show('Share your code here', [
					el('span', {}, 'In Neovim, run ', el('code', {}, ':Codeshow discord'), '.'),
					`Everyone in this Activity sees your code as you work. You're signed in as ${me.name}.`,
				]);
			} else {
				show('Waiting for the streamer…', [
					'When someone here shares their code, it appears in this window.',
					el('span', {}, 'Streaming yourself? Install codeshow and run ', el('code', {}, ':Codeshow discord'), ' in Neovim.'),
				]);
			}
			return;
	}
}

async function onState(st: InstanceState) {
	state = st;
	for (const id of toBind(st)) {
		if (binding.has(id)) {
			continue;
		}
		binding.add(id);
		try {
			state = await api.bind(id); // our own live session: show it here
		} catch (err: any) {
			binding.delete(id);
			if (err instanceof ApiError && err.status === 403) {
				show('Not in this Activity', ['Discord says you are not in this Activity. Close it and open it again.'], true);
				return;
			}
		}
	}
	render();
}

switchBtn.addEventListener('click', () => {
	// Nothing picked and nothing on screen: with several sessions, choose() shows the picker.
	picked = undefined;
	closeApp();
	setView('picker');
	render();
});

stopBtn.addEventListener('click', async () => {
	if (!current) {
		return;
	}
	try {
		state = await api.unbind(current.id);
		binding.add(current.id); // do not bind it again on our own
		closeApp();
		render();
	} catch { /* the next state shows what happened */ }
});

reportBtn.addEventListener('click', () => {
	if (!current) {
		return;
	}
	const target = current;
	const reason = el('select', { class: 'cs-report-reason', 'aria-label': 'Reason' },
		...[['secrets', 'Leaked secrets or personal data'], ['malware', 'Malware'], ['illegal', 'Illegal content'],
			['harassment', 'Harassment'], ['copyright', 'Copyright'], ['other', 'Something else']]
			.map(([v, t]) => el('option', { value: v }, t)));
	const details = el('textarea', { class: 'cs-report-details', rows: '3', maxlength: '2000', 'aria-label': 'Details', placeholder: 'What is wrong? (optional)' });
	const send = el('button', { class: 'cs-btn cs-report-send', type: 'button' }, 'Send report');
	const cancel = el('button', { class: 'cs-btn', type: 'button' }, 'Cancel');
	const note = el('p', { class: 'cs-report-note', role: 'status' });
	const box = el('div', { class: 'cs-report', role: 'dialog', 'aria-label': 'Report this session' },
		el('h2', {}, `Report ${target.user.name}'s session`), reason, details, el('div', { class: 'cs-report-actions' }, send, cancel), note);
	cancel.addEventListener('click', () => box.remove());
	send.addEventListener('click', async () => {
		send.disabled = true;
		try {
			await api.report(target.id, reason.value, details.value);
			note.textContent = 'Thanks. The server operator will look at it.';
			setTimeout(() => box.remove(), 2000);
		} catch (err: any) {
			note.textContent = `Could not send the report: ${err?.message || err}`;
			send.disabled = false;
		}
	});
	document.body.append(box);
});

// ---- start --------------------------------------------------------------------------------------------

async function main() {
	setView('connecting');
	const q = new URLSearchParams(location.search);
	if (!q.has('frame_id') || !q.has('instance_id')) {
		show('Open this from Discord', ['This is the codeshow Discord Activity. Start it from the Activities menu of a voice channel.']);
		setView('not-in-discord');
		return;
	}
	if (!globalThis.crypto || !crypto.subtle) {
		show('Cannot verify this page', ['The browser cannot check hashes here.'], true);
		return;
	}
	show('Connecting to Discord…', []);
	const cfg = await api.config();
	clientIdOf = cfg.application_id;
	commentBase = viewerBase(cfg.viewer);
	sdk = new DiscordSDK(cfg.application_id, { disableConsoleLogOverride: true });
	instanceId = sdk.instanceId;
	await sdk.ready();
	show('Signing in…', []);
	try {
		await signIn(cfg.application_id);
	} catch (err: any) {
		const msg = err instanceof ApiError ? err.message : (err?.message || 'Discord did not sign you in.');
		show('Could not sign in', [msg, 'Close the Activity and open it again.'], true);
		setView('error');
		return;
	}
	api.reauth = reauth;
	const watcher = new InstanceWatcher(api, st => void onState(st), err => {
		if (err instanceof ApiError && err.status === 403) {
			show('Not in this Activity', ['Discord says you are not in this Activity. Close it and open it again.'], true);
			setView('error');
		} else if (err instanceof ApiError && err.status === 401) {
			void reauth().then(() => void watcher.run()).catch(() => {
				show('Signed out', ['Close the Activity and open it again.'], true);
				setView('error');
			});
		}
	});
	(window as any).__csActivity = { watcher, get polling() { return watcher.polling || !!app?.live?.polling; } };
	void watcher.run();
}

main().catch(err => {
	show('codeshow failed to start', [String(err?.message || err)], true);
	setView('error');
});
