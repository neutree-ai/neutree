describe("internal response metadata", function()
    local spec_dir = (debug.getinfo(1, "S").source:sub(2)):match("(.*/)" ) or "./"
    local response = assert(loadfile(spec_dir .. "../../../../../internal/gateway/internal_response.lua"))

    for _, tc in ipairs({
        { name = "marks unmetered consumers", tags = { "neutree-unmetered" }, want = "1" },
        { name = "leaves metered consumers unmarked", tags = { "customer" } },
        { name = "handles consumers without tags", tags = nil },
    }) do
        it(tc.name, function()
            local headers = { ["x-neutree-internal-selected-upstream"] = "provider" }
            local emitted = {}
            _G.ngx = {
                resp = { get_headers = function() return headers end },
                header = {},
            }
            _G.kong = {
                ctx = { shared = { neutree_internal_unpacked = true } },
                client = { get_consumer = function()
                    if tc.tags == nil then return {} end
                    return { tags = tc.tags }
                end },
                response = { set_header = function(name, value) emitted[name:lower()] = value end },
            }

            response()
            assert.are.equal(tc.want, emitted["x-neutree-internal-unmetered"])
            assert.is_nil(emitted["x-neutree-internal-consumer-id"])
        end)
    end
end)
