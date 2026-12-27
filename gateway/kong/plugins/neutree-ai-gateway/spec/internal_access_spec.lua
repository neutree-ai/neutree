describe("internal request metadata", function()
    local prefix = "x-neutree-internal-"
    for _, case in ipairs({
        { "accepts unpacked metadata", "1", "model", "1", true },
        { "accepts nonstreaming metadata", "1", "model", "0", true },
        { "falls back without a marker", nil, "model", "1" },
        { "ignores duplicate markers", { "1", "1" }, "model", "1" },
        { "rejects duplicate models", "1", { "one", "two" }, "0", false, 400 },
        { "rejects blank models", "1", " ", "0", false, 400 },
        { "rejects invalid stream flags", "1", "model", "yes", false, 400 },
    }) do
        it(case[1], function()
            local shared, cleared, forwarded = {}, {}, {}
            local headers = {
                [prefix .. "unpacked"] = case[2], [prefix .. "model"] = case[3],
                [prefix .. "stream"] = case[4], [prefix .. "session"] = "s",
                [prefix .. "prefix-hash"] = "a", ["X_Neutree_Internal_Prefix_Hash"] = "b",
                [prefix .. "Foo.Bar"] = "discard",
            }
            local access = assert(loadfile("../../../../internal/gateway/internal_access.lua"))
            setfenv(access, setmetatable({
                ngx = { req = {
                    get_headers = function(limit, raw)
                        assert.equals(0, limit)
                        assert.is_true(raw)
                        return headers
                    end,
                    clear_header = function(name) cleared[name] = true end,
                } },
                kong = {
                    ctx = { shared = shared },
                    response = { exit = function(status) return status end },
                    service = { request = { set_header = function(k, v) forwarded[k] = v end } },
                },
            }, { __index = _G }))
            local status = access()
            assert.equals(case[6], status)
            for name in pairs(headers) do assert.is_true(cleared[name]) end
            if case[5] then
                assert.same({ neutree_internal_unpacked = true, neutree_request_model = case[3],
                    neutree_request_stream = case[4] == "1" }, shared)
                assert.same({ [prefix .. "session"] = "s" }, forwarded)
            else
                assert.same({}, shared)
                assert.same({}, forwarded)
            end
        end)
    end
end)
