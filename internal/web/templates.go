package web

import (
	"fmt"
	"html/template"
	"strings"
	"time"
)

const styleCSS = `
:root{color-scheme:light dark;--fg:#1f2328;--bg:#ffffff;--mut:#59636e;--line:#d1d9e0;--box:#f6f8fa;--acc:#0969da;--bad:#cf222e;--ok:#1a7f37}
@media (prefers-color-scheme:dark){:root{--fg:#e6edf3;--bg:#0d1117;--mut:#9198a1;--line:#3d444d;--box:#151b23;--acc:#4493f8;--bad:#f85149;--ok:#3fb950}}
*{box-sizing:border-box}body{margin:0;font:15px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:var(--fg);background:var(--bg)}
header,main,footer{max-width:980px;margin:0 auto;padding:0 20px}
header{display:flex;align-items:center;gap:16px;padding-top:14px;padding-bottom:14px;border-bottom:1px solid var(--line)}
header .brand{font-weight:700;font-size:18px;color:var(--fg);text-decoration:none;margin-right:auto}
header a{color:var(--fg)}header form{margin:0}
main{padding-top:20px;padding-bottom:40px}h1{font-size:24px;margin:8px 0 16px}h2{font-size:18px;margin:28px 0 10px}
a{color:var(--acc)}code,pre{font:13px/1.45 ui-monospace,SFMono-Regular,Menlo,monospace}
pre{background:var(--box);border:1px solid var(--line);border-radius:6px;padding:12px;overflow:auto}
.secret{display:block;font-size:15px;padding:12px;border:2px dashed var(--acc);border-radius:6px;word-break:break-all;background:var(--box)}
table{border-collapse:collapse;width:100%;font-size:14px}th,td{text-align:left;padding:6px 8px;border-bottom:1px solid var(--line);vertical-align:top}
th{color:var(--mut);font-weight:600}td form{display:inline}
.box{border:1px solid var(--line);border-radius:8px;padding:14px 16px;background:var(--box);margin:12px 0}
.flash{border-left:4px solid var(--ok)}.error{border-left:4px solid var(--bad)}
button,.button{font:inherit;font-size:14px;padding:5px 12px;border-radius:6px;border:1px solid var(--line);background:var(--bg);color:var(--fg);cursor:pointer;text-decoration:none;display:inline-block}
button.primary,.button.primary{background:var(--acc);border-color:var(--acc);color:#fff}button.danger{color:var(--bad);border-color:var(--bad)}
input[type=text],input[type=email],input[type=number],select,textarea{font:inherit;padding:5px 8px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg)}
textarea{width:100%;min-height:90px}label{margin-right:12px}.mut{color:var(--mut)}.state-live{color:var(--ok);font-weight:600}.state-taken{color:var(--bad);font-weight:600}
footer{border-top:1px solid var(--line);padding-top:12px;padding-bottom:24px;color:var(--mut);font-size:13px}footer a{color:var(--mut)}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center}.mt{margin-top:8px}.mb0{margin-bottom:0}.w6{width:6em}.w4{width:4em}
`

const layoutTmpl = `{{define "layout"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer"><title>{{.Title}} · codeshow</title><style>` + styleCSS + `</style></head>
<body><header>{{if .Lite}}<span class="brand">codeshow</span>{{else}}<a class="brand" href="{{u "home"}}">codeshow</a>
{{if .User}}<a href="{{u "dashboard"}}">Dashboard</a>{{if eq .User.Role "admin"}} <a href="{{u "admin"}}">Admin</a>{{end}}
<span class="mut">{{.User.Name}}</span>
<form method="post" action="{{u "signout"}}"><input type="hidden" name="csrf" value="{{.CSRF}}"><button>Sign out</button></form>
{{else}}<a href="{{u "signin"}}">Sign in</a>{{end}}{{end}}</header>
<main>{{if .Flash}}<div class="box flash" role="status">{{.Flash}}</div>{{end}}{{if .Error}}<div class="box error" role="alert">{{.Error}}</div>{{end}}
{{template "content" .}}</main>
<footer><a href="{{u "terms"}}">Terms &amp; acceptable use</a> · <a href="{{u "abuse"}}">Report abuse</a> · codeshow</footer>
</body></html>{{end}}`

