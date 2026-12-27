-- Unit tests for the neutree-ai-gateway plugin's pure helpers, focused on the
-- JSON array/object handling policy (NEU-551).
--
-- These tests run under plain LuaJIT/Lua 5.1 with the luarocks `lua-cjson`
-- (the OpenResty fork, which ships array_mt / decode_array_with_array_mt /
-- empty_array) and `busted`. The handler pulls in a few OpenResty- and
-- Kong-only modules; we stub them via package.loaded/globals BEFORE requiring
-- it, since the helpers under test never touch them at call time.
--
-- Run: make gateway-lua-test   (or, with deps installed: busted spec/)

-- Stub OpenResty / Kong dependencies so the handler loads outside Kong. Must be
-- registered before the handler is required.
package.loaded["string.buffer"] = {
    new = function()
        return {
            put = function() end,
            get = function() return "" end,
            tostring = function() return "" end,
        }
    end,
}
package.loaded["kong.llm.drivers.shared"] = {
    calculate_cost = function() return 0 end,
    frame_to_events = function() return {} end,
    from_format = function() return nil end,
    _CONST = { SSE_TERMINATOR = "[DONE]" },
}
package.loaded["kong.llm.drivers.openai"] = {
    from_format = function() return nil end,
}
package.loaded["kong.tools.string"] = {
    strip = function(s) return s end,
}
package.loaded["kong.plugins.neutree-ai-gateway.routing"] = {
    begin = function() return {}, nil end,
    next = function() return nil, nil end,
    retry = function() return nil, nil end,
    finish = function() end,
}

_G.ngx = { now = function() return 0 end }
_G.kong = { log = { warn = function() end, err = function() end } }

-- Load the handler by file path (relative to this spec) rather than by module
-- name, so the tests do not depend on the kong.plugins.* directory nesting
-- being present — the plugin dir is often bind-mounted on its own.
local spec_dir = (debug.getinfo(1, "S").source:sub(2)):match("(.*/)") or "./"

local cjson = require("cjson.safe")
local handler = assert(loadfile(spec_dir .. "../handler.lua"))()
local T = handler._TEST

-- plain-substring find helpers (cjson emits no spaces, and a key and its value
-- are always contiguous, so `"required":[]` is a reliable literal probe).
local function has(str, needle)
    return str:find(needle, 1, true) ~= nil
end

