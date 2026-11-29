package proxy

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlawregiets/goro/internal/storage"
)

// streamCopy forwards SSE events as they arrive, capturing usage from any chunk
// that carries it. A usage-only chunk is dropped unless the client asked for it.
func streamCopy(w http.ResponseWriter, body io.Reader, clientWantsUsage bool) (usage, bool) {
	var (
		got    usage
		found  bool
		rc     = http.NewResponseController(w)
		reader = bufio.NewReaderSize(body, 64<<10)
		event  strings.Builder
	)

	// flushEvent writes one event followed by the blank line that terminates it.
	// SSE clients dispatch an event only on that blank line.
	flushEvent := func() bool {
		raw := event.String()
		event.Reset()
		if raw == "" {
			return true
		}
		if u, hasUsage, usageOnly := streamChunk(raw); hasUsage {
			got, found = u, true
			if usageOnly && !clientWantsUsage {
				return true
			}
		}
		if _, err := io.WriteString(w, raw+"\n"); err != nil {
			return false
		}
		_ = rc.Flush()
		return true
	}

	for {
		// A reader, not a scanner: an SSE event is as large as the model's chunk,
		// and a fixed token limit would silently end the stream mid-response.
		line, err := reader.ReadString('\n')
		if line != "" {
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if line == "" {
				if !flushEvent() {
					return got, found
				}
			} else {
				event.WriteString(line)
				event.WriteString("\n")
			}
		}
		if err != nil {
			// A transport failure mid-stream is worth a line in the log: the
			// client sees the response end normally. A canceled request is the
			// client hanging up, which happens on every user cancel or reconnect
			// and is not goro's business.
			if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				log.Printf("goro: upstream stream ended early: %v", err)
			}
			break
		}
	}
	flushEvent()
	return got, found
}

// streamChunk reports the usage carried by an SSE event and whether the chunk is
// the usage-only terminator (usage present, no choices).
func streamChunk(event string) (usage, bool, bool) {
	// SSE splits one payload across data: lines; join them back with newlines.
	// The space after "data:" is optional; upstreams send it both ways.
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
	payload := b.String()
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

	resp, err := p.openUpstream(r.Context(), provider, upstreamBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream request failed", "server_error", "")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		p.streamError(w, r, key, model, provider, resp, upstreamBody, injected, start)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Reverse proxies buffer responses by default; SSE needs them not to.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	u, found := streamCopy(w, resp.Body, clientWantsUsage)
	// No reported usage means an unknown cost, never a confident $0.
	var cost *float64
	if found {
		cost = p.priceAt(model.ID, start, u)
	}
	p.audit(key, model, u, cost, start, resp.StatusCode, "")
}

// streamError passes an upstream error through verbatim, retrying once without
// stream_options when Goro injected the field and the upstream rejected it.
func (p *Proxy) streamError(w http.ResponseWriter, r *http.Request, key storage.APIKey, model storage.Model, provider storage.Provider, resp *http.Response, upstreamBody []byte, injected bool, start time.Time) {
	// An error body is small; the cap only stops a hostile one from filling memory.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if injected && rejectsStreamOptions(resp.StatusCode, body) {
		stripped, err := withoutStreamOptions(upstreamBody)
		if err == nil {
			if retry, retryErr := p.openUpstream(r.Context(), provider, stripped); retryErr == nil {
				if retry.StatusCode < 400 {
					defer retry.Body.Close()
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("X-Accel-Buffering", "no")
					w.WriteHeader(retry.StatusCode)
					u, found := streamCopy(w, retry.Body, false)
					// Usage may be absent (nothing forced a usage chunk), but when
					// the upstream volunteered one it must be priced like any other.
					var cost *float64
					if found {
						cost = p.priceAt(model.ID, start, u)
					}
					p.audit(key, model, u, cost, start, retry.StatusCode, "")
					return
				}
				retry.Body.Close()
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
