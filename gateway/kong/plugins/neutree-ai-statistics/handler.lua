local cjson = require("cjson.safe")
local buffer = require("string.buffer")
local ai_shared = require("kong.llm.drivers.shared")
local ai_driver = require("kong.llm.drivers.openai")
local strip = require("kong.tools.string").strip

local AIStatisticsPluginHandler = {
    PRIORITY = 890,
    VERSION = "0.0.1",
}

local EMPTY = {}

local function is_table(v)
    return type(v) == "table"
end

-- Capture usage breakdown fields (cache / reasoning / cost) from an
-- OpenAI-compatible `usage` object into kong.ctx.plugin.
local function record_extended_usage(ctx, usage)
    if not is_table(usage) then
        return
    end
    if is_table(usage.prompt_tokens_details) then
        local ptd = usage.prompt_tokens_details
        if ptd.cached_tokens ~= nil then
            ctx.cache_read_tokens = ptd.cached_tokens
        end
        local cache_creation = ptd.cache_write_tokens or ptd.cache_creation_tokens
        if cache_creation ~= nil then
            ctx.cache_creation_tokens = cache_creation
        end
    end
    if is_table(usage.completion_tokens_details) and usage.completion_tokens_details.reasoning_tokens ~= nil then
        ctx.reasoning_tokens = usage.completion_tokens_details.reasoning_tokens
    end
    if usage.cost ~= nil then
        ctx.cost_usd = usage.cost
    end
end

local SUPPORTED_ROUTE_TYPES = {
    "/v1/chat/completions",
    "/v1/embeddings",
    "/v1/rerank",
}

local function detect_route_type(request_path)
    for _, rt in ipairs(SUPPORTED_ROUTE_TYPES) do
        if string.match(request_path, rt .. "$") then
            return rt
        end
    end
    return nil
end

-- copy from https://github.com/Kong/kong/blob/c415a933fc71865372c0891e7aa5421b10e85901/kong/llm/plugin/shared-filters/normalize-sse-chunk.lua#L25
-- get the token text from an event frame
local function get_token_text(event_t)
    -- get: event_t.choices[1]
    local first_choice = ((event_t or EMPTY).choices or EMPTY)[1] or EMPTY
    -- return:
    --   - event_t.choices[1].delta.content
    --   - event_t.choices[1].text
    --   - ""
    local token_text = (first_choice.delta or EMPTY).content or first_choice.text or ""
    return (type(token_text) == "string" and token_text) or ""
end

local function handle_json_response()
    local response_body = kong.service.response.get_raw_body()
    if response_body == nil then
        -- response body is nil, ignore
        return
    end

    local ai_response, err = cjson.decode(response_body)
    if err then
        -- not json format, ignore
        return
    end

    local route_type = kong.ctx.plugin.route_type

    kong.ctx.plugin.response_model = ai_response.model
    if ai_response.id ~= nil then
        kong.ctx.plugin.message_id = ai_response.id
    end
    if is_table(ai_response.usage) then
        if route_type == "/v1/chat/completions" then
            kong.ctx.plugin.completions_tokens = ai_response.usage.completion_tokens
            kong.ctx.plugin.prompt_tokens = ai_response.usage.prompt_tokens
            kong.ctx.plugin.total_tokens = ai_response.usage.total_tokens
        elseif route_type == "/v1/embeddings" then
            kong.ctx.plugin.prompt_tokens = ai_response.usage.prompt_tokens
            kong.ctx.plugin.total_tokens = ai_response.usage.total_tokens
        elseif route_type == "/v1/rerank" then
            kong.ctx.plugin.prompt_tokens = ai_response.usage.prompt_tokens
            kong.ctx.plugin.total_tokens = ai_response.usage.total_tokens
        end
        record_extended_usage(kong.ctx.plugin, ai_response.usage)
    end
end