describe("json_array()", function()
    it("encodes an empty list as [] rather than {}", function()
        assert.are.equal("[]", cjson.encode(T.json_array()))
    end)

    it("wraps and encodes a populated list as an array", function()
        local a = T.json_array()
        a[#a + 1] = { id = "x" }
        assert.are.equal('[{"id":"x"}]', cjson.encode(a))
    end)
end)

describe("cjson array/object round-trip policy", function()
    -- The handler enables decode_array_with_array_mt(true) at module load.
    it("preserves empty arrays and empty objects distinctly", function()
        local body = [[{"required":[],"enum":[],"properties":{}}]]
        local out = cjson.encode(cjson.decode(body))
        assert.is_true(has(out, '"required":[]'))
        assert.is_true(has(out, '"enum":[]'))
        assert.is_true(has(out, '"properties":{}'))
        assert.is_false(has(out, '"required":{}'))
    end)

    it("retains empty arrays in tool schemas across a cjson round trip", function()
        local body = [[{"model":"deepseek-v4-pro[1m]","tools":[{"type":"function",]]
            .. [["function":{"name":"create_browser","parameters":]]
            .. [[{"type":"object","properties":{},"required":[]}}}]}]]
        local req = cjson.decode(body)
        req.model = "deepseek-v4-pro"
        local out = cjson.encode(req)
        assert.is_true(has(out, '"required":[]'))
        assert.is_true(has(out, '"properties":{}'))
        assert.is_false(has(out, '"required":{}'))
    end)
end)

describe("convert_tools()", function()
    it("returns nil for nil, non-table, and empty input", function()
        assert.is_nil(T.convert_tools(nil))
        assert.is_nil(T.convert_tools("nope"))
        assert.is_nil(T.convert_tools({}))
    end)

    it("maps anthropic tools to OpenAI function tools", function()
        local tools = T.convert_tools({
            { name = "t", description = "d", input_schema = { type = "object" } },
        })
        assert.are.equal(1, #tools)
        assert.are.equal("function", tools[1].type)
        assert.are.equal("t", tools[1]["function"].name)
        assert.are.equal("d", tools[1]["function"].description)
        assert.are.same({ type = "object" }, tools[1]["function"].parameters)
    end)
end)

describe("convert_request()", function()
    it("keeps an empty required array through the anthropic->openai path", function()
        local anthropic = cjson.decode([[{"model":"deepseek","max_tokens":16,]]
            .. [["messages":[{"role":"user","content":"hi"}],]]
            .. [["tools":[{"name":"create_browser","input_schema":]]
            .. [[{"type":"object","properties":{},"required":[]}}]}]])
        local openai = T.convert_request(anthropic)
        local enc = cjson.encode(openai)
        assert.is_true(has(enc, '"required":[]'))
        assert.is_true(has(enc, '"properties":{}'))
        assert.is_false(has(enc, '"required":{}'))
    end)

    it("omits an empty stop_sequences list", function()
        local openai = T.convert_request(cjson.decode(
            [[{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"stop_sequences":[]}]]))
        assert.is_nil(openai.stop)
    end)

    it("forwards a non-empty stop_sequences list as stop", function()
        local openai = T.convert_request(cjson.decode(
            [[{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"stop_sequences":["X"]}]]))
        assert.are.same({ "X" }, openai.stop)
    end)
end)

describe("convert_messages() images in tool results", function()
    local function image(data)
        return { type = "image", source = { type = "base64", media_type = "image/png", data = data } }
    end
    local function image_url(data)
        return { type = "image_url", image_url = { url = "data:image/png;base64," .. data } }
    end
    local function result(id, content)
        return { type = "tool_result", tool_use_id = id, content = content }
    end

    it("moves an image to a user message after the tool message", function()
        local out = T.convert_messages({ { role = "user", content = { result("a", { image("AA") }) } } })
        assert.are.same({
            { role = "tool", tool_call_id = "a", content = "" },
            { role = "user", content = { image_url("AA") } },
        }, out)
    end)

    it("keeps parallel results together and puts images before trailing content", function()
        local out = T.convert_messages({ { role = "user", content = {
            result("a", { { type = "text", text = "first" }, image("AA") }),
            result("b", { image("BB") }),
            { type = "text", text = "next" },
        } } })
        assert.are.same({
            { role = "tool", tool_call_id = "a", content = "first" },
            { role = "tool", tool_call_id = "b", content = "" },
            { role = "user", content = { image_url("AA"), image_url("BB"), { type = "text", text = "next" } } },
        }, out)
    end)

    it("does not split results that span several user messages", function()
        local out = T.convert_messages({
            { role = "user", content = { result("a", { image("AA") }) } },
            { role = "user", content = { result("b", "done") } },
            { role = "assistant", content = "ok" },
        })
        assert.are.same({
            { role = "tool", tool_call_id = "a", content = "" },
            { role = "tool", tool_call_id = "b", content = "done" },
            { role = "user", content = { image_url("AA") } },
            { role = "assistant", content = "ok" },
        }, out)
    end)

    it("skips unusable images and leaves text-only results unchanged", function()
        local out = T.convert_messages({ { role = "user", content = {
            result("a", { { type = "text", text = "one" }, { type = "image", source = { type = "url", url = "file:///x" } } }),
            result("b", "two"),
            { type = "text", text = "next" },
        } } })
        assert.are.same({
            { role = "tool", tool_call_id = "a", content = "one" },
            { role = "tool", tool_call_id = "b", content = "two" },
            { role = "user", content = "next" },
        }, out)
    end)
end)

describe("convert_response()", function()
    it("emits content as a non-empty array even when the model returns nothing", function()
        local resp = T.convert_response({ choices = { { message = {} } } }, "m")
        -- content must serialise as a JSON array, never {}
        assert.is_true(cjson.encode(resp.content):sub(1, 1) == "[")
        assert.are.equal("text", resp.content[1].type)
        assert.are.equal("", resp.content[1].text)
    end)

    it("represents tool_use.input as a JSON object", function()
        local resp = T.convert_response({
            choices = { { message = { tool_calls = {
                { id = "c1", ["function"] = { name = "f" } },
            } } } },
        }, "m")
        local tool_use = resp.content[#resp.content]
        assert.are.equal("tool_use", tool_use.type)
        assert.are.equal("{}", cjson.encode(tool_use.input))
    end)
end)

describe("make_message_start()", function()
    it("carries content as an empty JSON array, not {}", function()
        local ev = T.make_message_start("m", 5)
        assert.are.equal("[]", cjson.encode(ev.message.content))
    end)
end)

describe("anthropic stream translation termination (NEU-875)", function()
    local previous_kong, previous_ngx

    before_each(function()
        previous_kong, previous_ngx = _G.kong, _G.ngx
    end)
    after_each(function()
        _G.kong, _G.ngx = previous_kong, previous_ngx
    end)

    -- Mirror the per-request state access() seeds before streaming, plus the
    -- bits only finish_stream consumes (request_model / usage estimate).
    local function new_ctx()
        return {
            message_started = false,
            open_block_type = nil,
            current_tool_index = nil,
            next_block_index = 0,
            anthropic_block_index = 0,
            pending_signature = nil,
            sse_buffer = "",
            input_tokens = 0,
            output_tokens = 0,
            output_chars = 0,
            usage_seen = false,
            saw_event = false,
            finish_events_sent = false,
            request_model = "m",
            input_tokens_estimate = 0,
        }
    end

    -- Feed upstream chunks through handle_anthropic_stream_body (one call per
    -- chunk, last one with the end-of-stream flag) and return the translated
    -- SSE the client would receive.
    local function translate(chunks)
        local ctx = new_ctx()
        _G.kong = { ctx = { plugin = ctx } }
        local out = {}
        for i, chunk in ipairs(chunks) do
            _G.ngx = { arg = { chunk, i == #chunks }, now = function() return 0 end }
            T.handle_anthropic_stream_body()
            out[#out + 1] = _G.ngx.arg[1]
        end
        return table.concat(out)
    end

    local content_chunk = 'data: {"id":"1","model":"m","choices":'
        .. '[{"delta":{"content":"hi"},"index":0}]}\n\n'
    local stop_chunk = 'data: {"id":"1","choices":[{"delta":{},"finish_reason":"stop","index":0}],'
        .. '"usage":{"prompt_tokens":3,"completion_tokens":1}}\n\n'

    local function assert_anthropic_terminated(out)
        assert.is_false(has(out, "[DONE]"), "anthropic stream must not contain [DONE]")
        assert.is_true(has(out, "event: message_stop"))
        -- message_stop is the final frame and appears exactly once.
        local _, count = out:gsub("event: message_stop", "")
        assert.are.equal(1, count)
        assert.is_truthy(out:find("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n$"))
    end

    it("ends at message_stop without [DONE] when the upstream sends [DONE]", function()
        local out = translate({ content_chunk, stop_chunk, "data: [DONE]\n\n", "" })
        assert_anthropic_terminated(out)
    end)

    it("ends at message_stop without [DONE] when only is_last terminates the stream", function()
        local out = translate({ content_chunk, stop_chunk })
        assert_anthropic_terminated(out)
    end)
end)

describe("routing counter errors at protocol boundaries", function()
    for _, path in ipairs({ "/v1/chat/completions", "/anthropic/v1/messages" }) do
        it("returns 500 and logs the underlying failure for " .. path, function()
            local previous_kong = _G.kong
            local routing_stub = package.loaded["kong.plugins.neutree-ai-gateway.routing"]
            local previous_next = routing_stub.next
            local logged
            routing_stub.next = function() return nil, "counter_unavailable", "no memory" end
            _G.kong = {
                ctx = { shared = {}, plugin = {} },
                request = {
                    get_path = function() return path end,
                    get_method = function() return "POST" end,
                    get_header = function() return "application/json" end,
                    get_raw_body = function()
                        return '{"model":"chat","messages":[{"role":"user","content":"hello"}],"max_tokens":1}'
                    end,
                },
                log = { err = function(_, detail) logged = detail end },
                response = { exit = function(status, body) return { status = status, body = body } end },
            }
            local ok, response = pcall(handler.access, handler, { model_routes = {} })
            _G.kong = previous_kong
            routing_stub.next = previous_next
            assert.is_true(ok, tostring(response))
            assert.are.equal(500, response.status)
            assert.are.equal("Unable to check upstream capacity", response.body.error.message)
            assert.are.equal("no memory", logged)
            if path == "/anthropic/v1/messages" then
                assert.are.equal("api_error", response.body.error.type)
            end
        end)
    end
end)

describe("request forwarding", function()
    local previous_kong, previous_begin, previous_next, previous_cost
    local routing = package.loaded["kong.plugins.neutree-ai-gateway.routing"]
    local real = assert(loadfile(spec_dir .. "../routing.lua"))()
    local shared = package.loaded["kong.llm.drivers.shared"]
    local estimated

    before_each(function()
        previous_kong, previous_begin, previous_next, previous_cost = kong, routing.begin, routing.next, shared.calculate_cost
        routing.begin, routing.next = real.begin, real.next
        estimated = nil
        shared.calculate_cost = function(request)
            estimated = request
            return 17
        end
    end)

    after_each(function()
        _G.kong, routing.begin, routing.next, shared.calculate_cost = previous_kong, previous_begin, previous_next, previous_cost
    end)

    local function forward(raw, upstream, legacy, path)
        local sent, buffered
        local function noop() end
        _G.kong = {
            ctx = { shared = {}, plugin = {} },
            request = {
                get_path = function() return path or "/v1/chat/completions" end,
                get_method = function() return "POST" end,
                get_header = function() return "application/json" end,
                get_raw_body = function() return raw end,
            },
            service = { set_target = noop, request = {
                clear_header = noop, set_header = noop, set_path = noop, set_scheme = noop,
                enable_buffering = function() buffered = true end,
                set_raw_body = function(body) sent = body end,
            } },
        }
        local entry = { name = "provider", host = "127.0.0.1", port = 8000, scheme = "http" }
        local conf = { upstreams = { entry } }
        if legacy then
            entry.model_mapping = { chat = upstream }
        else
            conf.model_routes = { { model = "chat", targets = { { upstream = entry.name, upstream_model = upstream } } } }
        end
        handler:access(conf)
        assert.are.equal("chat", kong.ctx.shared.neutree_request_model)
        assert.are.equal(raw, kong.ctx.plugin.request_body_raw)
        assert.are.equal(not kong.ctx.plugin.is_stream, buffered == true)
        return sent
    end

    local tools = [=["tools":[{"type":"function","function":{"name":"lookup","parameters":{
        "type":"object","properties":{"z":{},"model":{"type":"string"},"a":{}},"required":[]}}}]]=]

    it("leaves the original request untouched for an identity mapping", function()
        assert.is_nil(forward('{ "model":"chat", "messages":[], ' .. tools .. ' }', "chat"))
    end)

    it("replaces only the top-level model after nested keys and escaped prompt text", function()
        local prefix = [=[ {
          "messages":[{"role":"user","content":"say \"model\": \"chat\", } ] \\"},
            {"role":"assistant","tool_calls":[{"id":"call_1","type":"function",
             "function":{"name":"lookup","arguments":"{\"model\":\"chat\"}"}}]}],
          "metadata":{"model":"chat","stop":[]}, ]=] .. tools .. [=[, "mo\u0064el" :  ]=]
        local suffix = [=[  , "stop":["}"], "large":1234567890123456789 } ]=]
        local raw = prefix .. '"ch\\u0061t"' .. suffix
        local upstream = 'provider/model"v2\\path%1'
        assert.are.equal(prefix .. cjson.encode(upstream) .. suffix, forward(raw, upstream))
    end)

    it("removes empty members around a legacy mapping and estimates the forwarded stream", function()
        local raw = '{"tools":[],"model":"chat","stop":{}, "messages":[],"stream":true}'
        local expected = '{"model":"other", "messages":[],"stream":true}'
        assert.are.equal(expected, forward(raw, "other", true))
        assert.are.same(cjson.decode(expected), estimated)
        assert.are.equal(17, kong.ctx.plugin.prompt_tokens)
    end)

    it("retains tool bytes and the escaped model when only removing an empty stop", function()
        local model = [=["model":"ch\u0061t"]=]
        local expected = '{' .. model .. ',' .. tools .. '}'
        for _, raw in ipairs({
            '{"stop":[],' .. model .. ',' .. tools .. '}',
            '{' .. model .. ',"stop":[],' .. tools .. '}',
            '{' .. model .. ',' .. tools .. ',"stop":[]}',
        }) do
            assert.are.equal(expected, forward(raw, "chat"))
        end
    end)

    describe("from Anthropic messages", function()
        local schema = [=[{ "type":"object", "properties":{"z":{"type":"string","description":"a \"}\" b"},
            "model":{"type":"integer","maximum":1234567890123456789},"a":{}}, "required":[], "additionalProperties":false }]=]
        local input = [=[{"z":"say \"]}\" \\","model":{"y":[1,{"x":[]}],"b":null},"a":1234567890123456789}]=]
        local raw = [=[ { "tools":[ {"input_schema":]=] .. schema .. [=[ , "name":"first","description":"d \"1\""},
              {"name":"second","input_schema":{"type":"object","properties":{},"required":[]}},{"name":"third"}],
            "model":"chat","max_tokens":8,"messages":[
              {"role":"user","content":[{"type":"text","text":"\"input\": {"}]},
              {"content":[{"type":"text","text":"ok"},{"type":"tool_use","\u0069nput": ]=] .. input .. [=[ ,"id":"c1","name":"first"},
                {"type":"tool_use","id":"c2","name":"second","input":{}},{"type":"tool_use","id":"c3","name":"third"}],"role":"assistant"},
              {"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"done"}]}]} ]=]

        local function convert(body)
            return forward(body, "provider/model", false, "/anthropic/v1/messages")
        end

        it("keeps tool schemas byte-for-byte in a fixed member order", function()
            local sent = convert(raw)
            assert.is_true(has(sent, '"tools":[{"type":"function","function":{"name":"first","description":'
                .. cjson.encode('d "1"') .. ',"parameters":' .. schema .. '}},'
                .. '{"type":"function","function":{"name":"second","parameters":{"type":"object","properties":{},"required":[]}}},'
                .. '{"type":"function","function":{"name":"third"}}]'))
            local request = cjson.decode(sent)
            assert.are.equal("provider/model", request.model)
            assert.are.equal(3, #request.tools)
        end)

        it("keeps tool call inputs byte-for-byte", function()
            local calls = cjson.decode(convert(raw)).messages[2].tool_calls
            assert.are.equal(input, calls[1]["function"].arguments)
            assert.are.equal("{}", calls[2]["function"].arguments)
            assert.are.equal("", calls[3]["function"].arguments)
        end)

        it("uses the last of duplicate members, as decoding does", function()
            local sent = cjson.decode(convert([=[{"model":"chat","tools":"x","messages":7,
                "tools":[{"name":"f","input_schema":1,"input_schema":{"b":1,"a":2}}],
                "messages":[{"role":"assistant","content":"x","content":[{"type":"tool_use","id":"c","name":"f","input":[],"input":{"b":1,"a":2}}]}]}]=]))
            assert.are.same({ b = 1, a = 2 }, sent.tools[1]["function"].parameters)
            assert.are.equal('{"b":1,"a":2}', sent.messages[1].tool_calls[1]["function"].arguments)
        end)

        it("omits tools when the request has none", function()
            for _, tools in ipairs({ "", '"tools":[],', '"tools":null,' }) do
                local sent = convert('{' .. tools .. '"model":"chat","messages":[{"role":"user","content":"hi"}]}')
                assert.is_nil(cjson.decode(sent).tools)
            end
        end)

        it("passes the converted tools to the stream token estimate", function()
            convert((raw:gsub('"max_tokens":8', '"max_tokens":8,"stream":true')))
            assert.are.equal(3, #estimated.tools)
            assert.are.equal(17, kong.ctx.plugin.input_tokens_estimate)
        end)
    end)
end)

describe("unavailable model routes at protocol boundaries", function()
    for _, path in ipairs({ "/v1/chat/completions", "/anthropic/v1/messages" }) do
        for _, case in ipairs({ { model = "chat", status = 503 }, { model = "unknown", status = 400 } }) do
            it("returns " .. case.status .. " for " .. case.model .. " on " .. path, function()
                local previous_kong = _G.kong
                local routing_stub = package.loaded["kong.plugins.neutree-ai-gateway.routing"]
                local previous_begin, previous_next = routing_stub.begin, routing_stub.next
                local routing = assert(loadfile(spec_dir .. "../routing.lua"))()
                routing_stub.begin, routing_stub.next = routing.begin, routing.next
                _G.kong = {
                    ctx = { shared = {}, plugin = {} },
                    request = {
                        get_path = function() return path end,
                        get_method = function() return "POST" end,
                        get_header = function() return "application/json" end,
                        get_raw_body = function()
                            return cjson.encode({ model = case.model, messages = {}, max_tokens = 1 })
                        end,
                    },
                    response = { exit = function(status, body) return { status = status, body = body } end },
                }
                local ok, response = pcall(handler.access, handler, {
                    upstreams = {}, model_routes = { { model = "chat", targets = {} } },
                })
                _G.kong = previous_kong
                routing_stub.begin, routing_stub.next = previous_begin, previous_next
                assert.is_true(ok, tostring(response))
                assert.are.equal(case.status, response.status)
                if case.status == 503 then
                    assert.are.equal("All upstreams are temporarily unavailable for model: chat", response.body.error.message)
                end
            end)
        end
    end
end)

describe("routing trace metadata", function()
    local previous_kong, previous_ngx
    before_each(function()
        previous_kong, previous_ngx = _G.kong, _G.ngx
    end)
    after_each(function()
        _G.kong, _G.ngx = previous_kong, previous_ngx
    end)
    it("exports a bodyless rejection and its model before success-only usage", function()
        local values = {}
        _G.ngx = { var = { request_time = "0.01" } }
        _G.kong = {
            ctx = { plugin = { request_model = "not-configured" }, shared = { neutree_ai_gateway_model_routing = { request = {}, routing = {} } } },
            service = { response = { get_status = function() return nil end } },
            response = { get_status = function() return 400 end },
            node = { get_id = function() return "node-a" end },
            log = { set_serialize_value = function(k, v) values[k] = v end },
            client = { get_consumer = function() return nil end },
        }
        handler:log({ model_routes = {} })
        assert.are.equal("not-configured", values["ai.trace.request_model"])
        assert.are.equal("", values["ai.trace.upstream"])
        assert.are.equal("", values["ai.trace.upstream_model"])
        assert.is_nil(values["ai.trace.routing"])
        assert.is_nil(values["ai.trace.request_body"])
        assert.is_nil(values["ai.statistics.meta"])

        -- A failed upstream response still identifies the selected destination.
        kong.ctx.shared.neutree_ai_gateway_model_routing.routing.selected_target = {
            upstream = "provider", upstream_model = "mapped-model", api_key = "must-not-export",
        }
        handler:log({ model_routes = {} })
        assert.are.equal("provider", values["ai.trace.upstream"])
        assert.are.equal("mapped-model", values["ai.trace.upstream_model"])
        assert.is_nil(values["ai.trace.api_key"])
        assert.is_nil(values["ai.trace.routing"])
    end)
end)

describe("unmetered consumers", function()
    local previous_kong, previous_ngx
    before_each(function()
        previous_kong, previous_ngx = _G.kong, _G.ngx
    end)
    after_each(function()
        _G.kong, _G.ngx = previous_kong, previous_ngx
    end)

    local function log_success(consumer, shared)
        local values = {}
        local finished = false
        _G.ngx = { var = {} }
        _G.kong = {
            ctx = { plugin = {
                request_model = "m", response_model = "m", request_body_raw = "{}", response_body_raw = "{}",
                prompt_tokens = 1, completions_tokens = 1, total_tokens = 2,
                routing_state = {},
            }, shared = shared or {} },
            service = { response = { get_status = function() return 200 end } },
            log = { set_serialize_value = function(k, v) values[k] = v end },
            client = { get_consumer = function() return consumer end },
        }
        local routing = package.loaded["kong.plugins.neutree-ai-gateway.routing"]
        local finish = routing.finish
        routing.finish = function() finished = true end
        handler:log({})
        routing.finish = finish
        return values, finished
    end

    it("exports no usage or trace for a consumer tagged neutree-unmetered", function()
        local shared = {}
        local values, finished = log_success({ username = "neutree-alert-probe", tags = { "x", "neutree-unmetered" } }, shared)
        assert.is_true(finished, "routing state is still released")
        assert.are.same({}, values)
        assert.is_true(shared.neutree_unmetered, "flagged for neutree-ai-statistics")
    end)

    it("flags an unmetered consumer even when the request skipped the plugin", function()
        local shared = {}
        _G.kong = {
            ctx = { plugin = { skip = true }, shared = shared },
            client = { get_consumer = function() return { tags = { "neutree-unmetered" } } end },
        }
        handler:log({})
        assert.is_true(shared.neutree_unmetered)
    end)

    it("still exports usage and trace for other consumers", function()
        for _, consumer in ipairs({ { custom_id = "key-1" }, { custom_id = "key-2", tags = { "neutree-access-rules" } } }) do
            local values = log_success(consumer)
            assert.are.equal("{}", values["ai.trace.request_body"])
            assert.are.equal(2, values["ai.statistics.usage"].total_tokens)
        end
        local shared = {}
        local values = log_success(nil, shared)
        assert.are.equal(2, values["ai.statistics.usage"].total_tokens)
        assert.is_false(shared.neutree_unmetered)
    end)
end)

describe("set_upstream_target()", function()
    local previous_kong, previous_ngx, socket_loaded
    local calls

    before_each(function()
        previous_kong, previous_ngx = _G.kong, _G.ngx
        socket_loaded = package.loaded["socket"]
        -- Any use of LuaSocket's blocking resolver fails the test.
        package.loaded["socket"] = setmetatable({}, {
            __index = function() error("blocking socket resolver used") end,
        })
        calls = { dns = {}, headers = {}, cleared = {} }
        _G.ngx = { var = {} }
        _G.kong = {
            dns = {
                toip = function(host)
                    calls.dns[#calls.dns + 1] = host
                    if host == "missing.example" then
                        return nil, "name error"
                    end
                    return "10.0.0.7", 0
                end,
            },
            service = {
                set_target = function(host, port) calls.target = { host, port } end,
                request = {
                    set_scheme = function(scheme) calls.scheme = scheme end,
                    set_header = function(k, v) calls.headers[k] = v end,
                    clear_header = function(k) calls.cleared[k] = true end,
                },
            },
            response = { exit = function(status, body) return { status = status, body = body } end },
        }
    end)

    after_each(function()
        _G.kong, _G.ngx = previous_kong, previous_ngx
        package.loaded["socket"] = socket_loaded
    end)

    it("resolves a hostname with Kong's resolver and keeps the Host header", function()
        local ip = T.set_upstream_target({ host = "svc.ns.svc.cluster.local", port = 8000, scheme = "http" })
        assert.are.equal("10.0.0.7", ip)
        assert.are.same({ "svc.ns.svc.cluster.local" }, calls.dns)
        assert.are.same({ "10.0.0.7", 8000 }, calls.target)
        assert.are.equal("http", calls.scheme)
        assert.are.equal("svc.ns.svc.cluster.local", calls.headers["Host"])
        assert.are.equal("svc.ns.svc.cluster.local", ngx.var.upstream_host)
    end)

    it("connects to an IP literal directly without a lookup or Host override", function()
        local ip = T.set_upstream_target({ host = "192.0.2.10", port = 443, scheme = "https", auth_header = "Bearer k" })
        assert.are.equal("192.0.2.10", ip)
        assert.are.same({}, calls.dns)
        assert.are.same({ "192.0.2.10", 443 }, calls.target)
        assert.is_nil(calls.headers["Host"])
        assert.is_nil(ngx.var.upstream_host)
        assert.are.equal("Bearer k", calls.headers["Authorization"])
        assert.is_true(calls.cleared["Accept-Encoding"])
    end)

    it("returns 502 when the hostname does not resolve", function()
        local ip, response = T.set_upstream_target({ host = "missing.example", port = 80, scheme = "http" })
        assert.is_nil(ip)
        assert.are.equal(502, response.status)
        assert.are.equal("DNS resolution failed for upstream: missing.example (name error)", response.body.error.message)
        assert.is_nil(calls.target)
    end)
end)

describe("trusted front proxy routing", function()
    local old, finish
    local routing = package.loaded["kong.plugins.neutree-ai-gateway.routing"]
    before_each(function()
        old, finish = kong, routing.finish
    end)
    after_each(function()
        _G.kong, routing.finish = old, finish
    end)

    for _, tc in ipairs({
        { target = "alias", base = "/", suffix = "/v1/messages", media = "application/json", path = "/v1/messages" },
        { target = "alias", base = "/v1/", suffix = "/v1/messages", media = "application/json", path = "/v1/messages" },
        { target = "alias", internal = true, media = "multipart/form-data", path = "/backend/v1/audio/transcriptions" },
        { target = "alias", media = "application/json", path = "/backend/audio/transcriptions" },
        { target = "served", media = "application/json; charset=utf-8", path = "/backend/audio/transcriptions" },
        { target = "served", media = "multipart/form-data; boundary=abc", status = 400 },
    }) do
        it(tc.target .. " / " .. tc.media, function()
            local reads, cleared, encoded, path = 0, {}
            local shared = { neutree_internal_unpacked = true, neutree_request_model = "alias", neutree_request_stream = false }
            _G.kong = {
                ctx = {shared = shared, plugin = {}},
                client = {get_consumer = function() return nil end},
                request = {
                    get_path = function() return tc.suffix or "/v1/audio/transcriptions" end,
                    get_method = function() return "POST" end,
                    get_header = function() return tc.media end,
                    get_raw_body = function(limit)
                        assert.are.equal(16*1024*1024, limit)
                        reads = reads + 1
                        return '{"model":"alias", "tools":[], "metadata":{"z":1,"a":2}}'
                    end,
                },
                service = {set_target = function() end, request = {
                    set_scheme = function() end,
                    clear_header = function(k) cleared[k] = true end,
                    set_raw_body = function(data) encoded = data end,
                    set_path = function(value) path = value end,
                }},
                response = {exit = function(status) return status end},
            }
            local result = handler:access({ upstreams = {{
                host = "127.0.0.1", port = 80, path = tc.base or "/backend", name = "provider", internal = tc.internal,
                model_mapping = {alias = tc.target},
            }} })
            assert.are.equal(tc.status, result)
            assert.are.equal(tc.path, path)
            assert.are.equal(tc.target == "served" and not tc.status and 1 or 0, reads)
            if tc.target == "served" and not tc.status then
                assert.are.equal('{"model":"served", "tools":[], "metadata":{"z":1,"a":2}}', encoded)
            else
                assert.is_nil(encoded)
            end
            if not tc.status then
                assert.are.equal(not tc.internal, cleared["X-Neutree-Internal-Session"] == true)
            end
            assert.are.equal("provider", shared.neutree_selected_upstream)
            assert.are.equal(tc.target, shared.neutree_upstream_model)
            local released
            routing.finish = function(state) released = state end
            handler:header_filter({})
            handler:body_filter({})
            handler:log({})
            assert.are.equal(kong.ctx.plugin.routing_state, released)
            assert.is_table(released)
        end)
    end
end)
