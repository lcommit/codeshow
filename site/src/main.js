// codeshow landing page: the step-by-step guide, tabs, copy buttons, the Neovim mock, the lazily loaded viewer demo.
// No framework, no requests to other sites.

const reduce = matchMedia('(prefers-reduced-motion: reduce)');

// Old viewer links (#s=…, #live=…) are forwarded to view/ by the inline script in <head>.

// ---- tabs (WAI-ARIA tabs: arrows, Home, End; roving tabindex) ----------------------------------
for (const box of document.querySelectorAll('[data-tabs]')) {
	const tabs = [...box.querySelectorAll('[role="tab"]')];
	const select = (tab, focus) => {
		for (const t of tabs) {
			const on = t === tab;
			t.setAttribute('aria-selected', String(on));
			t.tabIndex = on ? 0 : -1;
			document.getElementById(t.getAttribute('aria-controls')).hidden = !on;
		}
		if (focus) {
			tab.focus();
		}
	};
	for (const t of tabs) {
		t.addEventListener('click', () => select(t, false));
		t.addEventListener('keydown', e => {
			const i = tabs.indexOf(t);
			const next = { ArrowRight: i + 1, ArrowDown: i + 1, ArrowLeft: i - 1, ArrowUp: i - 1, Home: 0, End: tabs.length - 1 }[e.key];
			if (next === undefined) {
				return;
			}
			e.preventDefault();
			select(tabs[(next + tabs.length) % tabs.length], true);
		});
	}
}

// ---- copy buttons --------------------------------------------------------------------------------
for (const b of document.querySelectorAll('.copy')) {
	b.addEventListener('click', async () => {
		const text = b.dataset.copy ?? b.parentElement.querySelector('code').textContent;
		try {
			await navigator.clipboard.writeText(text);
			b.textContent = 'Copied';
		} catch {
			const r = document.createRange();
			r.selectNodeContents(b.parentElement.querySelector('code'));
			getSelection().removeAllRanges();
			getSelection().addRange(r);
			b.textContent = 'Selected';
		}
		b.dataset.done = '';
		setTimeout(() => { b.textContent = 'Copy'; delete b.dataset.done; }, 1800);
	});
}

// ---- the Neovim mock: ":Codeshow start" → live, link copied ----------------------------------------
// The HTML is the final frame (also what reduced-motion and no-JS visitors see).
const term = document.getElementById('term');
if (term) {
	const typed = term.querySelector('.typed');
	const replay = term.querySelector('.replay');
	const full = typed.textContent;
	// Then live typing: an edit in Neovim, and the same line in the viewer strip a moment later.
	const [edit, mirror] = term.querySelectorAll('.live-typed');
	const mode = term.querySelector('.mode');
	const edited = edit.textContent;
	let timers = [];
	const later = (ms, fn) => timers.push(setTimeout(fn, ms));
	const finish = () => {
		timers.forEach(clearTimeout);
		timers = [];
		typed.textContent = full;
		term.dataset.state = 'done';
		edit.textContent = mirror.textContent = edited;
		mode.textContent = 'NORMAL';
		delete term.dataset.edit;
	};
	const play = () => {
		if (reduce.matches) {
			finish();
			return;
		}
		timers.forEach(clearTimeout);
		timers = [];
		typed.textContent = '';
		edit.textContent = mirror.textContent = '';
		mode.textContent = 'NORMAL';
		delete term.dataset.edit;
		term.dataset.state = 'typing';
		let t = 900;
		for (let i = 1; i <= full.length; i++) {
			later(t, () => { typed.textContent = full.slice(0, i); });
			t += 75 + (i % 3) * 20;
		}
		later(t + 350, () => { term.dataset.state = 'live'; });
		later(t + 3200, () => { term.dataset.state = 'done'; });
		t += 3800;
		later(t, () => { term.dataset.edit = 'typing'; mode.textContent = 'INSERT'; });
		for (let i = 1; i <= edited.length; i++) {
			t += 110 + (i % 4) * 25;
			later(t, () => { edit.textContent = edited.slice(0, i); });
			later(t + 90, () => { mirror.textContent = edited.slice(0, i); });
		}
		later(t + 900, () => { mode.textContent = 'NORMAL'; delete term.dataset.edit; });
	};
	// With reduced motion there is nothing to replay: the final frame is all there is.
	replay.hidden = reduce.matches;
	replay.addEventListener('click', play);
	reduce.addEventListener('change', () => { replay.hidden = reduce.matches; if (reduce.matches) { finish(); } });
	play();
}

// ---- the embedded viewers: each loads when scrolled into view (after the page itself), or on click --
function lazyFrame(demo, button, title) {
	let loaded = false;
	const load = focus => {
		if (loaded) {
			return;
		}
		loaded = true;
		const f = document.createElement('iframe');
		f.src = demo.dataset.src;
		f.title = title;
		f.setAttribute('referrerpolicy', 'no-referrer');
		demo.replaceChildren(f);
		demo.dataset.loaded = '';
		if (focus) {
			f.focus(); // the button that had focus is gone: keep keyboard users where they were
		}
	};
	button.addEventListener('click', () => load(true));
	const watch = () => {
		if (!('IntersectionObserver' in window)) {
			return;
		}
		const io = new IntersectionObserver(entries => {
			if (entries.some(e => e.isIntersecting)) {
				io.disconnect();
				load(false);
			}
		}, { rootMargin: '150px 0px' });
		io.observe(demo);
	};
	if (document.readyState === 'complete') {
		watch();
	} else {
		addEventListener('load', watch, { once: true });
	}
}
const demo = document.getElementById('demo');
if (demo) {
	lazyFrame(demo, document.getElementById('demo-load'), 'codeshow viewer showing the sample snapshot');
}
const cdemo = document.getElementById('cdemo');
if (cdemo) {
	lazyFrame(cdemo, document.getElementById('cdemo-load'), 'codeshow viewer showing a comment link on the sample snapshot');
}

