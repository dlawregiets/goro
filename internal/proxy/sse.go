package proxy

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlawregiets/goro/internal/storage"
)

// maxEventBytes bounds one buffered SSE event: a real one is far smaller, and
// an upstream that never terminates an event cannot exhaust memory.
const maxEventBytes = 16 << 20

// streamCopy forwards SSE events as they arrive, capturing usage from any chunk
// that carries it. A usage-only chunk is dropped unless the client asked for it.
// It returns the captured usage, whether any was seen, and the error that ended
// the stream early: nil for a clean end, a [DONE], or the client hanging up; the
// upstream's transport error when the response was truncated mid-generation.
func streamCopy(w http.ResponseWriter, body io.Reader, clientWantsUsage bool) (usage, bool, error) {
	var (
		got   usage
		found bool
		rc    = http.NewResponseController(w)
	)
	err := readEvents(body, func(raw string) (bool, error) {
		if u, hasUsage, usageOnly := streamChunk(raw); hasUsage {
			got, found = u, true
			if usageOnly && !clientWantsUsage {
				return false, nil
			}
		}
		if _, err := io.WriteString(w, raw+"\n"); err != nil {
			return true, nil
		}
		_ = rc.Flush()
		return isDoneEvent(raw), nil
	})
	return got, found, err
}

// readEvents reads SSE events from body and calls fn with each complete event
// (without the trailing blank line). fn returns stop=true to end the read
// early, or an error to end it with that error. A final [DONE] fragment without
// a blank line is still delivered. The reader's own error is returned unless fn
// stopped early or the stream ended cleanly.
func readEvents(body io.Reader, fn func(event string) (stop bool, err error)) error {
	reader := bufio.NewReaderSize(body, 64<<10)
	var event strings.Builder
	dispatch := func() (stop bool, err error) {
		raw := event.String()
		event.Reset()
		if raw == "" {
			return false, nil
		}
		return fn(raw)
	}

	for {
		// ReadSlice, not ReadString: a line longer than the read buffer comes
		// back in bounded chunks, so an upstream that never sends a newline
		// cannot grow memory past one buffer plus the event cap.
		line, err := reader.ReadSlice('\n')
		if len(line) > 0 {
			if errors.Is(err, bufio.ErrBufferFull) {
				// A line still in progress: assemble it without adding line
				// breaks the upstream did not send.
				event.WriteString(string(line))
				if event.Len() > maxEventBytes {
					return fmt.Errorf("SSE event exceeded %d MiB without a blank line", maxEventBytes>>20)
				}
				continue
			}
			trimmed := strings.TrimSuffix(string(line), "\n")
			trimmed = strings.TrimSuffix(trimmed, "\r")
			if trimmed == "" {
				stop, fnErr := dispatch()
				if stop || fnErr != nil {
					return fnErr
				}
			} else {
				event.WriteString(trimmed)
				event.WriteString("\n")
				if event.Len() > maxEventBytes {
					return fmt.Errorf("SSE event exceeded %d MiB without a blank line", maxEventBytes>>20)
				}
			}
		}
		if err != nil {
			// SSE clients dispatch only blank-line-terminated events, so a
			// fragment at the end is discarded — except the odd upstream that
			// sends its final [DONE] without the blank line.
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				if isDoneEvent(event.String()) {
					_, _ = dispatch()
				}
				return nil
			}
			// An upstream transport failure truncates the generation; return it
			// so the audit row can say so instead of recording a clean success.
			return err
		}
	}
}

// dataPayload joins an SSE event's data lines, the payload a client dispatches.
// The space after "data:" is optional; upstreams send it both ways.
func dataPayload(event string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(event, "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !ok {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimSpace(data))
	}
	return b.String()
}

// isDoneEvent reports whether a complete event is the stream's [DONE] marker.
func isDoneEvent(event string) bool {
	return dataPayload(event) == "[DONE]"
}

// streamChunk reports the usage carried by an SSE event and whether the chunk is
// the usage-only terminator (usage present, no choices).
func streamChunk(event string) (usage, bool, bool) {
	payload := dataPayload(event)
	if !strings.Contains(payload, `"usage"`) {
		return usage{}, false, false
	}
	var chunk struct {
		Choices []struct{}   `json:"choices"`
		Usage   *usageFields `json:"usage"`
	}
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil || chunk.Usage == nil {
		return usage{}, false, false
	}
	return chunk.Usage.usage(), true, len(chunk.Choices) == 0
}

// stream performs the streaming call, including the stream_options compat
// retry, and audits the result. clientWantsUsage reports whether the client
// asked for usage-only stream events.
func (p *Proxy) stream(w http.ResponseWriter, r *http.Request, model storage.Model, provider storage.Provider, upstreamBody []byte, injected, clientWantsUsage bool, start time.Time) {
	key := apiKeyFrom(r)

	resp, err := p.openUpstream(r.Context(), model, provider, upstreamBody, r.Header, key.UserID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream request failed", "server_error", "")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		// Redirects are never followed, so a 3xx is the upstream's answer,
		// not a stream opening; anything but 2xx goes through the error path.
		p.streamError(w, r, key, model, provider, resp, upstreamBody, injected, start)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Reverse proxies buffer responses by default; SSE needs them not to.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	u, found, copyErr := streamCopy(w, resp.Body, clientWantsUsage)
	// No reported usage means an unknown cost, never a confident $0. A
	// truncated stream stays a 200 on the wire (the headers are long gone),
	// but the audit row must say what actually happened.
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

// streamError passes an upstream error through verbatim, retrying once without
// stream_options when Goro injected the field and the upstream rejected it.
func (p *Proxy) streamError(w http.ResponseWriter, r *http.Request, key storage.APIKey, model storage.Model, provider storage.Provider, resp *http.Response, upstreamBody []byte, injected bool, start time.Time) {
	// An error body is small; the cap only stops a hostile one from filling
	// memory. A read failure or an oversized body is logged rather than
	// silently passed off as the upstream's answer.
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
					u, found, copyErr := streamCopy(w, retry.Body, false)
					// Usage may be absent (nothing forced a usage chunk), but when
					// the upstream volunteered one it must be priced like any other.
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
				// The retry failed too: its status and body are what the client
				// must see and the audit must record, not the stale first
				// rejection.
				resp, body = retry, readErrorBody(retry)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	p.audit(key, model, usage{}, nil, start, resp.StatusCode, truncateError(body))
}

// rejectsStreamOptions reports whether an upstream error is about stream_options.
func rejectsStreamOptions(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "stream_options")
}

// withoutStreamOptions returns the body with stream_options removed. Raw
// values keep untouched fields byte-exact, like rewriteBody: float64 would
// round big integers.
func withoutStreamOptions(upstreamBody []byte) ([]byte, error) {
	var payload map[string]jsontext.Value
	if err := json.Unmarshal(upstreamBody, &payload); err != nil {
		return nil, err
	}
	delete(payload, "stream_options")
	return json.Marshal(payload)
}

// truncateError keeps a short summary of an upstream error for the audit log.
// The cut lands on a rune boundary so the stored text stays valid UTF-8.
func truncateError(body []byte) string {
	const limit = 500
	if len(body) <= limit {
		return string(body)
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return string(body[:cut])
}
