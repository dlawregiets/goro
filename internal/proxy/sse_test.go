package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/dlawregiets/goro/internal/storage"
)

// sseUpstream fakes a streaming OpenAI-compatible server.
type sseUpstream struct {
	*httptest.Server

	mu                 sync.Mutex
	bodies             []string
	rejectOpts         bool // reject stream_options with 400
	rejectOther        bool // reject with an unrelated 400
	slow               bool // emit slowly so the client can disconnect
	crlf               bool // terminate SSE lines with CRLF
	usageOnFinalChoice bool // attach usage to the last choice-bearing chunk
	usageAlways        bool // send a usage chunk even without stream_options
	bigChunk           int  // size of one oversized single-event payload
}

func newSSEUpstream(t *testing.T) *sseUpstream {
	t.Helper()
	u := &sseUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(body))
		rejectOpts, rejectOther, slow := u.rejectOpts, u.rejectOther, u.slow
		crlf, usageOnFinalChoice := u.crlf, u.usageOnFinalChoice
		usageAlways := u.usageAlways
		bigChunk := u.bigChunk
		u.mu.Unlock()

		var payload struct {
			StreamOptions any `json:"stream_options"`
		}
		_ = json.Unmarshal(body, &payload)

		switch {
		case rejectOpts && payload.StreamOptions != nil:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"stream_options is not supported by this provider"}}`)
			return
		case rejectOther:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"messages: field required"}}`)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)

		events := []string{
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"}}]}\n\n",
		}
		// A real upstream only reports usage when it was asked to.
		if payload.StreamOptions != nil || usageAlways {
			events = append(events,
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":40,\"prompt_tokens_details\":{\"cached_tokens\":25}}}\n\n")
		}
		if bigChunk > 0 {
			// One event whose payload dwarfs any sane line buffer.
			events = append(events,
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\""+strings.Repeat("B", bigChunk)+"\"}}]}\n\n")
		}
		if usageOnFinalChoice {
			// The final choice-bearing chunk carries usage; no usage-only chunk.
			events[len(events)-1] = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":40}}\n\n"
		}
		events = append(events, "data: [DONE]\n\n")

		for _, event := range events {
			if crlf {
				event = strings.ReplaceAll(event, "\n", "\r\n")
			}
			if _, err := io.WriteString(w, event); err != nil {
				return
			}
			_ = rc.Flush()
			if slow {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *sseUpstream) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

func (f *fixture) addSSEModel(t *testing.T, u *sseUpstream) storage.Model {
	t.Helper()
	p := f.addProvider(t, &upstream{Server: u.Server})
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	return m
}

const streamBody = `{"model":"up/m","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// streamGet posts a streaming request and returns the full client-visible body.
func (f *fixture) streamGet(t *testing.T, body string) (string, int) {
	t.Helper()
	resp, err := f.post(t, "/v1/chat/completions", body)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	return string(raw), resp.StatusCode
}

// TestStreamCopyLogsOnlyUpstreamFailures pins the line that used to fire on
// every user cancel: a canceled request is routine, a truncated one is not.
func TestStreamCopyLogsOnlyUpstreamFailures(t *testing.T) {
	event := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	for _, tc := range []struct {
		name    string
		err     error
		wantLog bool
	}{
		{"client cancel", context.Canceled, false},
		{"upstream truncation", io.ErrUnexpectedEOF, true},
	} {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		body := io.MultiReader(strings.NewReader(event), iotest.ErrReader(tc.err))
		streamCopy(httptest.NewRecorder(), body, false)
		log.SetOutput(os.Stderr)
		if got := logged.Len() > 0; got != tc.wantLog {
			t.Errorf("%s: logged = %v, want %v (%q)", tc.name, got, tc.wantLog, logged.String())
		}
	}
}

func TestStreamStripsUsageChunk(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	m := f.addSSEModel(t, u)

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !strings.Contains(got, `"content":"he"`) || !strings.Contains(got, `"content":"llo"`) {
		t.Fatalf("content chunks missing: %q", got)
	}
	if !strings.Contains(got, "[DONE]") {
		t.Fatalf("[DONE] missing: %q", got)
	}
	if strings.Contains(got, `"usage"`) {
		t.Fatalf("client received the injected usage chunk: %q", got)
	}

	calls := u.calls()
	if len(calls) != 1 {
		t.Fatalf("upstream called %d times, want 1", len(calls))
	}
	if !strings.Contains(calls[0], `"include_usage":true`) {
		t.Fatalf("upstream body lacks stream_options injection: %s", calls[0])
	}

	requests, err := f.db.ListRequests(0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	r := requests[0]
	if r.ModelID != m.ID || r.TokensIn != 100 || r.TokensOut != 40 || r.TokensCacheRead != 25 {
		t.Fatalf("audit row = %+v", r)
	}
	if r.Status != 200 {
		t.Fatalf("audit status = %d, want 200", r.Status)
	}
}

func TestStreamKeepsUsageChunkWhenClientAsks(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	f.addSSEModel(t, u)

	body := `{"model":"up/m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`
	got, status := f.streamGet(t, body)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !strings.Contains(got, `"usage"`) {
		t.Fatalf("client asked for usage but did not receive it: %q", got)
	}

	calls := u.calls()
	if len(calls) != 1 {
		t.Fatalf("upstream called %d times, want 1", len(calls))
	}
	if strings.Count(calls[0], "stream_options") != 1 {
		t.Fatalf("stream_options set more than once: %s", calls[0])
	}
}

func TestStreamRetriesWithoutStreamOptions(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	f.addSSEModel(t, u)

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the compat retry; body %s", status, got)
	}
	if !strings.Contains(got, `"content":"he"`) || !strings.Contains(got, "[DONE]") {
		t.Fatalf("content did not stream after retry: %q", got)
	}

	calls := u.calls()
	if len(calls) != 2 {
		t.Fatalf("upstream called %d times, want 2 (one retry)", len(calls))
	}
	if !strings.Contains(calls[0], "stream_options") {
		t.Fatalf("first attempt lacked stream_options: %s", calls[0])
	}
	if strings.Contains(calls[1], "stream_options") {
		t.Fatalf("retry still carried stream_options: %s", calls[1])
	}

	requests, err := f.db.ListRequests(0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 || requests[0].TokensIn != 0 {
		t.Fatalf("audit rows = %+v, want one row with zero tokens", requests)
	}
}

func TestStreamDoesNotRetryUnrelatedError(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOther = true
	f.addSSEModel(t, u)

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 passthrough", status)
	}
	if !strings.Contains(got, "messages: field required") {
		t.Fatalf("error body not passed through: %q", got)
	}
	if calls := u.calls(); len(calls) != 1 {
		t.Fatalf("upstream called %d times, want exactly 1 (no retry)", len(calls))
	}

	requests, err := f.db.ListRequests(0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 || requests[0].Status != 400 {
		t.Fatalf("audit rows = %+v, want one 400 row", requests)
	}
}

func TestStreamDoesNotStripClientStreamOptions(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	f.addSSEModel(t, u)

	body := `{"model":"up/m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`
	got, status := f.streamGet(t, body)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 passthrough", status)
	}
	if !strings.Contains(got, "stream_options is not supported") {
		t.Fatalf("error body not passed through: %q", got)
	}
	if calls := u.calls(); len(calls) != 1 {
		t.Fatalf("upstream called %d times, want 1 (client field is sacred)", len(calls))
	}
}