// ---- the guide: one step at a time, with only the instructions that fit the reader's answers -----
// Without JavaScript every step and every branch is shown (the HTML); this hides the rest.
const guide = document.getElementById('guide');
if (guide) {
	const steps = [...guide.querySelectorAll('.steps > .step')];
	const head = guide.querySelector('.guide-head');
	const nav = guide.querySelector('.guide-nav');
	const progress = document.getElementById('guide-progress');
	const dots = guide.querySelector('.guide-dots');
	const back = document.getElementById('guide-back');
	const next = document.getElementById('guide-next');
	const last = steps.at(-1).dataset.n;
	const KEY = 'codeshow-guide';
	const load = () => { try { return JSON.parse(sessionStorage.getItem(KEY)) || {}; } catch { return {}; } };
	const save = () => { try { sessionStorage.setItem(KEY, JSON.stringify(state)); } catch { } };
	const ua = navigator.userAgent;
	const detectOs = () => /Fedora/i.test(ua) ? 'dnf' : /Ubuntu|Debian/i.test(ua) ? 'apt' : /Windows/.test(ua) ? 'other'
		: /iPhone|iPad|Android/.test(ua) ? 'mac' : /Macintosh|Mac OS X/.test(ua) ? 'mac' : /Linux|X11/.test(ua) ? 'apt' : 'mac';
	const state = { step: 0, os: detectOs(), setup: '', ...load() };
	const choices = [...guide.querySelectorAll('[data-choice]')];
	// an answer that is not offered on this build (e.g. "hosted") is dropped
	for (const fs of choices) {
		const name = fs.dataset.choice;
		if (state[name] && !fs.querySelector(`input[value="${CSS.escape(state[name])}"]`)) {
			state[name] = name === 'os' ? detectOs() : '';
		}
	}
	state.step = Math.min(Math.max(0, Number(state.step) || 0), steps.length - 1);

	for (const s of steps) {
		dots.append(document.createElement('i'));
	}
	const render = () => {
		steps.forEach((s, i) => { s.hidden = i !== state.step; });
		[...dots.children].forEach((d, i) => { d.className = i < state.step ? 'done' : i === state.step ? 'on' : ''; });
		progress.textContent = `Step ${steps[state.step].dataset.n} of ${last}: ${steps[state.step].querySelector('h3').textContent}`;
		back.hidden = state.step === 0;
		next.hidden = state.step === steps.length - 1;
		if (!next.hidden) {
			next.textContent = `Next: ${steps[state.step + 1].querySelector('h3').textContent}`;
		}
		for (const fs of choices) {
			const v = state[fs.dataset.choice];
			for (const r of fs.querySelectorAll('input')) {
				r.checked = r.value === v;
			}
		}
		for (const b of guide.querySelectorAll('.branch[data-when]')) {
			const [k, v] = b.dataset.when.split('=');
			b.hidden = state[k] !== v;
		}
		// What comes after the server and key (what to share) once a setup is chosen.
		for (const a of guide.querySelectorAll('.after')) {
			a.hidden = !state.setup;
		}
		save();
	};
	const go = (i, { focus = true, hash = true } = {}) => {
		state.step = Math.min(Math.max(0, i), steps.length - 1);
		render();
		if (hash) {
			history.replaceState(null, '', `#${steps[state.step].id}`);
		}
		if (focus) {
			steps[state.step].querySelector('h3').focus({ preventScroll: true });
			// below the sticky header (#guide has a scroll-margin-top for it)
			const top = guide.getBoundingClientRect().top - (document.querySelector('.nav')?.offsetHeight || 0);
			if (top < 0 || top > innerHeight * 0.6) {
				guide.scrollIntoView({ block: 'start', behavior: reduce.matches ? 'auto' : 'smooth' });
			}
		}
	};
	for (const fs of choices) {
		fs.hidden = false;
		fs.addEventListener('change', e => { state[fs.dataset.choice] = e.target.value; render(); });
	}
	back.addEventListener('click', () => go(state.step - 1));
	next.addEventListener('click', () => go(state.step + 1));
	document.getElementById('guide-restart').addEventListener('click', () => {
		try { sessionStorage.removeItem(KEY); } catch { }
		Object.assign(state, { step: 0, os: detectOs(), setup: '' });
		go(0);
	});
	// Deep links (#install, #setup, #share, #go-live, #find-link, #archive, #unshare) open that step.
	// The page scrolls smoothly (CSS); a deep link should land at once, also after fonts and the hero
	// have settled (on load), unless the reader has scrolled meanwhile.
	const jump = el => {
		const html = document.documentElement;
		html.style.scrollBehavior = 'auto';
		el.scrollIntoView({ block: 'start' });
		html.style.scrollBehavior = '';
	};
	const fromHash = focus => {
		const i = steps.findIndex(s => `#${s.id}` === location.hash);
		if (i >= 0) {
			go(i, { focus: false, hash: false });
			jump(steps[i]);
			if (focus) {
				steps[i].querySelector('h3').focus({ preventScroll: true });
			}
		}
		return i >= 0;
	};
	addEventListener('hashchange', () => fromHash(true));
	guide.classList.add('guide-on');
	head.hidden = nav.hidden = false;
	render();
	if (fromHash(false) && document.readyState !== 'complete') {
		let moved = false;
		const mark = () => { moved = true; };
		for (const ev of ['wheel', 'touchmove', 'keydown']) {
			addEventListener(ev, mark, { once: true, passive: true });
		}
		addEventListener('load', () => { if (!moved) { jump(steps[state.step]); } }, { once: true });
	}
}
