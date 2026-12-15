// Tiny DOM helper. Text is only ever set through textContent / text nodes, never as HTML:
// file names, titles and contents come from the streamer.

type Child = Node | string | null | undefined | false;

export function el<K extends keyof HTMLElementTagNameMap>(
	tag: K,
	attrs: Record<string, string | boolean | undefined> = {},
	...children: Child[]
): HTMLElementTagNameMap[K] {
	const e = document.createElement(tag);
	for (const [k, v] of Object.entries(attrs)) {
		if (v === undefined || v === false) {
			continue;
		}
		e.setAttribute(k, v === true ? '' : v);
	}
	for (const c of children) {
		if (c === null || c === undefined || c === false) {
			continue;
		}
		e.append(typeof c === 'string' ? document.createTextNode(c) : c);
	}
	return e;
}

const SVG_NS = 'http://www.w3.org/2000/svg';

/** A small inline icon from a fixed set of path strings (never from data). */
export function icon(name: keyof typeof ICONS, cls = 'cs-icon'): SVGSVGElement {
	const s = document.createElementNS(SVG_NS, 'svg');
	s.setAttribute('viewBox', '0 0 16 16');
	s.setAttribute('aria-hidden', 'true');
	s.setAttribute('class', cls);
	const p = document.createElementNS(SVG_NS, 'path');
	p.setAttribute('d', ICONS[name]);
	s.append(p);
	return s;
}

export const ICONS = {
	menu: 'M2 3.5h12v1.5H2zm0 3.75h12v1.5H2zM2 11h12v1.5H2z',
	close: 'M4.3 3.2 8 6.9l3.7-3.7 1.1 1.1L9.1 8l3.7 3.7-1.1 1.1L8 9.1l-3.7 3.7-1.1-1.1L6.9 8 3.2 4.3z',
	chevron: 'M6 3.5 10.5 8 6 12.5 4.9 11.4 8.3 8 4.9 4.6z',
	file: 'M4 1.5h5l3.5 3.5v9.5h-8.5zm1 1v11h6.5V5.5h-3v-3z',
	folder: 'M1.5 3h4.8l1.5 1.5h6.7v9H1.5z',
	search: 'M6.8 2a4.8 4.8 0 0 1 3.9 7.6l3.6 3.6-1.1 1.1-3.6-3.6A4.8 4.8 0 1 1 6.8 2zm0 1.5a3.3 3.3 0 1 0 0 6.6 3.3 3.3 0 0 0 0-6.6z',
	wrap: 'M2 3h12v1.5H2zm0 4h10a2.5 2.5 0 0 1 0 5H9.5v1.8L6.8 11.5l2.7-2.3v1.3H12a1 1 0 0 0 0-2H2zm0 4h3.5v1.5H2z',
	pin: 'M9.8 1.5 14.5 6.2l-1.1 1.1-.9-.4-2.6 2.6.3 2.6-1.1 1.1-2.6-2.6-3.3 3.3-1-1 3.3-3.3-2.6-2.6 1.1-1.1 2.6.3 2.6-2.6-.4-.9z',
	eye: 'M8 3.5c3.2 0 5.6 2.4 6.5 4.5-.9 2.1-3.3 4.5-6.5 4.5S2.4 10.1 1.5 8C2.4 5.9 4.8 3.5 8 3.5zm0 2a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5z',
	comment: 'M2 2.5h12v8.5H8.2L4.5 14v-3H2zm1.5 1.5v5.5h2.5v1.6l1.8-1.6h4.7V4z',
	compass: 'M8 1.5a6.5 6.5 0 1 1 0 13 6.5 6.5 0 0 1 0-13zm0 1.5a5 5 0 1 0 0 10A5 5 0 0 0 8 3zm2.8 2.2-1.6 4-4 1.6 1.6-4z',
};

/**
 * Scrolls `container` (only) so that `child` is visible. Unlike Element.scrollIntoView, it never
 * scrolls the page or, when the viewer is embedded in an iframe, the page around it.
 */
export function revealIn(container: HTMLElement, child: HTMLElement | null | undefined) {
	if (!child) {
		return;
	}
	const c = container.getBoundingClientRect();
	const r = child.getBoundingClientRect();
	if (r.top < c.top) {
		container.scrollTop -= c.top - r.top;
	} else if (r.bottom > c.bottom) {
		container.scrollTop += Math.min(r.bottom - c.bottom, r.top - c.top);
	}
	if (r.left < c.left) {
		container.scrollLeft -= c.left - r.left;
	} else if (r.right > c.right) {
		container.scrollLeft += Math.min(r.right - c.right, r.left - c.left);
	}
}
