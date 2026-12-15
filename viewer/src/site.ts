// site.json helpers (no DOM; unit-tested).
//
// A static export may put the viewer in a sub-folder (GitHub Pages: the landing page owns the site
// root, the viewer lives in view/) while snapshots/ and live/ stay at the site root. Its site.json
// then says {"data": "../"}: where snapshots/ and live/ are, relative to the viewer page.

// dataBase resolves site.data against the viewer page's folder. Only a relative path made of "../"
// and "./" steps is accepted (no scheme, host, query or other names), and the result must stay on
// the page's origin; anything else falls back to the page's own folder.
export function dataBase(data: unknown, base: URL): URL {
	if (typeof data !== 'string' || !/^(\.\.?\/)+$/.test(data)) {
		return base;
	}
	try {
		const u = new URL(data, base);
		return u.origin === base.origin ? u : base;
	} catch {
		return base;
	}
}