func TestStreamAuditsOnClientDisconnect(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.slow = true
	f.addSSEModel(t, u)

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.srv.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+f.key)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	buf := make([]byte, 64)
	if _, err := io.ReadFull(resp.Body, buf); err != nil && err != io.ErrUnexpectedEOF {
		t.Logf("first read: %v", err)
	}
	cancel()
	resp.Body.Close()

	deadline := time.Now().Add(3 * time.Second)
	for {
		requests, err := f.db.ListRequests(0, 10)
		if err != nil {
			t.Fatalf("ListRequests: %v", err)
		}
		if len(requests) == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no audit row written after client disconnect (rows=%d)", len(requests))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStreamForwardedChunksMatchUpstreamBytes(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	f.addSSEModel(t, u)

	got, _ := f.streamGet(t, streamBody)
	if !bytes.Contains([]byte(got), []byte(`{"choices":[{"index":0,"delta":{"content":"he"}}]}`)) {
		t.Fatalf("content chunk bytes were rewritten: %q", got)
	}
}

// TestStreamEventFraming pins the exact bytes a spec-compliant SSE client must
// receive: each event ends with a blank line, and stripping must not merge
// events.
func TestStreamEventFraming(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	f.addSSEModel(t, u)

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}

	want := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"}}]}\n\n" +
		"data: [DONE]\n\n"
	if got != want {
		t.Fatalf("stream framing wrong\n got: %q\nwant: %q", got, want)
	}
}

// TestStreamCRLFUpstream covers upstreams that terminate lines with CRLF.
func TestStreamCRLFUpstream(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	f.addSSEModel(t, u)
	u.mu.Lock()
	u.crlf = true
	u.mu.Unlock()

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	want := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"}}]}\n\n" +
		"data: [DONE]\n\n"
	if got != want {
		t.Fatalf("CRLF stream framing wrong\n got: %q\nwant: %q", got, want)
	}
}

