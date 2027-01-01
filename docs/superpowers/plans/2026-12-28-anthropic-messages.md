# Anthropic Messages Endpoint Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `POST /v1/messages` to Goro, translating Anthropic Messages requests and responses (streaming and non-streaming) to and from the OpenAI chat-completions shape Goro already proxies.

**Architecture:** A new `internal/proxy/anthropic.go` translates the Anthropic request body into an OpenAI chat body, reuses the existing `route`, `rewriteBody`, `forward`, `openUpstream`, `priceAt` and `audit` paths, and translates the OpenAI response back. `internal/proxy/anthropic_sse.go` translates OpenAI SSE chunks into Anthropic SSE events, sharing a bounded event reader extracted from `sse.go`. Auth also accepts `x-api-key`.

**Tech Stack:** Go 1.27, `encoding/json/v2`, `encoding/json/jsontext`, standard library `net/http`, existing SQLite storage.

**Spec:** `docs/superpowers/specs/2026-12-28-anthropic-messages-design.md`

## Global Constraints

- No new dependencies; standard library and existing packages only.
- No storage schema change and no admin UI change.
- Existing `/v1/chat/completions`, `/v1/models`, `/v1/usage` behavior stays unchanged.
- `gofmt -l .` prints nothing; `go vet ./...`, `golangci-lint run ./...`, `go test -race ./...`, `go build ./...` pass.
- Tests are table-driven with `t.Run` where a case table fits; never use `time.Sleep` to synchronize.

## Review Focus

- A request with `x-api-key` and no `Authorization` header authenticates; an invalid `x-api-key` gets 401.
- Anthropic `tool_result` blocks in a user message become `tool` messages before any remaining user text, and assistant `tool_use` blocks become `tool_calls` with JSON-string arguments.
- A streamed tool call whose first chunk has an id but no name yet must still produce a valid `tool_use` block once the name arrives.
- An upstream error status on `/v1/messages` returns the Anthropic error envelope with the upstream status, and the audit row records that status and error text.
- Usage reported to the client and billed in the audit row excludes cache tokens from `input_tokens` (no double counting).

---

### Task 1: Accept `x-api-key` on proxy routes

**Files:**
- Modify: `internal/proxy/proxy.go`
- Test: `internal/proxy/anthropic_test.go` (new)

**Interfaces:**
- Consumes: existing `auth` middleware and `fixture` test helper.
- Produces: `auth` accepts `x-api-key` when no `Authorization: Bearer` token is present.

- [ ] **Step 1: Write the failing test**

In `internal/proxy/anthropic_test.go`:

```go
func TestAuthAcceptsXAPIKey(t *testing.T) {
	f := newFixture(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-api-key", f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-api-key", "goro-not-a-real-key")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models invalid: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid x-api-key: status = %d, want 401", resp.StatusCode)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/proxy -run TestAuthAcceptsXAPIKey -count=1`
Expected: FAIL with `status = 401, want 200`.

- [ ] **Step 3: Implement the fallback in `auth`**

In `internal/proxy/proxy.go`, replace the token extraction:

```go
token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
if !ok || token == "" {
	token = r.Header.Get("x-api-key")
}
if token == "" {
	writeError(w, http.StatusUnauthorized, "missing API key", "invalid_request_error", "invalid_api_key")
	return
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/proxy -run TestAuthAcceptsXAPIKey -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy/proxy.go internal/proxy/anthropic_test.go
git commit -m "feat(proxy): accept x-api-key on proxy routes"
```

---

### Task 2: Translate Anthropic request to OpenAI chat body

**Files:**
- Create: `internal/proxy/anthropic.go`
- Test: `internal/proxy/anthropic_test.go`

**Interfaces:**
- Produces:
  - `type anthropicRequest struct` with fields `Model string`, `MaxTokens int`, `System jsontext.Value`, `Messages []anthropicMessage`, `Tools []anthropicTool`, `ToolChoice *anthropicToolChoice`, `Temperature *float64`, `TopP *float64`, `StopSequences []string`, `Stream bool`.
  - `func parseAnthropicRequest(body []byte) (anthropicRequest, error)`
  - `func (r anthropicRequest) chatBody() ([]byte, error)` returning an OpenAI chat-completions JSON body whose `model` is `r.Model`.

- [ ] **Step 1: Write the failing tests**

Add to `internal/proxy/anthropic_test.go`:

