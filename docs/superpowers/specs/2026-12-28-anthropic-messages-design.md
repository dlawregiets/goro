# Anthropic Messages endpoint (`/v1/messages`) — design

Issue: #41.

## Intent

Let harnesses and SDKs that speak the Anthropic Messages API use Goro as their
gateway, with the same API keys, model aliases, per-user grants, audit rows and
price snapshots as `/v1/chat/completions`. Goro translates between the Anthropic
shape and the OpenAI chat-completions shape it already sends upstream, so every
configured provider (OpenAI-compatible, OpenRouter, Claude models served through
them) works without new provider kinds or schema changes.

## Goals

- `POST /v1/messages` accepts Anthropic Messages requests (streaming and
  non-streaming) and returns Anthropic-shaped responses and SSE events.
- Same authentication, alias routing, user model grants, audit accounting and
  cost pricing as `/v1/chat/completions`.
- Works with the existing provider configuration; no storage migration and no
  admin UI change.
- Anthropic SDK clients that send `x-api-key` instead of `Authorization: Bearer`
  authenticate on the proxy routes.

## Non-goals

- An Anthropic-native provider kind (passthrough to `/v1/messages` upstreams).
- `/v1/messages/count_tokens`, batch API, files API.
- Anthropic `thinking` / `redacted_thinking` blocks (dropped on request; not
  emitted on response).
- Anthropic-shaped `GET /v1/models`; the existing OpenAI-shaped list stays.
- Prompt-caching `anthropic-beta` headers and `cache_control` markers.

## Approaches considered

1. **Translate Anthropic Messages ↔ OpenAI chat completions** (chosen). Works
   with every existing provider, no schema or admin change. Cost: a request,
   response and SSE translation layer with tests.
2. **Passthrough for an Anthropic provider kind.** Smaller translation surface,
   but only works with Anthropic-native upstreams and needs a schema migration
   for `providers.kind`, admin UI support and a models.dev picker change.

## Request translation

`POST /v1/messages` body → OpenAI chat-completions body:

- `model` stays the Goro alias; the existing `route` and `rewriteBody` logic
  resolves it to the upstream model, applies the model's default temperature,
  OpenRouter allowlist and `stream_options` injection.
- `system` (string or text blocks) becomes a leading `system` message.
- `messages`:
  - `user` string → `{role:"user", content: string}`.
  - `user` blocks: `text` → text content; `image` → `image_url` with a data URL
    (base64 source) or the URL source; `tool_result` → one `{role:"tool",
    tool_call_id, content}` message per block (text blocks joined; other block
    types ignored). Text/image blocks in the same user message follow the tool
    messages as a `user` message.
  - `assistant` string → `{role:"assistant", content: string}`.
  - `assistant` blocks: `text` joined into `content`; `tool_use` → `tool_calls`
    entries with `id`, `type:"function"`, `function:{name, arguments:
    JSON(input)}`; `thinking`/`redacted_thinking` dropped.
- `max_tokens`, `temperature`, `top_p` pass through; `stop_sequences` → `stop`;
  `top_k` and `metadata` dropped.
- `tools` → `[{type:"function", function:{name, description, parameters:
  input_schema}}]`.
- `tool_choice`: `auto` → `"auto"`, `any` → `"required"`, `none` → `"none"`,
  `{type:"tool", name}` → `{type:"function", function:{name}}`.
- `stream` passes through; Goro injects `stream_options.include_usage` for
  streams as it already does.

## Response translation

Non-streaming OpenAI response → Anthropic message:

- `id`: upstream id, or `msg_` + UUID when absent; `type:"message"`,
  `role:"assistant"`, `model`: the alias the client requested.
- `content`: a `text` block when `message.content` is non-empty, then one
  `tool_use` block per `tool_calls` entry (`input` parsed from the arguments
  JSON; `{}` when it is not a JSON object).
- `stop_reason`: `stop` → `end_turn`, `length` → `max_tokens`, `tool_calls` →
  `tool_use`, anything else → `end_turn`; `stop_sequence: null`.
- `usage`: `input_tokens = max(prompt - cache_read - cache_write, 0)`,
  `output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`.
- Upstream errors keep their HTTP status and become
  `{"type":"error","error":{"type":...,"message":...}}` with the type mapped
  from the status (400 invalid_request_error, 401 authentication_error, 403
  permission_error, 404 not_found_error, 429 rate_limit_error, 5xx api_error).
  Local errors (bad JSON, unknown model, missing key) use the same envelope.

## Streaming translation

OpenAI SSE chunks → Anthropic SSE events:

- `message_start` once, before the first content block, with the message id,
  requested alias and `usage:{input_tokens:0, output_tokens:0}` (OpenAI reports
  usage only at the end).
- Text deltas: `content_block_start` (`text`), `content_block_delta`
  (`text_delta`), `content_block_stop` when the block ends.
- Tool-call deltas: one content block per OpenAI tool index; `content_block_start`
  (`tool_use` with id and name) on the first fragment, `input_json_delta` for
  argument fragments, `content_block_stop` at the end. A fragment that arrives
  before the tool name is buffered until the name is known.
- On finish: close open blocks, emit `message_delta` with the mapped
  `stop_reason` and `usage:{output_tokens, input_tokens, cache_read_input_tokens,
  cache_creation_input_tokens}`, then `message_stop`.
- A mid-stream upstream failure emits an Anthropic `error` event and ends the
  stream; the audit row records the error.
- The existing bounded SSE reader in `sse.go` is shared with the OpenAI
  passthrough so both paths keep the same event-size and truncation handling.

## Accounting and auth

- Audit rows and cost use the same `extractUsage` / `priceAt` / `audit` path as
  `/v1/chat/completions`; the usage captured from the upstream OpenAI response
  or stream is what gets billed.
- `auth` accepts `x-api-key` when no `Authorization: Bearer` header is present,
  so Anthropic SDK clients work. `anthropic-version` is ignored.

## Files

- `internal/proxy/anthropic.go`: request/response translation and the
  `/v1/messages` handler.
- `internal/proxy/anthropic_sse.go`: OpenAI-chunk → Anthropic-event stream
  translator.
- `internal/proxy/sse.go`: shared event reader extracted from `streamCopy`.
- `internal/proxy/proxy.go`: route registration and `x-api-key` auth fallback.
- `internal/proxy/anthropic_test.go`: translation, streaming, errors, grants,
  audit and cost tests.
- `README.md`, `CHANGELOG.md`: document the endpoint and its limits.
