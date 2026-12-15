-- Tokens written into ordinary files (`API_KEY = "sk-…"` in config.py): high-confidence formats
-- only. A hit is a line number and a rule name; the matched value is never returned, stored,
-- shown or logged. Same rules as internal/secrets/secrets.go: each Lua pattern below has exactly
-- one Go expression with the same meaning, in the same order (a Go test checks the lists and
-- runs one fixture file through both).
--
-- A match counts only if the byte before the token is not in `front` and the byte after it is
-- not in `back`, and its tail (last `tail` bytes) does not look like a placeholder (fewer than 6
-- distinct characters, or "EXAMPLE", "abcdefgh", "12345678" in it). Patterns never cross a
-- newline, so the whole file is searched at once.
local M = {}

local function rep(class, n)
  return string.rep(class, n)
end

-- Explicit ASCII classes: %w/%a/%u depend on the C locale, the Go side does not.
local AN = "[A-Za-z0-9]"
local ANU = "[A-Za-z0-9_]"
local AND = "[A-Za-z0-9_%-]"
local word = ANU
local word_dash = AND

-- Patterns with position captures: "()" token "()" (the token is between them). Every match
-- starts with one of the rule's anchors (literally), except for rules marked inner (the anchor is
-- inside the match): those are searched with the pattern alone, the others only at anchors.
M.rules = {
  { id = "github", name = "GitHub token", anchors = { "gh" },
    patterns = { "()gh[pousr]_" .. rep(AN, 36) .. "()" }, front = word, back = word, tail = 36 },
  { id = "github-fine-grained", name = "GitHub fine-grained token", anchors = { "github_pat_" },
    patterns = { "()github_pat_" .. rep(ANU, 50) .. ANU .. "*()" }, front = word, back = word, tail = 50 },
  { id = "anthropic", name = "Anthropic API key", anchors = { "sk-ant-" },
    patterns = { "()sk%-ant%-[a-z0-9]+%-" .. rep(AND, 32) .. AND .. "*()" }, front = word, back = word_dash, tail = 32 },
  { id = "openai", name = "OpenAI API key", anchors = { "sk-" },
    patterns = {
      "()sk%-proj%-" .. rep(AND, 40) .. AND .. "*()",
      "()sk%-svcacct%-" .. rep(AND, 40) .. AND .. "*()",
      "()sk%-admin%-" .. rep(AND, 40) .. AND .. "*()",
      "()sk%-" .. rep(AN, 48) .. "()",
    }, front = word, back = word_dash, tail = 40 },
  { id = "aws-access-key-id", name = "AWS access key ID", anchors = { "AKIA", "ASIA" },
    patterns = { "()AKIA" .. rep("[A-Z0-9]", 16) .. "()", "()ASIA" .. rep("[A-Z0-9]", 16) .. "()" }, front = word, back = word, tail = 16 },
  -- ci: matched against the lowered text (same length); the value is read from the original.
  { id = "aws-secret-access-key", name = "AWS secret access key", anchors = { "aws" }, ci = true,
    patterns = {
      "aws_?secret_?access_?key[\"']?[ \t]*[:=]=?>?[ \t]*[\"']?()" .. rep("[A-Za-z0-9/+=]", 40) .. "()",
      "aws_?secret_?key[\"']?[ \t]*[:=]=?>?[ \t]*[\"']?()" .. rep("[A-Za-z0-9/+=]", 40) .. "()",
    }, back = "[A-Za-z0-9/+=]", tail = 40 },
  { id = "google-api-key", name = "Google API key", anchors = { "AIza" },
    patterns = { "()AIza" .. rep(AND, 35) .. "()" }, front = word, back = word_dash, tail = 35 },
  { id = "slack-token", name = "Slack token", anchors = { "xox" },
    patterns = { "()xox[abprs]%-" .. rep("[0-9]", 6) .. "[0-9]*%-" .. rep("[A-Za-z0-9%-]", 10) .. "[A-Za-z0-9%-]*()" }, front = word, back = word_dash, tail = 10 },
  { id = "slack-webhook", name = "Slack webhook URL", anchors = { "hooks.slack.com/" },
    patterns = {
      "()hooks%.slack%.com/services/" .. rep("[A-Za-z0-9_/+%-]", 20) .. "[A-Za-z0-9_/+%-]*()",
      "()hooks%.slack%.com/workflows/" .. rep("[A-Za-z0-9_/+%-]", 20) .. "[A-Za-z0-9_/+%-]*()",
      "()hooks%.slack%.com/triggers/" .. rep("[A-Za-z0-9_/+%-]", 20) .. "[A-Za-z0-9_/+%-]*()",
    }, front = word, back = "[A-Za-z0-9_/+%-]", tail = 20 },
  { id = "stripe", name = "Stripe live key", anchors = { "sk_live_", "rk_live_" },
    patterns = { "()sk_live_" .. rep(AN, 20) .. AN .. "*()", "()rk_live_" .. rep(AN, 20) .. AN .. "*()" }, front = word, back = word, tail = 20 },
  { id = "sendgrid", name = "SendGrid API key", anchors = { "SG." },
    patterns = { "()SG%." .. rep(AND, 22) .. "%." .. rep(AND, 43) .. "()" }, front = word, back = word_dash, tail = 43 },
  { id = "twilio", name = "Twilio API key", anchors = { "SK" },
    patterns = { "()SK" .. rep("[0-9a-f]", 32) .. "()" }, front = word, back = word, tail = 32 },
  { id = "npm", name = "npm token", anchors = { "npm_" },
    patterns = { "()npm_" .. rep(AN, 36) .. "()" }, front = word, back = word, tail = 36 },
  { id = "pypi", name = "PyPI token", anchors = { "pypi-" },
    patterns = { "()pypi%-AgEIcHlwaS5vcmc" .. rep(AND, 50) .. AND .. "*()" }, front = word, back = word_dash, tail = 50 },
  { id = "huggingface", name = "Hugging Face token", anchors = { "hf_" },
    patterns = { "()hf_" .. rep("[A-Za-z]", 34) .. "()" }, front = word, back = word, tail = 34 },
  { id = "gitlab", name = "GitLab token", anchors = { "glpat-" },
    patterns = { "()glpat%-" .. rep(AND, 20) .. AND .. "*()" }, front = word, back = word_dash, tail = 20 },
  -- inner: the anchor is inside the match: its first "." is 24 to 26 bytes after the start and
  -- is followed by 6 token characters and another "." (see starts_inner below).
  { id = "discord-bot", name = "Discord bot token", anchors = { "." }, inner = true,
    mid = "^%." .. rep(AND, 6) .. "%.", offsets = { 26, 25, 24 },
    patterns = {
      "()[MNO]" .. rep(AND, 23) .. AND .. "?" .. AND .. "?%." .. rep(AND, 6) .. "%." .. rep(AND, 27) .. AND .. "*()",
    }, front = word_dash, back = word_dash, tail = 27 },
  { id = "codeshow", name = "codeshow key", anchors = { "cs_" },
    patterns = {
      "()cs_live_" .. rep("[a-z2-7]", 20) .. "[a-z2-7]*()", "()cs_tmp_" .. rep("[a-z2-7]", 20) .. "[a-z2-7]*()",
      "()cs_dsc_" .. rep("[a-z2-7]", 20) .. "[a-z2-7]*()", "()cs_act_" .. rep("[a-z2-7]", 20) .. "[a-z2-7]*()",
    }, front = word, back = word, tail = 20 },
  { id = "private-key", name = "private key", anchors = { "-----BEGIN ", "PuTTY-User-Key-File-" },
    patterns = { "()%-%-%-%-%-BEGIN [A-Z0-9 ]*PRIVATE KEY()", "()PuTTY%-User%-Key%-File%-()" } },
}