```go
func TestAnthropicToChatBody(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string // substring of the OpenAI body
	}{
		{
			name: "system and user string",
			in:   `{"model":"claude","max_tokens":100,"system":"be brief","messages":[{"role":"user","content":"hi"}]}`,
			want: `"role":"system","content":"be brief"`,
		},
		{
			name: "assistant tool_use becomes tool_calls",
			in:   `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"weather?"},{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"toolu_1","name":"weather","input":{"city":"Oslo"}}]}]}`,
			want: `"tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Oslo\"}"}}]`,
		},
		{
			name: "tool_result becomes tool message",
			in:   `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"sunny"}]}]}`,
			want: `"role":"tool","tool_call_id":"toolu_1","content":"sunny"`,
		},
		{
			name: "tools and tool_choice",
			in:   `{"model":"claude","max_tokens":100,"messages":[],"tools":[{"name":"weather","description":"d","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`,
			want: `"tool_choice":"required"`,
		},
		{
			name: "stop_sequences and sampling",
			in:   `{"model":"claude","max_tokens":50,"temperature":0.5,"top_p":0.9,"top_k":40,"stop_sequences":["END"],"messages":[]}`,
			want: `"stop":["END"]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := parseAnthropicRequest([]byte(tc.in))
			if err != nil {
				t.Fatalf("parseAnthropicRequest: %v", err)
			}
			body, err := req.chatBody()
			if err != nil {
				t.Fatalf("chatBody: %v", err)
			}
			if !strings.Contains(string(body), tc.want) {
				t.Fatalf("body = %s, want substring %s", body, tc.want)
			}
		})
	}
}
```

Also assert in the same test (or a second test) that `top_k` and `metadata` are absent and that an image block becomes an `image_url` data URL:

```go
func TestAnthropicToChatImageAndDroppedFields(t *testing.T) {
	req, err := parseAnthropicRequest([]byte(`{"model":"claude","max_tokens":10,"top_k":40,"metadata":{"user_id":"u"},"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`))
	if err != nil {
		t.Fatalf("parseAnthropicRequest: %v", err)
	}
	body, err := req.chatBody()
	if err != nil {
		t.Fatalf("chatBody: %v", err)
	}
	s := string(body)
	if strings.Contains(s, "top_k") || strings.Contains(s, "metadata") {
		t.Fatalf("body kept dropped fields: %s", s)
	}
	if !strings.Contains(s, `"image_url":{"url":"data:image/png;base64,AAAA"}`) {
		t.Fatalf("body missing image_url: %s", s)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/proxy -run 'TestAnthropicToChat' -count=1`
Expected: FAIL (undefined `parseAnthropicRequest`).

- [ ] **Step 3: Implement the translation in `internal/proxy/anthropic.go`**

Implement `parseAnthropicRequest` (unmarshal with `encoding/json/v2`; `System` and block `Content`/`Input` as `jsontext.Value`), and `chatBody`:

- `system`: string or array of `{type:"text",text}` blocks joined with `"\n"` → leading `{"role":"system","content":...}`.
- `messages`: for each message, decode `Content` as string or block array:
  - user string → `{"role":"user","content":s}`.
  - user blocks: `tool_result` → `{"role":"tool","tool_call_id":...,"content":<joined text>}`; `text`/`image` → user content parts (`text` part or `image_url` part with data URL for base64 or `source.url`); emit tool messages first, then a user message if any parts remain.
  - assistant string → `{"role":"assistant","content":s}`.
  - assistant blocks: join `text` blocks; `tool_use` → `tool_calls` entry with `id`, `type:"function"`, `function:{name, arguments: string(input)}` (use `"{}"` when input is empty); drop `thinking`/`redacted_thinking`.
- top-level: `model`, `max_tokens` when > 0, `temperature`, `top_p`, `stop` from `stop_sequences`, `tools` as `[{type:"function",function:{name,description,parameters:input_schema}}]`, `tool_choice` mapped (`auto`→`"auto"`, `any`→`"required"`, `none`→`"none"`, `tool`→`{type:"function",function:{name}}`), `stream` when true. Drop `top_k` and `metadata`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/proxy -run 'TestAnthropicToChat' -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy/anthropic.go internal/proxy/anthropic_test.go
git commit -m "feat(proxy): translate Anthropic requests to OpenAI chat bodies"
```

---

### Task 3: Non-streaming `POST /v1/messages` handler and response translation

**Files:**
- Modify: `internal/proxy/anthropic.go`, `internal/proxy/proxy.go`
- Test: `internal/proxy/anthropic_test.go`

**Interfaces:**
- Consumes: `parseAnthropicRequest`, `chatBody`, `route`, `rewriteBody`, `forward`, `extractUsage`, `priceAt`, `audit`, `truncateError`, `writeJSON`.
- Produces:
  - `func (p *Proxy) messages(w http.ResponseWriter, r *http.Request)`
  - `func chatToAnthropic(respBody []byte, alias string) ([]byte, error)`
  - `func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string)`
  - `func anthropicErrorType(status int) string`
  - `func writeAnthropicUpstreamError(w http.ResponseWriter, status int, body []byte)`
  - Route `POST /v1/messages` registered in `Proxy.Handler()`.

- [ ] **Step 1: Write the failing tests**

Add to `internal/proxy/anthropic_test.go`:

```go
func TestMessagesNonStreaming(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, `{"id":"chatcmpl-1","model":"up/m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Type != "message" || got.Role != "assistant" || got.Model != "claude/test" {
		t.Fatalf("message = %+v", got)
	}
	if len(got.Content) != 1 || got.Content[0].Type != "text" || got.Content[0].Text != "hello" {
		t.Fatalf("content = %+v", got.Content)
	}
	if got.StopReason != "end_turn" || got.Usage.InputTokens != 10 || got.Usage.OutputTokens != 5 {
		t.Fatalf("stop/usage = %+v", got)
	}
	if u.gotModel != "up/m" {
		t.Fatalf("upstream model = %q, want up/m", u.gotModel)
	}
}
```

Add a tool-call response test asserting `tool_use` block with parsed `input` and `stop_reason:"tool_use"`, an upstream-error test asserting the Anthropic error envelope and status, and a model-grant test asserting 404 `not_found_error` for a restricted user.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/proxy -run 'TestMessages' -count=1`
Expected: FAIL (404 or undefined symbols).

- [ ] **Step 3: Implement handler, response translation and errors**

In `internal/proxy/proxy.go` register:

```go
mux.Handle("POST /v1/messages", p.auth(http.HandlerFunc(p.messages)))
```

In `internal/proxy/anthropic.go`:

- `messages`: read capped body, parse request, require non-empty `model` (400 `invalid_request_error`), resolve user and `route` (404 `not_found_error` on `storage.ErrNotFound`), build `chatBody`, call `rewriteBody`, then for non-streaming call `forward`, extract usage, price, audit (same as `chatCompletions`), and on upstream status >= 400 call `writeAnthropicUpstreamError`; otherwise `chatToAnthropic` and write JSON.
- `chatToAnthropic`: parse OpenAI response; `id` from upstream or `msg_`+UUID; `model` = alias; content blocks: text when non-empty, `tool_use` per `tool_calls` (arguments parsed into an object, `{}` on failure); `stop_reason` mapping (`stop`→`end_turn`, `length`→`max_tokens`, `tool_calls`→`tool_use`, else `end_turn`); `usage` with `input_tokens = max(In-CacheRead-CacheWrite, 0)`, `output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`.
- `anthropicErrorType` maps 400/401/403/404/429/529/5xx as in the spec; `writeAnthropicError` writes `{"type":"error","error":{"type":...,"message":...}}`; `writeAnthropicUpstreamError` extracts the OpenAI error message when present, else `truncateError(body)`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/proxy -run 'TestMessages' -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy/anthropic.go internal/proxy/proxy.go internal/proxy/anthropic_test.go
git commit -m "feat(proxy): serve non-streaming POST /v1/messages"
```

---

### Task 4: Extract the bounded SSE event reader

**Files:**
- Modify: `internal/proxy/sse.go`
- Test: existing `internal/proxy/sse_test.go` must stay green.

**Interfaces:**
- Produces: `func readEvents(body io.Reader, fn func(event string) (stop bool, err error)) error` in `sse.go`.
- `streamCopy` keeps its exact signature and behavior, implemented on top of `readEvents`.

- [ ] **Step 1: Run the existing SSE tests as the baseline**

Run: `go test ./internal/proxy -run 'TestStream' -count=1`
Expected: PASS.

- [ ] **Step 2: Refactor `streamCopy` to use `readEvents`**

Move the line-reading/event-assembly loop (including `maxEventBytes`, `ReadSlice`, the `[DONE]` fragment handling and the EOF/`context.Canceled` handling) into `readEvents`. `fn` receives each complete event without the trailing blank line; returning `stop=true` ends the read with a nil error; returning an error ends it with that error. `streamCopy` passes a callback that captures usage, drops the usage-only chunk unless `clientWantsUsage`, writes `raw+"\n"`, flushes, and returns `isDoneEvent(raw)` as `stop`.

- [ ] **Step 3: Run the SSE tests to verify behavior is unchanged**

Run: `go test ./internal/proxy -run 'TestStream' -count=1`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add internal/proxy/sse.go
git commit -m "refactor(proxy): share the bounded SSE event reader"
```

---

### Task 5: Streaming `POST /v1/messages` translation

**Files:**
- Create: `internal/proxy/anthropic_sse.go`
- Modify: `internal/proxy/anthropic.go`
- Test: `internal/proxy/anthropic_test.go`

**Interfaces:**
- Consumes: `readEvents`, `streamChunk`/`usageFields`, `rejectsStreamOptions`, `withoutStreamOptions`, `openUpstream`, `priceAt`, `audit`.
- Produces:
  - `func (p *Proxy) streamAnthropic(w http.ResponseWriter, r *http.Request, model storage.Model, provider storage.Provider, upstreamBody []byte, injected bool, alias string, start time.Time)`
  - `type anthropicStream struct` with `writeEvent(name string, v any) error`, `handleChunk(payload string) error`, `finish() error`.

- [ ] **Step 1: Write the failing streaming tests**

Add to `internal/proxy/anthropic_test.go`:

```go
func TestMessagesStreamingText(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, "")
	u.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)
	for _, want := range []string{
		"event: message_start",
		`"type":"text_delta","text":"hel"`,
		`"type":"text_delta","text":"lo"`,
		"event: content_block_stop",
		"event: message_delta",
		`"stop_reason":"end_turn"`,
		`"output_tokens":5`,
		"event: message_stop",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("stream missing %q:\n%s", want, s)
		}
	}
}
```

Add a tool-call streaming test (id+name in the first chunk, arguments split across chunks → `content_block_start` with `tool_use`, `input_json_delta` fragments, `stop_reason:"tool_use"`), an upstream-error test (status 400 → Anthropic error JSON, audit row status 400), and an audit test asserting the recorded tokens and cost match the streamed usage.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/proxy -run 'TestMessagesStreaming' -count=1`
Expected: FAIL (stream not translated).

- [ ] **Step 3: Implement `anthropic_sse.go` and wire streaming in `messages`**

In `messages`, when `req.Stream` is true call `p.streamAnthropic(...)`.

`streamAnthropic` mirrors `stream`: open upstream, on status >= 300 read the error body (capped), retry once without `stream_options` when `injected && rejectsStreamOptions`, else write the Anthropic error envelope and audit; on success set SSE headers and translate with `readEvents`, capturing usage from each chunk, then audit with `priceAt` and any stream error.

`anthropicStream` emits `event: <name>\ndata: <json>\n\n` and flushes each event:

- `message_start` once before the first content block, with the upstream id (or `msg_`+UUID), the alias, empty content and `usage:{input_tokens:0, output_tokens:0}`.
- Text: open a text block on the first text delta, emit `text_delta` deltas, close it before a tool block or at finish.
- Tools: one block per OpenAI tool index; buffer argument fragments until the tool name is known, then emit `content_block_start` (`tool_use` with id and name), `input_json_delta` fragments, and `content_block_stop` at finish.
- Finish: close open blocks, emit `message_delta` with the mapped `stop_reason` and `usage:{output_tokens, input_tokens, cache_read_input_tokens, cache_creation_input_tokens}`, then `message_stop`.
- A mid-stream read error emits an Anthropic `error` event and ends the stream; the audit row records `stream ended early: ...`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/proxy -run 'TestMessages' -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy/anthropic_sse.go internal/proxy/anthropic.go internal/proxy/anthropic_test.go
git commit -m "feat(proxy): stream Anthropic Messages responses"
```

---

### Task 6: Documentation and full gates

**Files:**
- Modify: `README.md`, `CHANGELOG.md`

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: Document the endpoint**

In `README.md`, add a short section under Notes (or after the API key section) stating: `POST /v1/messages` accepts Anthropic Messages requests (streaming and non-streaming) and translates them to the configured OpenAI-compatible providers; `x-api-key` works as well as `Authorization: Bearer`; `top_k`, `metadata` and thinking blocks are dropped; `GET /v1/models` stays OpenAI-shaped.

In `CHANGELOG.md` under `## [Unreleased]` → `### Added`, add a line for `POST /v1/messages`.

- [ ] **Step 2: Run the full quality gates**

Run:
```sh
go fix ./...
gofmt -l .
go vet ./...
golangci-lint run ./...
govulncheck ./...
go test -race ./...
go build ./...
```
Expected: `gofmt` prints nothing, lint reports 0 issues, govulncheck finds no vulnerabilities, all tests pass, build exits 0.

- [ ] **Step 3: Commit**

```bash
git add README.md CHANGELOG.md
git commit -m "docs: document the Anthropic Messages endpoint"
```
