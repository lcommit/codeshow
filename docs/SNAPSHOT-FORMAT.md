# Snapshot format (v1)

A snapshot is a folder of static files, so it can live on GitHub Pages forever.

```
snapshots/<id>/manifest.json        id = sha256(bytes of manifest.json), 64 lowercase hex
snapshots/<id>/blobs/<sha256>       one file per distinct content; name = sha256(bytes)
```

`snapshots/` sits next to the viewer's `index.html` (the viewer looks for
`new URL('snapshots/', <page folder>)`), unless the viewer's `site.json` says otherwise:
`{"data": "../"}` means one folder up. `codeshow publish` puts the viewer in `view/` with that
`site.json`, so on Pages the snapshots are at `https://HOST/codeshow/snapshots/…` and the viewer
at `https://HOST/codeshow/view/`.

## manifest.json

```json
{"version":1,"title":"codeshow","started":"2026-12-14T09:00:00Z","ended":"2026-12-14T11:00:00Z",
 "files":[{"path":"README.md","sha256":"…","size":123},{"path":"cmd/codeshow/main.go","sha256":"…","size":456}]}
```

- `version` must be `1`.
- `files` sorted by `path` (byte order), each path unique, relative, `/`-separated, no empty, `.`
  or `..` segments, no backslash or NUL. Folders are implied by paths (no empty folders).
- `size` is the blob length in bytes; `sha256` is the blob name.
- `title`, `started`, `ended` (RFC 3339 UTC) are informational. `ended` (else `started`) is used
  as every file's mtime.
- Producers write it in one deterministic form (keys in the order above, no whitespace, no
  trailing newline; Go: `encoding/json` with `SetEscapeHTML(false)`, trailing newline trimmed).
  The viewer never re-serialises: it hashes the bytes it received, so any producer bug can only
  cause a mismatch error, never a silent change.

## Viewer link

`https://HOST/codeshow/view/#s=<id>` on Pages, `https://SERVER/#s=<id>` on a codeshow server
(frozen). The hash part never reaches the server. On Pages, `https://HOST/codeshow/#s=<id>` (the
layout before the landing page) still works: the root page forwards it to `view/`.

## Verification in the viewer

1. The viewer fetches `manifest.json`, checks `sha256 == id` with WebCrypto, and shows an error
   page instead of the files on mismatch.
2. It validates every entry (the rules above) before it builds the file tree.
3. Every blob is checked against its name before the file is shown; on a mismatch the tab shows
   "Verification failed" and none of the file's bytes are rendered.
4. Live sessions: each manifest named by `live.json` is loaded and checked the same way; an
   update that fails is not shown (the last verified version stays, with an error banner).
