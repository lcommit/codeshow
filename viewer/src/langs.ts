// Syntax highlighting: language packs are separate chunks, loaded on first use.

import type { Extension } from '@codemirror/state';

type Loader = () => Promise<Extension>;

const legacy = async (load: () => Promise<any>, name: string): Promise<Extension> => {
	const [{ StreamLanguage }, mod] = await Promise.all([import('@codemirror/language'), load()]);
	return StreamLanguage.define(mod[name]);
};

const L: Record<string, Loader> = {
	js: () => import('@codemirror/lang-javascript').then(m => m.javascript()),
	jsx: () => import('@codemirror/lang-javascript').then(m => m.javascript({ jsx: true })),
	ts: () => import('@codemirror/lang-javascript').then(m => m.javascript({ typescript: true })),
	tsx: () => import('@codemirror/lang-javascript').then(m => m.javascript({ typescript: true, jsx: true })),
	python: () => import('@codemirror/lang-python').then(m => m.python()),
	go: () => import('@codemirror/lang-go').then(m => m.go()),
	// C/C++/Java/Rust/SQL use the small legacy (stream) modes: the lezer grammars are 50–100 KB each.
	rust: () => legacy(() => import('@codemirror/legacy-modes/mode/rust'), 'rust'),
	c: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'c'),
	cpp: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'cpp'),
	objc: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'objectiveC'),
	java: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'java'),
	json: () => import('@codemirror/lang-json').then(m => m.json()),
	markdown: () => import('@codemirror/lang-markdown').then(m => m.markdown()),
	html: () => import('@codemirror/lang-html').then(m => m.html()),
	css: () => import('@codemirror/lang-css').then(m => m.css()),
	yaml: () => import('@codemirror/lang-yaml').then(m => m.yaml()),
	xml: () => import('@codemirror/lang-xml').then(m => m.xml()),
	sql: () => legacy(() => import('@codemirror/legacy-modes/mode/sql'), 'standardSQL'),
	lua: () => legacy(() => import('@codemirror/legacy-modes/mode/lua'), 'lua'),
	shell: () => legacy(() => import('@codemirror/legacy-modes/mode/shell'), 'shell'),
	toml: () => legacy(() => import('@codemirror/legacy-modes/mode/toml'), 'toml'),
	ruby: () => legacy(() => import('@codemirror/legacy-modes/mode/ruby'), 'ruby'),
	dockerfile: () => legacy(() => import('@codemirror/legacy-modes/mode/dockerfile'), 'dockerFile'),
	swift: () => legacy(() => import('@codemirror/legacy-modes/mode/swift'), 'swift'),
	kotlin: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'kotlin'),
	csharp: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'csharp'),
	scala: () => legacy(() => import('@codemirror/legacy-modes/mode/clike'), 'scala'),
	diff: () => legacy(() => import('@codemirror/legacy-modes/mode/diff'), 'diff'),
	properties: () => legacy(() => import('@codemirror/legacy-modes/mode/properties'), 'properties'),
	perl: () => legacy(() => import('@codemirror/legacy-modes/mode/perl'), 'perl'),
	r: () => legacy(() => import('@codemirror/legacy-modes/mode/r'), 'r'),
	haskell: () => legacy(() => import('@codemirror/legacy-modes/mode/haskell'), 'haskell'),
	elixir: () => legacy(() => import('@codemirror/legacy-modes/mode/ruby'), 'ruby'),
	erlang: () => legacy(() => import('@codemirror/legacy-modes/mode/erlang'), 'erlang'),
	clojure: () => legacy(() => import('@codemirror/legacy-modes/mode/clojure'), 'clojure'),
	protobuf: () => legacy(() => import('@codemirror/legacy-modes/mode/protobuf'), 'protobuf'),
	cmake: () => legacy(() => import('@codemirror/legacy-modes/mode/cmake'), 'cmake'),
	nginx: () => legacy(() => import('@codemirror/legacy-modes/mode/nginx'), 'nginx'),
	powershell: () => legacy(() => import('@codemirror/legacy-modes/mode/powershell'), 'powerShell'),
	zig: () => legacy(() => import('@codemirror/legacy-modes/mode/rust'), 'rust'), // close enough for highlighting
};

const BY_EXT: Record<string, string> = {
	js: 'js', mjs: 'js', cjs: 'js', jsx: 'jsx', ts: 'ts', mts: 'ts', cts: 'ts', tsx: 'tsx',
	py: 'python', pyi: 'python', go: 'go', rs: 'rust', zig: 'zig',
	c: 'c', h: 'cpp', cc: 'cpp', cpp: 'cpp', cxx: 'cpp', hpp: 'cpp', hh: 'cpp', hxx: 'cpp', ino: 'cpp', m: 'objc', mm: 'objc',
	java: 'java', kt: 'kotlin', kts: 'kotlin', cs: 'csharp', scala: 'scala', sc: 'scala',
	json: 'json', jsonc: 'json', json5: 'json', webmanifest: 'json',
	md: 'markdown', markdown: 'markdown', mdx: 'markdown',
	html: 'html', htm: 'html', vue: 'html', svelte: 'html',
	css: 'css', scss: 'css', less: 'css',
	yml: 'yaml', yaml: 'yaml', xml: 'xml', svg: 'xml', plist: 'xml', xsd: 'xml',
	sql: 'sql', lua: 'lua', sh: 'shell', bash: 'shell', zsh: 'shell', fish: 'shell', ksh: 'shell',
	toml: 'toml', rb: 'ruby', rake: 'ruby', gemspec: 'ruby', swift: 'swift',
	diff: 'diff', patch: 'diff', ini: 'properties', cfg: 'properties', conf: 'properties', properties: 'properties',
	pl: 'perl', pm: 'perl', r: 'r', hs: 'haskell', ex: 'elixir', exs: 'elixir', erl: 'erlang', hrl: 'erlang',
	clj: 'clojure', cljs: 'clojure', edn: 'clojure', proto: 'protobuf', cmake: 'cmake', ps1: 'powershell',
};

const BY_NAME: Record<string, string> = {
	dockerfile: 'dockerfile', containerfile: 'dockerfile', makefile: 'shell', gnumakefile: 'shell',
	'cmakelists.txt': 'cmake', gemfile: 'ruby', rakefile: 'ruby', 'go.mod': 'go', 'go.sum': 'properties',
	'.bashrc': 'shell', '.zshrc': 'shell', '.profile': 'shell', 'nginx.conf': 'nginx',
	'cargo.lock': 'toml', 'pipfile': 'toml',
};

/** The language id for a file path, or undefined for plain text. */
export function languageOf(path: string): string | undefined {
	const base = path.slice(path.lastIndexOf('/') + 1).toLowerCase();
	if (BY_NAME[base]) {
		return BY_NAME[base];
	}
	if (base.startsWith('dockerfile.') || base.endsWith('.dockerfile')) {
		return 'dockerfile';
	}
	const dot = base.lastIndexOf('.');
	return dot > 0 || (dot === 0 && base.length > 1) ? BY_EXT[base.slice(dot + 1)] : undefined;
}

const cache = new Map<string, Promise<Extension>>();

/** Loads the language support for `path` (cached). Resolves to [] for plain text or on failure. */
export function loadLanguage(path: string): Promise<Extension> {
	const id = languageOf(path);
	if (!id || !L[id]) {
		return Promise.resolve([]);
	}
	let p = cache.get(id);
	if (!p) {
		p = L[id]().catch(err => {
			console.warn(`codeshow: could not load ${id} highlighting`, err);
			cache.delete(id);
			return [];
		});
		cache.set(id, p);
	}
	return p;
}
