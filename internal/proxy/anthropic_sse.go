package proxy

import (
	"encoding/json/v2"
	"io"
	"log"
	"net/http"
	"time"
	"uuid"

	"github.com/dlawregiets/goro/internal/storage"
)

// anthropicStreamMessage is the message object in a message_start event.
type anthropicStreamMessage struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []any          `json:"content"`
	StopReason   *string        `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        anthropicUsage `json:"usage"`
}

type anthropicMessageStartEvent struct {
	Type    string                 `json:"type"`
	Message anthropicStreamMessage `json:"message"`
}

type anthropicContentBlockStartEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type anthropicContentBlockDeltaEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta any    `json:"delta"`
}

type anthropicContentBlockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type anthropicMessageDeltaEvent struct {
	Type  string `json:"type"`
	Delta struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
	} `json:"delta"`
	Usage anthropicUsage `json:"usage"`
}

type anthropicMessageStopEvent struct {
	Type string `json:"type"`
}

type anthropicTextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicInputJSONDelta struct {
	Type        string `json:"type"`
	PartialJSON string `json:"partial_json"`
}

type anthropicErrorEvent struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// anthropicToolState tracks one streamed OpenAI tool call as it becomes an
// Anthropic tool_use content block.
type anthropicToolState struct {
	index   int
	id      string
	name    string
	pending string
	started bool
	closed  bool
}

// anthropicStream turns OpenAI chat-completion chunks into Anthropic SSE events.
type anthropicStream struct {
	w          http.ResponseWriter
	rc         *http.ResponseController
	alias      string
	id         string
	started    bool
	nextIndex  int
	textIndex  int
	tools      map[int]*anthropicToolState
	toolOrder  []int
	stopReason string
	usage      usage
	usageFound bool
}

// streamAnthropic performs the streaming /v1/messages call, retrying once
// without stream_options when Goro injected it and the upstream rejected it,
// and audits the result.
func (p *Proxy) streamAnthropic(w http.ResponseWriter, r *http.Request, model storage.Model, provider storage.Provider, upstreamBody []byte, injected bool, alias string, start time.Time) {
	key := apiKeyFrom(r)

	resp, err := p.openUpstream(r.Context(), model, provider, upstreamBody, r.Header, key.UserID)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		p.streamAnthropicError(w, r, key, model, provider, resp, upstreamBody, injected, alias, start)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	u, found, copyErr := translateStream(w, resp.Body, alias)
	errMsg := ""
	if copyErr != nil {
		errMsg = "stream ended early: " + copyErr.Error()
	}
	var cost *float64
	if found {
		cost = p.priceAt(model.ID, start, u)
	}
	p.audit(key, model, u, cost, start, resp.StatusCode, errMsg)
}

// streamAnthropicError passes an upstream error back in the Anthropic error
// envelope, retrying once without stream_options when Goro injected the field
// and the upstream rejected it.
func (p *Proxy) streamAnthropicError(w http.ResponseWriter, r *http.Request, key storage.APIKey, model storage.Model, provider storage.Provider, resp *http.Response, upstreamBody []byte, injected bool, alias string, start time.Time) {
	readErrorBody := func(r *http.Response) []byte {
		body, readErr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if readErr != nil {
			log.Printf("goro: read upstream error body: %v", readErr)
		} else if len(body) == 1<<20 {
			log.Printf("goro: upstream error body exceeded %d bytes; truncated", 1<<20)
		}
		r.Body.Close()
		return body
	}
	body := readErrorBody(resp)

	if injected && rejectsStreamOptions(resp.StatusCode, body) {
		stripped, err := withoutStreamOptions(upstreamBody)
		if err == nil {
			if retry, retryErr := p.openUpstream(r.Context(), model, provider, stripped, r.Header, key.UserID); retryErr == nil {
				if retry.StatusCode < 300 {
					defer retry.Body.Close()
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("X-Accel-Buffering", "no")
					w.WriteHeader(retry.StatusCode)
					u, found, copyErr := translateStream(w, retry.Body, alias)
					var cost *float64
					if found {
						cost = p.priceAt(model.ID, start, u)
					}
					errMsg := ""
					if copyErr != nil {
						errMsg = "stream ended early: " + copyErr.Error()
					}
					p.audit(key, model, u, cost, start, retry.StatusCode, errMsg)
					return
				}
				resp, body = retry, readErrorBody(retry)
			}
		}
	}

	writeAnthropicUpstreamError(w, resp.StatusCode, body)
	p.audit(key, model, usage{}, nil, start, resp.StatusCode, truncateError(body))
}

// translateStream reads OpenAI SSE chunks from body and writes Anthropic SSE
// events to w. It returns the captured usage and whether any was seen.
func translateStream(w http.ResponseWriter, body io.Reader, alias string) (usage, bool, error) {
	s := &anthropicStream{
		w:         w,
		rc:        http.NewResponseController(w),
		alias:     alias,
		textIndex: -1,
		tools:     make(map[int]*anthropicToolState),
	}
	err := readEvents(body, func(raw string) (bool, error) {
		payload := dataPayload(raw)
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			return true, nil
		}
		if err := s.handleChunk(payload); err != nil {
			return false, err
		}
		return false, nil
	})
	if err != nil {
		var ev anthropicErrorEvent
		ev.Type = "error"
		ev.Error.Type = "api_error"
		ev.Error.Message = "stream ended early: " + err.Error()
		_ = s.writeEvent("error", ev)
		return s.usage, s.usageFound, err
	}
	if err := s.finish(); err != nil {
		return s.usage, s.usageFound, err
	}
	return s.usage, s.usageFound, nil
}

// writeEvent writes one Anthropic SSE event and flushes it.
func (s *anthropicStream) writeEvent(name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(s.w, "event: "+name+"\ndata: "+string(data)+"\n\n"); err != nil {
		return err
	}
	_ = s.rc.Flush()
	return nil
}

// ensureStarted emits message_start once, before the first content block.
func (s *anthropicStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	if s.id == "" {
		s.id = "msg_" + uuid.New().String()
	}
	return s.writeEvent("message_start", anthropicMessageStartEvent{
		Type: "message_start",
		Message: anthropicStreamMessage{
			ID: s.id, Type: "message", Role: "assistant", Model: s.alias,
			Content: []any{}, Usage: anthropicUsage{},
		},
	})
}

// closeText closes the open text block, if any.
func (s *anthropicStream) closeText() error {
	if s.textIndex == -1 {
		return nil
	}
	idx := s.textIndex
	s.textIndex = -1
	return s.writeEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: idx})
}

// closeTools closes every open tool block.
func (s *anthropicStream) closeTools() error {
	for _, i := range s.toolOrder {
		st := s.tools[i]
		if st.started && !st.closed {
			if err := s.writeEvent("content_block_stop", anthropicContentBlockStopEvent{Type: "content_block_stop", Index: st.index}); err != nil {
				return err
			}
			st.closed = true
		}
	}
	return nil
}

// startTool opens a tool_use content block and flushes any buffered arguments.
func (s *anthropicStream) startTool(st *anthropicToolState) error {
	if st.id == "" {
		st.id = "toolu_" + uuid.New().String()
	}
	st.index = s.nextIndex
	s.nextIndex++
	st.started = true
	st.closed = false
	if err := s.writeEvent("content_block_start", anthropicContentBlockStartEvent{
		Type: "content_block_start", Index: st.index,
		ContentBlock: anthropicToolUseBlock{Type: "tool_use", ID: st.id, Name: st.name, Input: map[string]any{}},
	}); err != nil {
		return err
	}
	if st.pending != "" {
		if err := s.writeEvent("content_block_delta", anthropicContentBlockDeltaEvent{
			Type: "content_block_delta", Index: st.index,
			Delta: anthropicInputJSONDelta{Type: "input_json_delta", PartialJSON: st.pending},
		}); err != nil {
			return err
		}
		st.pending = ""
	}
	return nil
}

// handleChunk translates one OpenAI chat-completion chunk into Anthropic events.
func (s *anthropicStream) handleChunk(payload string) error {
	var chunk struct {
		ID      string `json:"id"`
		Choices []struct {
			Delta struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *usageFields `json:"usage"`
	}
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		return nil
	}
	if chunk.ID != "" && s.id == "" {
		s.id = chunk.ID
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage.usage()
		s.usageFound = true
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]

	if choice.Delta.Content != "" {
		if err := s.ensureStarted(); err != nil {
			return err
		}
		if err := s.closeTools(); err != nil {
			return err
		}
		if s.textIndex == -1 {
			s.textIndex = s.nextIndex
			s.nextIndex++
			if err := s.writeEvent("content_block_start", anthropicContentBlockStartEvent{
				Type: "content_block_start", Index: s.textIndex,
				ContentBlock: anthropicTextBlock{Type: "text", Text: ""},
			}); err != nil {
				return err
			}
		}
		if err := s.writeEvent("content_block_delta", anthropicContentBlockDeltaEvent{
			Type: "content_block_delta", Index: s.textIndex,
			Delta: anthropicTextDelta{Type: "text_delta", Text: choice.Delta.Content},
		}); err != nil {
			return err
		}
	}

	for _, tc := range choice.Delta.ToolCalls {
		if err := s.ensureStarted(); err != nil {
			return err
		}
		if err := s.closeText(); err != nil {
			return err
		}
		st := s.tools[tc.Index]
		if st == nil {
			st = &anthropicToolState{index: -1}
			s.tools[tc.Index] = st
			s.toolOrder = append(s.toolOrder, tc.Index)
		}
		if tc.ID != "" {
			st.id = tc.ID
		}
		if tc.Function.Name != "" {
			st.name = tc.Function.Name
		}
		if st.closed {
			st.started = false
			st.closed = false
		}
		if !st.started && st.name != "" {
			if err := s.startTool(st); err != nil {
				return err
			}
		}
		if tc.Function.Arguments != "" {
			if st.started {
				if err := s.writeEvent("content_block_delta", anthropicContentBlockDeltaEvent{
					Type: "content_block_delta", Index: st.index,
					Delta: anthropicInputJSONDelta{Type: "input_json_delta", PartialJSON: tc.Function.Arguments},
				}); err != nil {
					return err
				}
			} else {
				st.pending += tc.Function.Arguments
			}
		}
	}

	if choice.FinishReason != nil && *choice.FinishReason != "" {
		s.stopReason = anthropicStopReason(*choice.FinishReason)
	}
	return nil
}

// finish closes open blocks and emits message_delta and message_stop.
func (s *anthropicStream) finish() error {
	if err := s.ensureStarted(); err != nil {
		return err
	}
	if err := s.closeText(); err != nil {
		return err
	}
	for _, i := range s.toolOrder {
		st := s.tools[i]
		if !st.started && !st.closed {
			if err := s.startTool(st); err != nil {
				return err
			}
		}
	}
	if err := s.closeTools(); err != nil {
		return err
	}

	reason := s.stopReason
	if reason == "" {
		reason = "end_turn"
	}
	u := s.usage
	var ev anthropicMessageDeltaEvent
	ev.Type = "message_delta"
	ev.Delta.StopReason = reason
	ev.Usage = anthropicUsage{
		InputTokens:              max(u.In-u.CacheRead-u.CacheWrite, 0),
		OutputTokens:             u.Out,
		CacheReadInputTokens:     u.CacheRead,
		CacheCreationInputTokens: u.CacheWrite,
	}
	if err := s.writeEvent("message_delta", ev); err != nil {
		return err
	}
	return s.writeEvent("message_stop", anthropicMessageStopEvent{Type: "message_stop"})
}
