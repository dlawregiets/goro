package proxy

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/dlawregiets/goro/internal/storage"
)

// anthropicRequest is the subset of an Anthropic Messages request Goro reads.
type anthropicRequest struct {
	Model         string               `json:"model"`
	MaxTokens     int                  `json:"max_tokens"`
	System        jsontext.Value       `json:"system"`
	Messages      []anthropicMessage   `json:"messages"`
	Tools         []anthropicTool      `json:"tools"`
	ToolChoice    *anthropicToolChoice `json:"tool_choice"`
	Temperature   *float64             `json:"temperature"`
	TopP          *float64             `json:"top_p"`
	StopSequences []string             `json:"stop_sequences"`
	Stream        bool                 `json:"stream"`
}

type anthropicMessage struct {
	Role    string         `json:"role"`
	Content jsontext.Value `json:"content"`
}

type anthropicBlock struct {
	Type      string                `json:"type"`
	Text      string                `json:"text"`
	Source    *anthropicImageSource `json:"source"`
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Input     jsontext.Value        `json:"input"`
	ToolUseID string                `json:"tool_use_id"`
	Content   jsontext.Value        `json:"content"`
	IsError   bool                  `json:"is_error"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema jsontext.Value `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// chatMessage is one OpenAI chat-completions message.
type chatMessage struct {
	Role       string         `json:"role"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Content    any            `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatToolFunc `json:"function"`
}

type chatToolFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  jsontext.Value `json:"parameters,omitempty"`
}

type chatToolChoiceFunction struct {
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

// chatBody is the OpenAI chat-completions request Goro sends upstream.
type chatBody struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
	Stop        []string      `json:"stop,omitempty"`
	Tools       []chatTool    `json:"tools,omitempty"`
	ToolChoice  any           `json:"tool_choice,omitempty"`
	Stream      bool          `json:"stream,omitempty"`
}

// parseAnthropicRequest decodes an Anthropic Messages request body.
func parseAnthropicRequest(body []byte) (anthropicRequest, error) {
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return anthropicRequest{}, err
	}
	return req, nil
}

// chatBody converts the Anthropic request into an OpenAI chat-completions body,
// keeping the alias as model so the existing rewriteBody path resolves it.
func (r anthropicRequest) chatBody() ([]byte, error) {
	body := chatBody{
		Model:       r.Model,
		MaxTokens:   r.MaxTokens,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		Stop:        r.StopSequences,
		Stream:      r.Stream,
	}
	if sys := systemText(r.System); sys != "" {
		body.Messages = append(body.Messages, chatMessage{Role: "system", Content: sys})
	}
	for _, m := range r.Messages {
		msgs, err := m.chatMessages()
		if err != nil {
			return nil, err
		}
		body.Messages = append(body.Messages, msgs...)
	}
	for _, t := range r.Tools {
		body.Tools = append(body.Tools, chatTool{
			Type: "function",
			Function: chatToolFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			},
		})
	}
	if r.ToolChoice != nil {
		body.ToolChoice = r.ToolChoice.chat()
	}
	return json.Marshal(body)
}

// systemText reads the system field, which is either a string or an array of
// text blocks.
func systemText(raw jsontext.Value) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
		return ""
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// chatMessages converts one Anthropic message into one or more OpenAI messages.
func (m anthropicMessage) chatMessages() ([]chatMessage, error) {
	raw := bytes.TrimSpace(m.Content)
	if len(raw) == 0 || string(raw) == "null" {
		return []chatMessage{{Role: m.Role, Content: ""}}, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []chatMessage{{Role: m.Role, Content: s}}, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	if m.Role == "assistant" {
		return []chatMessage{assistantMessage(blocks)}, nil
	}
	return userMessages(m.Role, blocks), nil
}

// assistantMessage turns assistant text and tool_use blocks into one OpenAI
// assistant message. Thinking blocks are dropped.
func assistantMessage(blocks []anthropicBlock) chatMessage {
	var texts []string
	var calls []chatToolCall
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		case "tool_use":
			args := bytes.TrimSpace(b.Input)
			if len(args) == 0 || string(args) == "null" {
				args = []byte("{}")
			}
			calls = append(calls, chatToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: chatFunctionCall{Name: b.Name, Arguments: string(args)},
			})
		}
	}
	msg := chatMessage{Role: "assistant", ToolCalls: calls}
	if len(texts) > 0 {
		msg.Content = strings.Join(texts, "")
	}
	return msg
}

// userMessages turns user blocks into tool messages (one per tool_result) and a
// user message for any remaining text or image blocks.
func userMessages(role string, blocks []anthropicBlock) []chatMessage {
	var out []chatMessage
	var parts []chatContentPart
	var texts []string
	hasImage := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			out = append(out, chatMessage{
				Role:       "tool",
				ToolCallID: b.ToolUseID,
				Content:    toolResultText(b.Content),
			})
		case "text":
			if b.Text != "" {
				texts = append(texts, b.Text)
				parts = append(parts, chatContentPart{Type: "text", Text: b.Text})
			}
		case "image":
			if b.Source == nil {
				continue
			}
			url := b.Source.URL
			if b.Source.Type == "base64" {
				url = "data:" + b.Source.MediaType + ";base64," + b.Source.Data
			}
			if url != "" {
				hasImage = true
				parts = append(parts, chatContentPart{Type: "image_url", ImageURL: &chatImageURL{URL: url}})
			}
		}
	}
	if hasImage {
		out = append(out, chatMessage{Role: role, Content: parts})
	} else if len(texts) > 0 {
		out = append(out, chatMessage{Role: role, Content: strings.Join(texts, "")})
	}
	return out
}

