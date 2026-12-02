-- KEYS: queue streams; ARGV: group, consumer, minimum idle time in milliseconds.
-- Return {entry} when a task was claimed, or {false, stream tail IDs} to wait.
for _, stream in ipairs(KEYS) do
  local recovered = redis.call("XAUTOCLAIM", stream, ARGV[1], ARGV[2], ARGV[3], "0", "COUNT", 1)
  -- Redis 6.2 can return a null entry for a deleted pending message.
  local entry = recovered[2][1]
  if entry then
    return {entry}
  end
end

if #KEYS == 1 then
  return {false} -- The caller can block on a single XREADGROUP.
end

local tails = {}
for i, stream in ipairs(KEYS) do
  local ready = redis.call("XREADGROUP", "GROUP", ARGV[1], ARGV[2], "COUNT", 1, "STREAMS", stream, ">")
  if ready then
    return {ready[1][2][1]}
  end

  -- Capture the tail in the same script as the empty read so an enqueue
  -- between this poll and the blocking XREAD cannot be missed.
  local tail = redis.call("XREVRANGE", stream, "+", "-", "COUNT", 1)
  tails[i] = tail[1] and tail[1][1] or "0-0"
end
return {false, tails}
