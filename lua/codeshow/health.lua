-- :checkhealth codeshow
local M = {}

function M.check()
  local h = vim.health
  local config = require("codeshow.config")

  h.start("codeshow: environment")
  if vim.fn.has("nvim-0.10") == 1 then
    h.ok("Neovim " .. tostring(vim.version()))
  else
    h.error("Neovim 0.10 or newer is required (vim.system, vim.fs.root)")
  end
  local curl = config.options.curl
  if vim.fn.executable(curl) == 1 then
    local r = vim.system({ curl, "--version" }, { text = true }):wait(3000)
    h.ok((r.stdout or ""):match("^[^\n]*") or "curl found")
  else
    h.error("curl not found (" .. curl .. "); it ships with Windows 10+, macOS and most Linux distributions")
  end
  if vim.fn.executable("git") == 1 then
    h.ok("git found (used to list files and honour .gitignore)")
  else
    h.warn("git not found: projects are walked without .gitignore support")
  end

  h.start("codeshow: settings file (codeshow setup)")
  local bin = config.binary()
  if bin then
    h.ok("codeshow program: " .. vim.fn.exepath(bin))
  else
    h.warn("the codeshow program is not installed: settings from `codeshow setup` (config.toml) need it, "
      .. "because the plugin does not parse TOML itself. Install it (brew/apt/dnf), or configure with setup({ server = … }).")
  end
  local f = config.load_file(true)
  if f then
    if f.exists then
      h.ok(("%s: server %s, %d project(s)%s"):format(f.path, f.server ~= "" and f.server or "(none)", #f.projects,
        (function()
          local n = 0
          for _, p in ipairs(f.projects) do
            n = n + (p.auto_start and 1 or 0)
          end
          return n > 0 and (", " .. n .. " with auto-start") or ""
        end)()))
    else
      h.info("no settings yet (" .. f.path .. "): run `codeshow setup` or :Codeshow setup")
    end
    if config.user_opts.server then
      h.info("setup({ server = … }) overrides the server from the settings file")
    end
  elseif bin then
    h.warn(config.file_error or "could not read the settings file")
  end

  h.start("codeshow: configuration")
  local server = config.server()
  if not server then
    h.error("no server: run `codeshow setup` (or :Codeshow setup), or setup({ server = 'https://…' }), or $CODESHOW_SERVER")
  elseif not server:match("^https://") and not server:match("^http://127%.0%.0%.1") and not server:match("^http://localhost") then
    h.warn("server " .. server .. " is not https: the key would travel in clear text")
  else
    h.ok("server: " .. server)
  end
  local key, source, warn = config.resolve_key()
  if key then
    h.ok(("key: %s (from %s)"):format(config.key_hint(key), source == "file" and config.key_file() or source))
    if not key:match("^cs_live_") then
      h.warn("the key does not look like a codeshow key (cs_live_…)")
    end
  else
    h.error("no key: opts.key, $CODESHOW_KEY or " .. config.key_file() .. " (chmod 600)")
  end
  local keep = config.keep_snapshot(vim.fn.getcwd())
  h.info(keep and "keep_snapshot: true (stopping freezes a snapshot; :Codeshow start --throwaway for a throwaway session)"
    or "keep_snapshot: false (every session here is a throwaway session, deleted when you stop)")
  if warn then
    h.warn(warn)
  end

  h.start("codeshow: server")
  if server and key and vim.fn.executable(curl) == 1 then
    local http = require("codeshow.http")
    local path = http.write_header_file(key)
    local r = vim.system({ curl, "-sS", "--max-time", "5", "-H", "@" .. path, "-w", "\n%{http_code}", server .. "/api/v1/whoami" },
      { text = true }):wait(7000)
    pcall(vim.uv.fs_unlink, path)
    local out = r.stdout or ""
    local status = tonumber(out:match("(%d+)%s*$") or "")
    if r.code ~= 0 or not status then
      h.error("cannot reach " .. server .. ": " .. vim.trim(r.stderr or ("curl exit " .. tostring(r.code))))
    elseif status == 200 then
      local ok, body = pcall(vim.json.decode, (out:gsub("\n%d+%s*$", "")))
      if ok and type(body) == "table" then
        h.ok(("reachable; key accepted (%s, server %s, %s mode)"):format(tostring(body.key and body.key.name), tostring(body.version), tostring(body.mode)))
      else
        h.ok("reachable; key accepted")
      end
    elseif status == 401 or status == 403 then
      local ok, body = pcall(vim.json.decode, (out:gsub("\n%d+%s*$", "")))
      local why = ok and type(body) == "table" and body.error or "invalid, revoked or expired"
      h.error("reachable, but the key was rejected (HTTP " .. status .. "): " .. tostring(why))
    else
      h.error("unexpected HTTP " .. status .. " from " .. server .. "/api/v1/whoami (is this a codeshow server?)")
    end
  elseif server and vim.fn.executable(curl) == 1 then
    -- No key: does this server offer throwaway sessions without one? (no credential is sent)
    local r = vim.system({ curl, "-sS", "--max-time", "5", server .. "/site.json" }, { text = true }):wait(7000)
    local ok, site = pcall(vim.json.decode, r.stdout or "")
    if r.code == 0 and ok and type(site) == "table" and site.throwaway == "anonymous" then
      h.ok("reachable; this server allows anonymous throwaway sessions: :Codeshow start offers one without a key")
      if not require("codeshow.http").memory_method() then
        h.warn("anonymous throwaway sessions need curl 8.3 or newer here (the token must never be written to a file)")
      end
    elseif r.code == 0 and ok and type(site) == "table" then
      h.info("reachable; no key, and this server does not allow sessions without one")
    else
      h.info("skipped the key check (no key)")
    end
  else
    h.info("skipped (needs server, key and curl)")
  end

  h.start("codeshow: Discord (:Codeshow discord)")
  local f = config.file or nil
  local relay = require("codeshow").discord_relay()
  if not config.binary() then
    h.info("skipped (Discord sign-in needs the codeshow program)")
  elseif not relay then
    h.info("no relay configured (discord_server in config.toml; `codeshow setup` → Discord)")
  else
    h.ok("relay: " .. relay .. ((f and f.discord_server ~= "" and f.discord_server) and "" or " (the server; no discord_server set)"))
    local tf = f and f.discord_token_file
    local stt = tf and vim.uv.fs_stat(tf)
    if not stt then
      h.info("not signed in with Discord (:Codeshow discord signs in)")
    else
      if stt.mode % 512 ~= 384 then
        h.warn(("%s is not 0600 (chmod 600 it, or :Codeshow discord signin again)"):format(tf))
      else
        h.ok("Discord sign-in token: " .. tf .. " (0600; never shown)")
      end
      local r = vim.system({ config.binary(), "discord", "status", "--json" }, { text = true }):wait(12000)
      local okj, body = pcall(vim.json.decode, r.stdout or "")
      if okj and type(body) == "table" and body.signed_in then
        h.ok(("signed in with Discord as %s (expires %s)"):format(tostring(body.user), tostring(body.expires)))
      elseif okj and type(body) == "table" then
        h.warn("the saved Discord sign-in was refused" .. (body.error and (": " .. tostring(body.error)) or "") .. " (:Codeshow discord signin)")
      else
        h.warn("could not check the Discord sign-in: " .. vim.trim(r.stderr or ""))
      end
    end
    if not require("codeshow.http").memory_method() then
      h.warn("Discord sessions need curl 8.3 or newer (the sign-in token is never written to a temporary file)")
    end
  end

  local st = require("codeshow").status()
  h.start("codeshow: session")
  if st.state == "off" then
    h.info("not running (:Codeshow start)")
  else
    local kind = st.discord and " (discord · throwaway; shown in the Discord Activity, no link)"
      or st.anonymous and " (anonymous throwaway; its token is kept in memory only)" or st.throwaway and " (throwaway)" or ""
    h.info(("%s%s — %d files shared, %d excluded, queued %d; link %s"):format(st.state, kind, st.files, st.excluded, st.queued, st.link or "-"))
    for _, f in ipairs(require("codeshow.sync").held_list()) do
      local first = f.hits[1]
      h.warn(("held back: %s (line %d: %s%s): not uploaded%s; :Codeshow allow %s shares it anyway"):format(f.rel,
        first and first.line or 0, first and first.name or "?", #f.hits > 1 and (", +" .. (#f.hits - 1)) or "",
        f.kept and " (viewers keep the version they had)" or "", f.rel))
    end
  end
  local mode = config.secret_check()
  h.start("codeshow: secret check")
  if mode == "off" then
    h.warn('secret_check = "off": files are not checked for tokens before they go live')
  elseif mode == "hold" then
    h.ok('secret_check = "hold": files that look like they contain a token are held back without asking')
  else
    h.ok('secret_check = "ask": before going live, codeshow asks about files that look like they contain a token'
      .. " (without a UI attached they are held back)")
  end
  h.info("only common token formats are recognised (API keys, access tokens); a password or an unknown token is not")
end

return M
