// Package viewer exposes the built viewer bundle (viewer/dist, from `node viewer/build.mjs`) to the
// Go server when the binary is built with `-tags embedviewer`. Without the tag, Embedded is nil
// and the server serves the bundle from --viewer-dir instead.
package viewer

import "io/fs"

// Embedded is the viewer bundle (index.html at its root), or nil.
var Embedded fs.FS