// toolResultText reads a tool_result content field, which is a string or an
// array of text blocks.
func toolResultText(raw jsontext.Value) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
		return ""
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "")
}

// chat maps an Anthropic tool_choice to the OpenAI form.
func (c *anthropicToolChoice) chat() any {
	switch c.Type {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		var choice chatToolChoiceFunction
		choice.Type = "function"
		choice.Function.Name = c.Name
		return choice
	}
	return nil
}

// chatResponse is the subset of an OpenAI chat-completions response Goro reads.
type chatResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageFields `json:"usage"`
}

type anthropicTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicToolUseBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type anthropicResponse struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []any          `json:"content"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        anthropicUsage `json:"usage"`
}

type anthropicErrorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// messages serves POST /v1/messages: Anthropic Messages in, OpenAI chat
// completions upstream, Anthropic Messages out.
func (p *Proxy) messages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	key := apiKeyFrom(r)

	body, err := readCapped(r.Body, maxRequestBody)
	if errors.Is(err, errResponseTooLarge) {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	req, err := parseAnthropicRequest(body)
	if err != nil || req.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON request body")
		return
	}

	user, err := p.keyUser(r)
	if err != nil {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "internal error")
		return
	}
	model, provider, err := p.route(req.Model, user)
	if errors.Is(err, storage.ErrNotFound) {
		writeAnthropicError(w, http.StatusNotFound, "not_found_error", "model "+req.Model+" not found")
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "internal error")
		return
	}

	chatReq, err := req.chatBody()
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body")
		return
	}
	upstreamBody, _, err := p.rewriteBody(chatReq, model, provider, req.Stream)
	if err != nil {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "internal error")
		return
	}

	if req.Stream {
		writeAnthropicError(w, http.StatusNotImplemented, "api_error", "streaming not supported yet")
		return
	}

	status, respBody, err := p.forward(r.Context(), model, provider, upstreamBody, r.Header, key.UserID)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}
	u, usageFound := extractUsage(respBody)
	var cost *float64
	if usageFound {
		cost = p.priceAt(model.ID, start, u)
	}
	errMsg := ""
	if status >= 400 {
		errMsg = truncateError(respBody)
	}
	p.audit(key, model, u, cost, start, status, errMsg)
	if status >= 400 {
		writeAnthropicUpstreamError(w, status, respBody)
		return
	}
	out, err := chatToAnthropic(respBody, req.Model)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

// chatToAnthropic converts an OpenAI chat-completions response into an
// Anthropic message, reporting the alias the client asked for as model.
func chatToAnthropic(respBody []byte, alias string) ([]byte, error) {
	var resp chatResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, err
	}
	out := anthropicResponse{
		ID:         resp.ID,
		Type:       "message",
		Role:       "assistant",
		Model:      alias,
		Content:    []any{},
		StopReason: "end_turn",
	}
	if out.ID == "" {
		out.ID = "msg_" + uuid.New().String()
	}
	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if choice.Message.Content != "" {
			out.Content = append(out.Content, anthropicTextBlock{Type: "text", Text: choice.Message.Content})
		}
		for _, tc := range choice.Message.ToolCalls {
			id := tc.ID
			if id == "" {
				id = "toolu_" + uuid.New().String()
			}
			out.Content = append(out.Content, anthropicToolUseBlock{
				Type: "tool_use", ID: id, Name: tc.Function.Name, Input: toolInput(tc.Function.Arguments),
			})
		}
		out.StopReason = anthropicStopReason(choice.FinishReason)
	}
	if resp.Usage != nil {
		u := resp.Usage.usage()
		out.Usage = anthropicUsage{
			InputTokens:              max(u.In-u.CacheRead-u.CacheWrite, 0),
			OutputTokens:             u.Out,
			CacheReadInputTokens:     u.CacheRead,
			CacheCreationInputTokens: u.CacheWrite,
		}
	}
	return json.Marshal(out)
}

// toolInput parses a tool call's arguments JSON into an object, falling back to
// an empty object so the Anthropic block always carries one.
func toolInput(args string) map[string]any {
	var input map[string]any
	if err := json.Unmarshal([]byte(args), &input); err != nil || input == nil {
		return map[string]any{}
	}
	return input
}

// anthropicStopReason maps an OpenAI finish_reason to an Anthropic stop_reason.
func anthropicStopReason(reason string) string {
	switch reason {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	default:
		return "end_turn"
	}
}

// anthropicErrorType maps an HTTP status to an Anthropic error type.
func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == 529:
		return "overloaded_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// writeAnthropicError writes an Anthropic-shaped error response.
func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	var body anthropicErrorBody
	body.Type = "error"
	body.Error.Type = typ
	body.Error.Message = msg
	writeJSON(w, status, body)
}

// writeAnthropicUpstreamError converts an upstream OpenAI error body into the
// Anthropic error envelope, keeping the upstream status.
func writeAnthropicUpstreamError(w http.ResponseWriter, status int, body []byte) {
	msg := truncateError(body)
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
		msg = envelope.Error.Message
	}
	writeAnthropicError(w, status, anthropicErrorType(status), msg)
}
