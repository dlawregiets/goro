package proxy

import (
	"net/http"
	"strings"
	"testing"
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
