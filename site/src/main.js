// codeshow landing page: tabs, copy buttons, the Neovim mock, the lazily loaded viewer demo.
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
		const text = b.parentElement.querySelector('code').textContent;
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