local function handle_stream_response(conf, chunk, finished)
    local content_type = kong.service.response.get_header("Content-Type")
    local normalized_content_type = content_type and content_type:sub(1, (content_type:find(";") or 0) - 1)
    if normalized_content_type and normalized_content_type ~= "text/event-stream" then
        return true
    end

    local body_buffer = kong.ctx.plugin.sse_body_buffer

    if type(chunk) == "string" and chunk ~= "" then
        local events = ai_shared.frame_to_events(chunk, normalized_content_type)
        if not events then
            return
        end

        local frame_buffer = buffer.new()
        for _, event in ipairs(events) do
            local formatted, _, metadata = ai_driver.from_format(event, "", "stream/llm/v1/chat")
            if formatted and formatted ~= ai_shared._CONST.SSE_TERMINATOR then
                local event_t, err = cjson.decode(formatted)
                if not err then
                    if event_t.choices and #event_t.choices > 0 then
                        local token_t = get_token_text(event_t)
                        body_buffer:put(token_t)
                    end
                    if kong.ctx.plugin.response_model == nil and event_t.model then
                        kong.ctx.plugin.response_model = event_t.model
                    end
                    if event_t.id ~= nil then
                        kong.ctx.plugin.message_id = event_t.id
                    end
                    -- some upstream stream api return token usage in the last event, if exist, record it.
                    if is_table(event_t.usage) then
                        kong.ctx.plugin.prompt_tokens = event_t.usage.prompt_tokens
                        kong.ctx.plugin.completions_tokens = event_t.usage.completion_tokens
                        kong.ctx.plugin.total_tokens = event_t.usage.total_tokens
                        record_extended_usage(kong.ctx.plugin, event_t.usage)
                    end
                end
            end
        end
    end

    if finished and kong.ctx.plugin.total_tokens == nil and body_buffer ~= nil then
        -- in this, means upstream stream api never return token usage, so we need to calucate it.
        local response = body_buffer:get()
        local completion_tokens_count = math.ceil(#strip(response) / 4)
        kong.ctx.plugin.completions_tokens = completion_tokens_count
        kong.ctx.plugin.total_tokens = kong.ctx.plugin.completions_tokens + kong.ctx.plugin.prompt_tokens
    end
end

local function fail(code, msg)
    return kong.response.exit(code, msg and { error = { message = msg } } or nil)
end

function AIStatisticsPluginHandler:access(conf)
    local request_path = kong.request.get_path()
    local route_type

    if conf.route_type and type(conf.route_type) == "string" then
        -- IE: configured route_type, skip if not matching
        if not string.match(request_path, conf.route_type .. "$") then
            kong.ctx.plugin.skip = true
            return
        end
        route_type = conf.route_type
    else
        -- EE: no configured route_type, detect from request path
        route_type = detect_route_type(request_path)
        if not route_type then
            kong.ctx.plugin.skip = true
            return
        end
    end

    kong.ctx.plugin.route_type = route_type
    local content_type = kong.request.get_header("Content-Type") or "application/json"
    if string.find(content_type, "application/json", nil, true) then
        local request_body = kong.request.get_raw_body()
        if request_body == nil then
            return fail(400, "request body can not be null")
        end
        local ai_request, err = cjson.decode(request_body)
        if err then
            return fail(400, "request body is not json format")
        end
        kong.ctx.plugin.request_model = ai_request.model
        if not ai_request.stream then
            kong.service.request.enable_buffering()
        else
            -- stream mode will may not return token usage, so we need to calucate prompt_tokens and record it.
            local prompt_tokens, err = ai_shared.calculate_cost(ai_request or {}, {}, 1.0)
            if err then
              kong.log.err("unable to estimate request token cost: ", err)
              return fail(500)
            end
            kong.ctx.plugin.prompt_tokens = prompt_tokens
        end
    else
        return fail(400, "only support content-type is application/json")
    end
end

function AIStatisticsPluginHandler:body_filter(conf)
    if kong.ctx.plugin.skip then
        return
    end

    local response_status = kong.service.response.get_status()
    if response_status ~= 200 then
        return
    end

    handle_stream_response(conf, ngx.arg[1], ngx.arg[2])
end

function AIStatisticsPluginHandler:header_filter(conf)
    if kong.ctx.plugin.skip then
        return
    end

    local response_status = kong.service.response.get_status()
    if response_status ~= 200 then
        return
    end

    local content_type = kong.service.response.get_header("Content-Type")
    local normalized_content_type = content_type and content_type:sub(1, (content_type:find(";") or 0) - 1)
    if normalized_content_type and normalized_content_type == "text/event-stream" then
        kong.ctx.plugin.sse_body_buffer = buffer.new()
        return true
    end

    handle_json_response()
end

-- Requests of a consumer with this tag (the control plane's alert probe) are
-- left out of usage, billing and AI traces. Must match UnmeteredConsumerTag
-- in internal/gateway/kong_probe.go.
local UNMETERED_TAG = "neutree-unmetered"

local function is_unmetered_consumer()
    local c = kong.client.get_consumer()
    if not c or type(c.tags) ~= "table" then
        return false
    end
    for _, tag in ipairs(c.tags) do
        if tag == UNMETERED_TAG then
            return true
        end
    end
    return false
end

function AIStatisticsPluginHandler:log(conf)
    if kong.ctx.plugin.skip or is_unmetered_consumer() then
        return
    end

    local response_status = kong.service.response.get_status()
    if response_status ~= 200 then
        return
    end

    local meta = {
        plugin_id = conf.__plugin_id,
        request_model = kong.ctx.plugin.request_model,
        response_model = kong.ctx.plugin.response_model,
        message_id = kong.ctx.plugin.message_id,
    }

    kong.log.set_serialize_value("ai.statistics.meta", meta)

    local usage = {
        completion_tokens = kong.ctx.plugin.completions_tokens,
        prompt_tokens = kong.ctx.plugin.prompt_tokens,
        total_tokens = kong.ctx.plugin.total_tokens,
        -- Usage breakdown fields (nil when upstream did not provide them).
        cache_read_tokens = kong.ctx.plugin.cache_read_tokens,
        cache_creation_tokens = kong.ctx.plugin.cache_creation_tokens,
        reasoning_tokens = kong.ctx.plugin.reasoning_tokens,
        cost = kong.ctx.plugin.cost_usd,
    }

    kong.log.set_serialize_value("ai.statistics.usage",usage)
end

return AIStatisticsPluginHandler