// TestStreamCapturesUsageOnContentChunk covers upstreams that attach usage to
// the final chunk that still carries choices.
func TestStreamCapturesUsageOnContentChunk(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	m := f.addSSEModel(t, u)
	u.mu.Lock()
	u.usageOnFinalChoice = true
	u.mu.Unlock()

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	// The chunk carries content, so it passes through byte-for-byte: Goro only
	// strips the usage-only chunk it caused.
	if !strings.Contains(got, `"finish_reason":"stop"`) {
		t.Fatalf("content chunk was rewritten: %q", got)
	}
	if strings.Count(got, `"usage"`) != 1 {
		t.Fatalf("stream framing disturbed the chunk: %q", got)
	}

	requests, err := f.db.ListRequests(0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	r := requests[0]
	if r.ModelID != m.ID || r.TokensIn != 100 || r.TokensOut != 40 {
		t.Fatalf("audit row did not capture usage from a choice-bearing chunk: %+v", r)
	}
}

// TestStreamLargeEvent covers a single SSE event larger than the old 4 MiB
// scanner limit: it must be forwarded whole, not silently end the stream.
func TestStreamLargeEvent(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	f.addSSEModel(t, u)
	const size = 5 << 20
	u.mu.Lock()
	u.bigChunk = size
	u.mu.Unlock()

	got, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if n := strings.Count(got, "B"); n != size {
		t.Fatalf("forwarded %d of %d payload bytes: the large event truncated the stream", n, size)
	}
	if !strings.HasSuffix(got, "data: [DONE]\n\n") {
		t.Fatalf("stream ended before [DONE]: %q", got[len(got)-80:])
	}

	requests, err := f.db.ListRequests(0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 || requests[0].TokensIn != 100 {
		t.Fatalf("audit row = %+v, want the usage chunk after the large event", requests)
	}
}

// TestStreamChunkAcceptsDataWithoutSpace covers upstreams that send
// "data:{...}" — legal SSE, and without the space the old parser saw no usage at
// all, so the audit row recorded zero tokens.
func TestStreamChunkAcceptsDataWithoutSpace(t *testing.T) {
	event := "data:{\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}"
	u, found, usageOnly := streamChunk(event)
	if !found {
		t.Fatal("streamChunk found no usage in a data: event without a space")
	}
	if u.In != 10 || u.Out != 5 {
		t.Fatalf("usage = %+v, want in 10 / out 5", u)
	}
	if !usageOnly {
		t.Fatal("usage-only chunk with no choices not recognised")
	}
}

// TestTruncateErrorKeepsValidUTF8 covers the audit summary of an upstream error:
// cutting at a byte offset can split a multi-byte character, leaving invalid
// UTF-8 in the database and in the UI.
func TestTruncateErrorKeepsValidUTF8(t *testing.T) {
	// 499 ASCII bytes then a 3-byte rune straddling the 500-byte limit.
	body := append(bytes.Repeat([]byte("a"), 499), []byte("€")...)
	got := truncateError(body)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateError produced invalid UTF-8: %q", got)
	}
	if len(got) > 500 {
		t.Fatalf("truncateError returned %d bytes, want at most 500", len(got))
	}
}

// TestStreamRetryPreservesBigIntegers pins the retry body to the same fidelity
// rewriteBody keeps: decoding through float64 rounds integers above 2^53.
func TestStreamRetryPreservesBigIntegers(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	f.addSSEModel(t, u)

	body := `{"model":"up/m","stream":true,"seed":9007199254740993,"messages":[{"role":"user","content":"hi"}]}`
	if _, status := f.streamGet(t, body); status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the compat retry", status)
	}
	calls := u.calls()
	if len(calls) != 2 {
		t.Fatalf("upstream calls = %d, want 2 (one retry)", len(calls))
	}
	if !strings.Contains(calls[1], "9007199254740993") {
		t.Fatalf("retry body rounded the seed: %s", calls[1])
	}
}

// TestStreamRetryPricesCapturedUsage covers a retry whose upstream volunteers a
// usage chunk: the tokens are recorded, so the cost must be too.
func TestStreamRetryPricesCapturedUsage(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	u.usageAlways = true
	m := f.addSSEModel(t, u)
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Completion: 2e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	if _, status := f.streamGet(t, streamBody); status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the compat retry", status)
	}
	requests, err := f.db.ListRequests(0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	r := requests[0]
	if r.TokensIn != 100 || r.TokensOut != 40 {
		t.Fatalf("audit tokens = %d/%d, want 100/40", r.TokensIn, r.TokensOut)
	}
	if r.Cost == nil || *r.Cost <= 0 {
		t.Fatalf("audit Cost = %v, want a positive cost for the captured usage", r.Cost)
	}
}

// TestStreamChunkMultilineData covers the SSE spec's split data events: several
// data: lines join with newlines into one payload, and usage must survive that.
func TestStreamChunkMultilineData(t *testing.T) {
	event := "data: {\"choices\":[],\ndata: \"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n"
	u, has, usageOnly := streamChunk(event)
	if !has || !usageOnly || u.In != 7 || u.Out != 3 {
		t.Fatalf("streamChunk = %+v, %v, %v; want usage 7/3 from a split data event", u, has, usageOnly)
	}
}
