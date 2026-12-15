local M = {}

function M.hello(name)
  return ("Hello, %s!"):format(name)
end

return M
