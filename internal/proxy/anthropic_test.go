package proxy

import (
	"encoding/json/v2"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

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

func TestMessagesToolUseResponse(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, `{"id":"chatcmpl-2","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Oslo\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":8}}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"messages":[{"role":"user","content":"weather?"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	var got struct {
		Content []struct {
			Type  string         `json:"type"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.StopReason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", got.StopReason)
	}
	if len(got.Content) != 1 || got.Content[0].Type != "tool_use" || got.Content[0].ID != "call_1" ||
		got.Content[0].Name != "weather" || got.Content[0].Input["city"] != "Oslo" {
		t.Fatalf("content = %+v", got.Content)
	}
}

func TestMessagesUpstreamError(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusTooManyRequests, `{"error":{"message":"slow down","type":"rate_limit_error"}}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	var got struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Type != "error" || got.Error.Type != "rate_limit_error" || got.Error.Message != "slow down" {
		t.Fatalf("error body = %+v", got)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("ListRequests = %v, %v; want 1", requests, err)
	}
	if requests[0].Status != http.StatusTooManyRequests || !strings.Contains(requests[0].Error, "slow down") {
		t.Fatalf("audit row = %+v", requests[0])
	}
}

func TestMessagesModelGrant(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"up/other"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":10,"messages":[]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	var got struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Error.Type != "not_found_error" {
		t.Fatalf("error type = %q, want not_found_error", got.Error.Type)
	}
}

func TestMessagesUsageExcludesCache(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, `{"id":"chatcmpl-3","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40,"cache_write_tokens":10}}}`)
	p := f.addProvider(t, u)
	m, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, CacheWrite: 1.25e-6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	var got struct {
		Usage struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			CacheReadInput     int `json:"cache_read_input_tokens"`
			CacheCreationInput int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Usage.InputTokens != 50 || got.Usage.OutputTokens != 20 ||
		got.Usage.CacheReadInput != 40 || got.Usage.CacheCreationInput != 10 {
		t.Fatalf("usage = %+v, want input 50, output 20, cache read 40, cache write 10", got.Usage)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("ListRequests = %v, %v; want 1", requests, err)
	}
	r := requests[0]
	if r.TokensIn != 100 || r.TokensOut != 20 || r.TokensCacheRead != 40 || r.TokensCacheWrite != 10 {
		t.Fatalf("audit tokens = %+v", r)
	}
	wantCost := 50*1e-6 + 40*0.1e-6 + 10*1.25e-6 + 20*2e-6
	if r.Cost == nil || math.Abs(*r.Cost-wantCost) > 1e-12 {
		t.Fatalf("audit cost = %v, want %v", r.Cost, wantCost)
	}
}

func TestMessagesStreamingText(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, ""+
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"+
		"data: [DONE]\n\n")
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

func TestMessagesStreamingToolCall(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, ""+
		"data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"weather\",\"arguments\":\"\"}}]}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Oslo\\\"}\"}}]}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":7}}\n\n"+
		"data: [DONE]\n\n")
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"weather?"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)
	for _, want := range []string{
		`"type":"tool_use","id":"call_1","name":"weather","input":{}`,
		`"type":"input_json_delta","partial_json":"{\"city\":"`,
		`"type":"input_json_delta","partial_json":"\"Oslo\"}"`,
		`"stop_reason":"tool_use"`,
		`"output_tokens":7`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("stream missing %q:\n%s", want, s)
		}
	}
}

func TestMessagesStreamingToolNameLater(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, ""+
		"data: {\"id\":\"chatcmpl-3\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_9\",\"function\":{\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-3\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"lookup\",\"arguments\":\"1}\"}}]}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-3\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"+
		"data: [DONE]\n\n")
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"go"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)
	if !strings.Contains(s, `"type":"tool_use","id":"call_9","name":"lookup","input":{}`) {
		t.Fatalf("stream missing tool_use start with name:\n%s", s)
	}
	if !strings.Contains(s, `"partial_json":"{\"a\":"`) || !strings.Contains(s, `"partial_json":"1}"`) {
		t.Fatalf("stream missing buffered argument deltas:\n%s", s)
	}
}

func TestMessagesStreamingUpstreamError(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusBadRequest, `{"error":{"message":"bad stream","type":"invalid_request_error"}}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	var got struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Type != "error" || got.Error.Type != "invalid_request_error" || got.Error.Message != "bad stream" {
		t.Fatalf("error body = %+v", got)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("ListRequests = %v, %v; want 1", requests, err)
	}
	if requests[0].Status != http.StatusBadRequest || !strings.Contains(requests[0].Error, "bad stream") {
		t.Fatalf("audit row = %+v", requests[0])
	}
}

func TestMessagesStreamingAudit(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, ""+
		"data: {\"id\":\"chatcmpl-4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"+
		"data: {\"id\":\"chatcmpl-4\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":40,\"cache_write_tokens\":10}}}\n\n"+
		"data: [DONE]\n\n")
	p := f.addProvider(t, u)
	m, err := f.db.CreateModel(p.ID, "up/m", "claude/test", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, CacheWrite: 1.25e-6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	resp, err := f.post(t, "/v1/messages", `{"model":"claude/test","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)
	for _, want := range []string{`"input_tokens":50`, `"output_tokens":20`, `"cache_read_input_tokens":40`, `"cache_creation_input_tokens":10`} {
		if !strings.Contains(s, want) {
			t.Fatalf("stream missing %q:\n%s", want, s)
		}
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("ListRequests = %v, %v; want 1", requests, err)
	}
	r := requests[0]
	if r.TokensIn != 100 || r.TokensOut != 20 || r.TokensCacheRead != 40 || r.TokensCacheWrite != 10 {
		t.Fatalf("audit tokens = %+v", r)
	}
	wantCost := 50*1e-6 + 40*0.1e-6 + 10*1.25e-6 + 20*2e-6
	if r.Cost == nil || math.Abs(*r.Cost-wantCost) > 1e-12 {
		t.Fatalf("audit cost = %v, want %v", r.Cost, wantCost)
	}
}

func TestMessagesAuthErrorEnvelope(t *testing.T) {
	f := newFixture(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+"/v1/messages", strings.NewReader(`{"model":"x","max_tokens":1,"messages":[]}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-api-key", "goro-not-a-real-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	var got struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.UnmarshalRead(resp.Body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Type != "error" || got.Error.Type != "authentication_error" || got.Error.Message == "" {
		t.Fatalf("error body = %+v", got)
	}
}
