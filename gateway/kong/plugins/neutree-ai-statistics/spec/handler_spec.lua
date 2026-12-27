-- Unit tests for the neutree-ai-statistics log phase. Run: make gateway-lua-test

package.loaded["string.buffer"] = { new = function() return {} end }
package.loaded["kong.llm.drivers.shared"] = { calculate_cost = function() return 0 end }
package.loaded["kong.llm.drivers.openai"] = {}
package.loaded["kong.tools.string"] = { strip = function(s) return s end }

local spec_dir = (debug.getinfo(1, "S").source:sub(2)):match("(.*/)") or "./"
local handler = assert(loadfile(spec_dir .. "../handler.lua"))()

describe("unmetered consumers", function()
    local previous_kong
    before_each(function()
        previous_kong = _G.kong
    end)
    after_each(function()
        _G.kong = previous_kong
    end)

    local function log_success(shared)
        local values = {}
        _G.kong = {
            ctx = { plugin = { request_model = "m", total_tokens = 2 }, shared = shared },
            service = { response = { get_status = function() return 200 end } },
            log = { set_serialize_value = function(k, v) values[k] = v end },
        }
        handler:log({})
        return values
    end

    it("exports no usage when neutree-ai-gateway flagged the request unmetered", function()
        assert.are.same({}, log_success({ neutree_unmetered = true }))
    end)

    it("exports usage otherwise", function()
        assert.are.equal(2, log_success({ neutree_unmetered = false })["ai.statistics.usage"].total_tokens)
        assert.are.equal(2, log_success({})["ai.statistics.usage"].total_tokens)
    end)
end)