var pageTmpls = map[string]string{
	"error": `{{define "content"}}<h1>{{.Title}}</h1><p><a href="{{u "home"}}">Home</a></p>{{end}}`,

	"home": `{{define "content"}}<h1>Show your code while you stream</h1>
<p>codeshow lets your stream's viewers browse the project you are working on, read-only, in their browser (a file tree, tabs and the code; it works on phones too).
It follows what you have open in Neovim; when you stop, the session becomes a frozen, content-addressed snapshot whose link keeps working.</p>
{{if .User}}<p><a class="button primary" href="{{u "dashboard"}}">Open your dashboard</a></p>
{{else}}<p><a class="button primary" href="{{u "signin"}}">{{if .Data.Signup}}Sign up or sign in{{else}}Sign in{{end}}</a></p>{{end}}
<h2>How it works</h2>
<ol><li>Create an access key in your dashboard.</li>
<li>Install the Neovim plugin and point it at <code>{{.Server}}</code> with your key.</li>
<li><code>:Codeshow start</code> prints the link for your viewers. <code>:Codeshow stop</code> freezes it.</li></ol>
<p class="mut">Secrets stay home: <code>.env*</code>, key files, gitignored files, binaries and anything containing a private key are never uploaded, and the server refuses them again.</p>{{end}}`,

	"signin": `{{define "content"}}<h1>Sign in</h1>
{{if .Data.Signup}}<p class="mut">New here? Signing in creates your account.</p>{{else}}<p class="mut">Only existing accounts can sign in here; the operator creates new ones.</p>{{end}}
{{if .Data.GitHub}}<p><a class="button primary" id="github" href="{{u "auth/github"}}">Continue with GitHub</a></p>{{end}}
{{if .Data.Email}}<form method="post" action="{{u "auth/email"}}" class="box"><input type="hidden" name="csrf" value="{{.CSRF}}">
<label for="email">Email me a sign-in link</label><div class="row"><input type="email" id="email" name="email" required maxlength="254" autocomplete="email" size="32">
<button class="primary" type="submit">Send link</button></div></form>{{end}}
{{if not (or .Data.GitHub .Data.Email)}}<div class="box">No sign-in method is configured on this server. The operator can create accounts and keys with <code>codeshow admin</code>.</div>{{end}}
<p class="mut">By signing in you accept the <a href="{{u "terms"}}">terms</a>.</p>{{end}}`,

	"email-sent": `{{define "content"}}<h1>Check your email</h1><p>If that address can sign in here, a sign-in link is on its way. It works once and expires in {{.Data}}.</p>{{end}}`,

	"verify": `{{define "content"}}<h1>Sign in</h1><form method="post" action="{{u "auth/email/verify"}}" class="box">
<input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="token" value="{{.Data.Token}}">
<p>Sign in as <strong>{{.Data.Who}}</strong>?</p><button class="primary" type="submit" id="confirm">Sign in</button></form>{{end}}`,

	"dashboard": `{{define "content"}}<h1>Dashboard</h1>
<div class="box"><strong>{{.User.Name}}</strong>{{if .User.GitHubLogin}} · GitHub <code>{{.User.GitHubLogin}}</code>{{end}}{{if .User.Email}} · {{.User.Email}}{{end}}{{if eq .User.Role "admin"}} · admin{{end}}<br>
Storage {{bytes .User.Storage}}{{if .Data.Limits.Storage}} of {{bytes .Data.Limits.Storage}}{{end}} ·
live sessions {{.User.LiveSessions}}{{if .Data.Limits.LiveSessions}} of {{.Data.Limits.LiveSessions}}{{end}} ·
active keys {{.User.Keys}}{{if .Data.Limits.Keys}} of {{.Data.Limits.Keys}}{{end}}</div>

<h2>Neovim setup</h2>
<pre>{ "lcommit/codeshow", opts = { server = "{{.Server}}" } }   -- lazy.nvim
-- key: put it in ~/.config/codeshow/key (chmod 600) or $CODESHOW_KEY</pre>

<h2>Access keys</h2>
<table id="keys"><tr><th>Name</th><th>Key</th><th>Scopes</th><th>Created</th><th>Last used</th><th>Expires</th><th>Status</th><th></th></tr>
{{range .Data.Keys}}<tr data-key="{{.Prefix}}"><td>{{.Name}}</td><td><code>{{.Prefix}}…</code></td><td>{{join .Scopes ", "}}</td><td>{{t .Created}}</td><td>{{tp .LastUsed}}</td><td>{{tp .Expires}}</td><td>{{.Status}}</td>
<td>{{if eq .Status "active"}}<form method="post" action="{{u (printf "dashboard/keys/%d/rotate" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button>Rotate</button></form>
<form method="post" action="{{u (printf "dashboard/keys/%d/revoke" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button class="danger">Revoke</button></form>{{end}}</td></tr>
{{else}}<tr><td colspan="8" class="mut">No keys yet.</td></tr>{{end}}</table>
<form method="post" action="{{u "dashboard/keys"}}" class="box" id="new-key"><input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="row"><label>Name <input type="text" name="name" maxlength="60" placeholder="laptop" required></label>
<label>Expires <select name="expires"><option value="0">never</option><option value="7">in 7 days</option><option value="30">in 30 days</option><option value="90" selected>in 90 days</option><option value="365">in a year</option></select></label></div>
<div class="row mt"><label><input type="checkbox" name="scope" value="push-live" checked> push-live <span class="mut">(stream from Neovim)</span></label>
<label><input type="checkbox" name="scope" value="read-private"> read-private <span class="mut">(read your sessions and usage via the API, no pushing)</span></label></div>
<p class="mb0"><button class="primary" type="submit">Create key</button> <span class="mut">The key is shown once; only a hash is stored.</span></p></form>

<h2>Sessions and snapshots</h2>
<table id="sessions"><tr><th>Title</th><th>Started</th><th>State</th><th>Files</th><th>Links</th><th></th></tr>
{{range .Data.Sessions}}<tr data-session="{{.ID}}"><td>{{.Title}}</td><td>{{t .Started}}</td>
<td>{{if eq .State "live"}}<span class="state-live">live</span>{{if .Throwaway}} <span class="mut">throwaway: deleted when it ends</span>{{end}}{{else if eq .State "taken down"}}<span class="state-taken">taken down</span> <span class="mut">({{.TakenDown}})</span>{{else}}ended{{end}}</td>
<td>{{if .Files}}{{.Files}} · {{bytes .Size}}{{end}}</td>
<td>{{if eq .State "live"}}<a href="{{.Live}}">live link</a>{{end}}{{if and .Frozen (ne .State "taken down")}}<a href="{{.Frozen}}">frozen snapshot</a> <code class="mut">{{short .Final}}</code>{{end}}</td>
<td>{{if eq .State "live"}}<form method="post" action="{{u (printf "dashboard/sessions/%s/end" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button>End</button></form>{{end}}
<form method="post" action="{{u (printf "dashboard/sessions/%s/delete" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button class="danger">Delete</button></form></td></tr>
{{else}}<tr><td colspan="6" class="mut">No sessions yet. <code>:Codeshow start</code> in Neovim creates one.</td></tr>{{end}}</table>
<p class="mut">Live and frozen links are public to anyone who has them (the ids are unguessable). Deleting a session deletes its snapshots; their links stop working.</p>

<h2>Delete account</h2><p><a class="button" href="{{u "dashboard/delete-account"}}">Delete my account…</a> <span class="mut">Removes all keys, sessions and snapshots.</span></p>{{end}}`,

	"key-created": `{{define "content"}}<h1>{{if .Data.Rotated}}Key rotated{{else}}Key created{{end}}</h1>
<div class="box"><p><strong>Copy this key now.</strong> It is shown only this once; codeshow stores just its hash.{{if .Data.Rotated}} The old key no longer works.{{end}}</p>
<code class="secret" id="new-key-token">{{.Data.Token}}</code>
<p>Name <strong>{{.Data.Key.Name}}</strong> · scopes {{join .Data.Key.Scopes ", "}} · expires {{tp .Data.Key.Expires}}</p></div>
<h2>Use it</h2><pre>mkdir -p ~/.config/codeshow && (umask 077; cat > ~/.config/codeshow/key)   # paste, Enter, Ctrl-D</pre>
<p>or set <code>CODESHOW_KEY</code> in the environment Neovim runs in. Then <code>:checkhealth codeshow</code>.</p>
<p><a class="button primary" href="{{u "dashboard"}}">Back to the dashboard</a></p>{{end}}`,

	"cli-authorize": `{{define "content"}}<h1>Create a key for codeshow on {{.Data.Name}}?</h1>
<div class="box"><p>The <code>codeshow</code> command on <strong>{{.Data.Name}}</strong> asked to sign in as <strong>{{.User.Name}}</strong>.
If you approve, a new key named <strong>codeshow on {{.Data.Name}}</strong> (scope push-live, no expiry) is created and handed straight to that command.
It is never shown here. You can revoke it from your dashboard at any time.</p>
<p class="mut">Only approve if you just ran <code>codeshow setup</code> or <code>codeshow login</code> yourself.</p>
<form method="post" action="{{u "cli/authorize"}}" class="row" id="cli-authorize"><input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="state" value="{{.Data.State}}"><input type="hidden" name="port" value="{{.Data.Port}}">
<input type="hidden" name="challenge" value="{{.Data.Challenge}}"><input type="hidden" name="name" value="{{.Data.Name}}">
<button class="primary" type="submit" name="action" value="approve" id="approve">Create the key</button>
<button type="submit" name="action" value="deny" id="deny">Cancel</button></form></div>{{end}}`,

	"delete-account": `{{define "content"}}<h1>Delete your account</h1>
<div class="box error"><p>This deletes <strong>{{.User.Name}}</strong>, all {{.User.Keys}} active keys, all {{.User.Sessions}} sessions and every frozen snapshot. Live and frozen links stop working. It cannot be undone.</p>
<form method="post" action="{{u "dashboard/delete-account"}}"><input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Type <code>{{.User.Name}}</code> to confirm: <input type="text" name="confirm" autocomplete="off" required></label>
<button class="danger" type="submit">Delete everything</button></form></div>{{end}}`,

	"admin": `{{define "content"}}<h1>Admin</h1>
<p class="mut">{{len .Data.Users}} accounts · {{.Data.Sessions}} sessions ({{.Data.Live}} live) · default storage {{if .Data.Limits.StoragePerAccount}}{{bytes .Data.Limits.StoragePerAccount}}{{else}}unlimited{{end}}, live sessions {{if .Data.Limits.LiveSessions}}{{.Data.Limits.LiveSessions}}{{else}}unlimited{{end}} per account</p>
<h2>Reports</h2>
<table id="reports"><tr><th>#</th><th>When</th><th>Target</th><th>Reason</th><th>Details</th><th>Contact</th><th></th></tr>
{{range .Data.Reports}}<tr><td>{{.ID}}</td><td>{{t .Created}}</td><td><code>{{.Target}}</code></td><td>{{.Reason}}</td><td>{{.Details}}</td><td>{{.Contact}}</td>
<td><form method="post" action="{{u "admin/takedown"}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="target" value="{{.Target}}"><input type="hidden" name="report" value="{{.ID}}"><input type="hidden" name="reason" value="{{.Reason}}"><button class="danger">Take down</button></form>
<form method="post" action="{{u (printf "admin/reports/%d/resolve" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button>Dismiss</button></form></td></tr>
{{else}}<tr><td colspan="7" class="mut">No open reports.</td></tr>{{end}}</table>
<h2>Throwaway sessions</h2>
<p class="mut">Live sessions that are deleted when they end (nothing is kept). Anonymous ones were started without a key{{if .Data.Throwaway.Anonymous}}; anonymous sessions are enabled on this server{{else}}; anonymous sessions are disabled on this server{{end}}. Idle ones are deleted after {{.Data.Throwaway.Idle}}, all after at most {{.Data.Throwaway.Max}}.</p>
<table id="throwaway"><tr><th>Session</th><th>Kind</th><th>Owner</th><th>Started</th><th>Last push</th><th>Files</th><th>Title</th><th></th></tr>
{{range .Data.Throwaway.List}}<tr data-session="{{.ID}}"><td><code>{{.ID}}</code></td><td>{{if .Anonymous}}anonymous{{else}}keyed{{end}}</td><td>{{if .Anonymous}}–{{else}}{{.Account}} ({{.AccountID}}){{end}}</td><td>{{t .Started}}</td><td>{{t .Updated}}</td><td>{{.Files}} · {{bytes .Bytes}}</td><td>{{.Title}}</td>
<td><form method="post" action="{{u (printf "admin/throwaway/%s/end" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button class="danger">End and delete</button></form></td></tr>
{{else}}<tr><td colspan="8" class="mut">No live throwaway sessions.</td></tr>{{end}}</table>
<h2>Take down</h2>
<form method="post" action="{{u "admin/takedown"}}" class="box row" id="takedown"><input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="text" name="target" placeholder="link, session id or snapshot hash" size="48" required><input type="text" name="reason" placeholder="reason (shown to the owner)" size="28">
<button class="danger" type="submit">Take down</button></form>
{{if .Data.TakenDown}}<table><tr><th>Session</th><th>Title</th><th>Account</th><th>Reason</th><th></th></tr>{{range .Data.TakenDown}}<tr><td><code>{{.ID}}</code></td><td>{{.Title}}</td><td>{{.AccountID}}</td><td>{{.TakenDown}}</td>
<td><form method="post" action="{{u "admin/restore"}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="target" value="{{.ID}}"><button>Restore</button></form></td></tr>{{end}}</table>{{end}}
<h2>Accounts</h2>
<table id="users"><tr><th>ID</th><th>Name</th><th>Identity</th><th>Role</th><th>Created</th><th>Keys</th><th>Sessions</th><th>Storage</th><th>Quota (MB / live)</th><th></th></tr>
{{range .Data.Users}}<tr data-user="{{.ID}}"><td>{{.ID}}</td><td>{{.Name}}{{if .Suspended}} <span class="state-taken">suspended</span>{{end}}</td>
<td>{{if .GitHubLogin}}github:{{.GitHubLogin}}{{end}} {{.Email}}</td><td>{{.Role}}</td><td>{{t .Created}}</td><td>{{.Keys}}</td><td>{{.Sessions}} ({{.LiveSessions}} live)</td><td>{{bytes .Storage}}</td>
<td><form method="post" action="{{u (printf "admin/users/%d/quota" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="number" name="storage_mb" value="{{mb .Quota.Storage}}" class="w6" title="MB; 0 = default, -1 = unlimited"><input type="number" name="live_sessions" value="{{.Quota.LiveSessions}}" class="w4" title="0 = default, -1 = unlimited"><button>Set</button></form></td>
<td>{{if .Suspended}}<form method="post" action="{{u (printf "admin/users/%d/unsuspend" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button>Unsuspend</button></form>
{{else}}<form method="post" action="{{u (printf "admin/users/%d/suspend" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button class="danger">Suspend</button></form>{{end}}
<form method="post" action="{{u (printf "admin/users/%d/role" .ID)}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="role" value="{{if eq .Role "admin"}}user{{else}}admin{{end}}"><button>{{if eq .Role "admin"}}Make user{{else}}Make admin{{end}}</button></form></td></tr>{{end}}</table>{{end}}`,

	"terms": `{{define "content"}}<h1>Terms and acceptable use</h1>
<p class="mut">Placeholder: the operator of this server should replace this page with their own terms before opening it to the public.</p>
<ul><li>Only share code you have the right to share. Everything you stream is public to anyone with the link.</li>
<li>No malware, no credentials or personal data of others, nothing illegal, no harassment.</li>
<li>The operator may remove content and suspend accounts that break these rules, and may delete inactive data.</li>
<li>Throwaway sessions (including anonymous ones, started without an account where the operator allows them) are deleted when the stream ends, when they sit idle, or after a maximum length; nothing of them is kept. They are public to anyone with the link while live, and the same rules apply. Anonymous sessions have tighter limits; the operator may end any of them at once.</li>
<li>The service is provided as is, without warranty. Keep your own copy of your code.</li></ul>
<p>To report a session or snapshot, use the <a href="{{u "abuse"}}">abuse form</a> (the viewer's header has a Report link).</p>{{end}}`,

	"abuse": `{{define "content"}}<h1>Report abuse</h1>
<p>Report a live session or snapshot hosted here (leaked secrets, malware, illegal content, copyright, harassment). The operator reviews every report.</p>
<form method="post" action="{{u "abuse"}}" class="box" id="report"><input type="hidden" name="csrf" value="{{.CSRF}}">
<p><label>Link<br><input type="text" name="target" value="{{.Data.Target}}" size="70" maxlength="300" required></label></p>
<p><label>Reason <select name="reason"><option value="secrets">leaked secrets / personal data</option><option value="malware">malware</option><option value="illegal">illegal content</option><option value="copyright">copyright</option><option value="harassment">harassment</option><option value="other">other</option></select></label></p>
<p><label>Details<br><textarea name="details" maxlength="4000"></textarea></label></p>
<p><label>Your contact (optional) <input type="text" name="contact" maxlength="200" size="40"></label></p>
<button class="primary" type="submit">Send report</button></form>{{end}}`,
}

func (w *Web) parseTemplates() error {
	funcs := template.FuncMap{
		"u":    w.u,
		"join": strings.Join,
		"t":    func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
		"tp": func(t *time.Time) string {
			if t == nil {
				return "never"
			}
			return t.UTC().Format("2006-01-02 15:04 UTC")
		},
		"bytes": humanBytes,
		"mb": func(n int64) int64 {
			if n > 0 {
				return n >> 20
			}
			return n
		},
		"short": func(s string) string {
			if len(s) > 12 {
				return s[:12]
			}
			return s
		},
	}
	w.pages = map[string]*template.Template{}
	for name, body := range pageTmpls {
		t, err := template.New(name).Funcs(funcs).Parse(layoutTmpl)
		if err != nil {
			return err
		}
		if _, err := t.Parse(body); err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		w.pages[name] = t
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
