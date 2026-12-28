package proxy

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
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
