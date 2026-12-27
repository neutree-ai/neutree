-- Unit tests for the cluster_events postgres strategy override: how a poll talks
-- to the connector. The race itself needs a real PostgreSQL and is not covered.
--
-- Run: make gateway-lua-test (the runner names this spec directory)

_G.ngx = _G.ngx or {}
ngx.null = ngx.null or setmetatable({}, { __tostring = function() return "null" end })

package.loaded["kong.tools.uuid"] = { uuid = function() return "uuid-1" end }

local strategy = require("kong.cluster_events.strategies.postgres")

local queries
local answers

local connector = {
    escape_literal = function(_, v)
        if type(v) == "number" then
            return tostring(v)
        end
        return "'" .. tostring(v) .. "'"
    end,
    query = function(_, sql, operation)
        queries[#queries + 1] = { sql = sql, operation = operation }
        local a = table.remove(answers, 1)
        return a[1], a[2]
    end,
}

local function rows(n, now)
    local r = {}
    for i = 1, n do
        r[i] = { id = "e" .. i, at = now - 1, nbf = ngx.null, now = now }
    end
    return r
end

local function locked(select_rows)
    return { true, true, true, select_rows, true }
end

local function drain(iter)
    local pages = {}
    -- Same loop shape as kong.cluster_events' poll().
    for res, err in iter do
        if err then
            return pages, err
        end
        pages[#pages + 1] = res
    end
    return pages
end

describe("cluster_events postgres strategy override", function()
    local s

    before_each(function()
        queries = {}
        answers = {}
        s = strategy.new({ connector = connector }, 2, 30)
    end)

    it("selects page 1 inside a SHARE-locked transaction on the write connection", function()
        answers[1] = { locked(rows(1, 100)) }

        local pages, err = drain(s:select_interval({ "invalidations" }, 50))

        assert.is_nil(err)
        assert.equals(1, #pages)
        assert.equals("e1", pages[1][1].id)
        assert.is_nil(pages[1][1].nbf)
        assert.equals(1, #queries)
        local q = queries[1]
        assert.equals("write", q.operation)
        assert.truthy(q.sql:find("^BEGIN;\nSET LOCAL lock_timeout = '3s';\nLOCK TABLE cluster_events IN SHARE MODE;\n"))
        assert.truthy(q.sql:find("COMMIT;$"))
        assert.truthy(q.sql:find("TO_TIMESTAMP(48) AT TIME ZONE 'UTC'", 1, true))
        assert.truthy(q.sql:find("\"at\" <= CURRENT_TIMESTAMP(3) AT TIME ZONE 'UTC'", 1, true))
    end)

    it("returns the error without rows when the locked query fails", function()
        answers[1] = { nil, "canceling statement due to lock timeout" }

        local pages, err = drain(s:select_interval({ "invalidations" }, 50))

        assert.equals(0, #pages)
        assert.equals("canceling statement due to lock timeout", err)
    end)

    it("ends the poll when page 1 is empty", function()
        answers[1] = { locked({}) }

        local pages, err = drain(s:select_interval({ "invalidations" }, 50))

        assert.is_nil(err)
        assert.equals(0, #pages)
        assert.equals(1, #queries)
    end)

    it("bounds later pages by page 1's now without locking again", function()
        answers[1] = { locked(rows(2, 100.25)) }
        answers[2] = { rows(1, 101) }

        local pages, err = drain(s:select_interval({ "invalidations" }, 50))

        assert.is_nil(err)
        assert.equals(2, #pages)
        assert.equals(2, #queries)
        local q = queries[2]
        assert.equals("write", q.operation)
        assert.falsy(q.sql:find("LOCK TABLE", 1, true))
        assert.truthy(q.sql:find("\"at\" <= TO_TIMESTAMP(100.25) AT TIME ZONE 'UTC'", 1, true))
        assert.truthy(q.sql:find("OFFSET 2", 1, true))
    end)

    it("stamps inserted events after taking the table lock", function()
        answers[1] = { {} }

        assert.is_true(s:insert("node", "invalidations", nil, "router:version"))

        assert.truthy(queries[1].sql:find("DATE_TRUNC('milliseconds', CLOCK_TIMESTAMP()) AT TIME ZONE 'UTC'", 1, true))
    end)
end)