local order = {}
for i, r in ipairs(M.rules) do
  order[r.id] = i
end

---Does a token's tail look like a placeholder ("xxxx…", "EXAMPLE", "12345678")?
function M.placeholder(tail)
  local seen, n = {}, 0
  for i = 1, #tail do
    local c = tail:byte(i)
    if not seen[c] then
      seen[c] = true
      n = n + 1
    end
  end
  if n < 6 then
    return true
  end
  local l = tail:lower()
  return tail:find("EXAMPLE", 1, true) ~= nil or l:find("abcdefgh", 1, true) ~= nil or l:find("12345678", 1, true) ~= nil
end

local function in_class(data, pos, class)
  if not class or pos < 1 or pos > #data then
    return false
  end
  return data:sub(pos, pos):find(class) ~= nil
end

-- Every accepted match: { s = first byte, e = last byte, rule = r }.
local function matches(data)
  local found = {}
  local lower
  for _, r in ipairs(M.rules) do
    local text = data
    if r.ci then
      lower = lower or data:lower()
      text = lower
    end
    local any = false
    for _, a in ipairs(r.anchors) do
      if text:find(a, 1, true) then
        any = true
        break
      end
    end
    if any then
      for _, pat in ipairs(r.patterns) do
        local init = 1
        local nextat = {} -- anchor index -> its next position at or after init (false: none left)
        local anchored = "^" .. pat
        while true do
          local ms, me, s, e
          if r.inner then
            -- Hop from "." to "." (fast plain search); where 6 token characters and another "."
            -- follow, try the pattern at the 3 possible starts, leftmost first. A match's first
            -- segment holds no ".", so this finds the same leftmost match as a full search.
            local q = init
            while not ms do
              q = text:find(".", q, true)
              if not q then
                break
              end
              if text:byte(q + 7) == 46 and text:find(r.mid, q) then
                for _, off in ipairs(r.offsets) do
                  if q - off >= init then
                    ms, me, s, e = text:find(anchored, q - off)
                    if ms then
                      break
                    end
                  end
                end
              end
              q = q + 1
            end
          else
            -- The leftmost match starts at the leftmost anchor where the pattern matches: try
            -- the pattern only there (same result as a full search, much faster in Lua). Each
            -- anchor's next position is kept (an absent one is searched once, not per step:
            -- otherwise a file full of one anchor is quadratic in the other).
            while true do
              local p
              for ai, a in ipairs(r.anchors) do
                local q = nextat[ai]
                if q ~= false and (q == nil or q < init) then
                  q = text:find(a, init, true) or false
                  nextat[ai] = q
                end
                if q and (not p or q < p) then
                  p = q
                end
              end
              if not p then
                break
              end
              ms, me, s, e = text:find(anchored, p)
              if ms then
                break
              end
              init = p + 1
            end
          end
          if not ms then
            break
          end
          init = me + 1
          e = e - 1 -- last byte of the token
          if not in_class(data, s - 1, r.front) and not in_class(data, e + 1, r.back)
            and not (r.tail and M.placeholder(data:sub(math.max(s, e - r.tail + 1), e))) then
            found[#found + 1] = { s = s, e = e, rule = r }
          end
        end
      end
    end
  end
  return found
end

---Hits in data: { {line = n, rule = id, name = "OpenAI API key"[, fps]}, ... } sorted by line, then rule
---order; one per line and rule. Never the value. With want_fp, also a set of fingerprints
---(rule id + sha256 of each value, memory only): what the streamer allowed ("Go live anyway",
---:Codeshow allow) is remembered by these, so moving a line does not ask again but a new token does.
---@param data string
---@return table[] hits, table|nil fingerprints
M.MAX_FPS = 256 -- matches fingerprinted one by one per file (each costs a sha256)

function M.scan(data, want_fp)
  local found = matches(data)
  local fps = want_fp and {} or nil
  if #found == 0 then
    return {}, fps
  end
  table.sort(found, function(a, b)
    return a.s < b.s
  end)
  local hits, seen = {}, {}
  -- The next newline is kept between matches (searching again from the line start for each
  -- match is quadratic on a long line, e.g. a minified file).
  local line, nl = 1, data:find("\n", 1, true)
  for i, f in ipairs(found) do
    while nl and nl < f.s do
      line = line + 1
      nl = data:find("\n", nl + 1, true)
    end
    local fp
    if fps and i <= M.MAX_FPS then
      fp = f.rule.id .. ":" .. vim.fn.sha256(data:sub(f.s, f.e))
      fps[fp] = true
    elseif fps and i == M.MAX_FPS + 1 then
      -- Too many to fingerprint one by one: the whole file stands for the rest, so any change
      -- to it asks again (the safe side).
      fps["many:" .. vim.fn.sha256(data)] = true
    end
    local k = line .. "\0" .. f.rule.id
    if not seen[k] then
      seen[k] = { line = line, rule = f.rule.id, name = f.rule.name, fps = fp and { fp } or nil }
      hits[#hits + 1] = seen[k]
    elseif fp then
      table.insert(seen[k].fps, fp)
    end
  end
  table.sort(hits, function(a, b)
    if a.line ~= b.line then
      return a.line < b.line
    end
    return order[a.rule] < order[b.rule]
  end)
  return hits, fps
end

return M
