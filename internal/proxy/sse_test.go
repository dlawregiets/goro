package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	reqHeaders         []http.Header
	rejectOpts         bool // reject stream_options with 400
	rejectOther        bool // reject with an unrelated 400
	failRetry          bool // reject the follow-up (no stream_options) with its own error
	slow               bool // emit slowly so the client can disconnect
	crlf               bool // terminate SSE lines with CRLF
	usageOnFinalChoice bool // attach usage to the last choice-bearing chunk
	usageAlways        bool // send a usage chunk even without stream_options
	bigChunk           int  // size of one oversized single-event payload
	breakRetry         bool // drop the connection on the retried (no stream_options) call
}

func newSSEUpstream(t *testing.T) *sseUpstream {
	t.Helper()
	u := &sseUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(body))
		u.reqHeaders = append(u.reqHeaders, r.Header.Clone())
		rejectOpts, rejectOther, slow := u.rejectOpts, u.rejectOther, u.slow
		failRetry := u.failRetry
		crlf, usageOnFinalChoice := u.crlf, u.usageOnFinalChoice
		usageAlways := u.usageAlways
		bigChunk := u.bigChunk
		breakRetry := u.breakRetry
		u.mu.Unlock()

		var payload struct {
			StreamOptions any `json:"stream_options"`
		}
		_ = json.Unmarshal(body, &payload)

		switch {
		case failRetry && payload.StreamOptions == nil:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited, retry later"}}`)
			return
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

		for i, event := range events {
			if crlf {
				event = strings.ReplaceAll(event, "\n", "\r\n")
			}
			if _, err := io.WriteString(w, event); err != nil {
				return
			}
			_ = rc.Flush()
			if breakRetry && payload.StreamOptions == nil && i == 0 {
				// The compat retry's stream dies mid-response.
				if hjer, ok := w.(http.Hijacker); ok {
					if conn, _, err := hjer.Hijack(); err == nil {
						if tcp, ok := conn.(*net.TCPConn); ok {
							_ = tcp.SetLinger(0)
						}
						_ = conn.Close()
					}
				}
				return
			}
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

// gotHeader returns a header from the nth recorded upstream request.
func (u *sseUpstream) gotHeader(n int, name string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if n >= len(u.reqHeaders) {
		return ""
	}
	return u.reqHeaders[n].Get(name)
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

// TestStreamCopyReturnsUpstreamFailures pins the contract the audit relies on:
// a client hangup is routine and quiet, an upstream truncation is an error the
// audit row must carry.
func TestStreamCopyReturnsUpstreamFailures(t *testing.T) {
	event := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"client cancel", context.Canceled, nil},
		{"clean end", io.EOF, nil},
		{"upstream truncation", io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
	} {
		body := io.MultiReader(strings.NewReader(event), iotest.ErrReader(tc.err))
		_, _, err := streamCopy(httptest.NewRecorder(), body, false)
		if (err == nil) != (tc.want == nil) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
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

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 || requests[0].TokensIn != 0 {
		t.Fatalf("audit rows = %+v, want one row with zero tokens", requests)
	}
}

// TestStreamForwardsSessionID covers the streaming call and its retry: both
// carry the client's conversation id, derived per user.
func TestStreamForwardsSessionID(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true // force the stream_options retry path as well
	m := f.addSSEModel(t, u)
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}

	const clientSession = "stream-session"
	want := f.p.scopedSessionID(alice.ID, m.ProviderID, clientSession)
	resp, err := f.postHeader(t, "/v1/chat/completions", streamBody, f.key,
		http.Header{"X-Session-Affinity": {clientSession}})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the compat retry", resp.StatusCode)
	}

	if calls := u.calls(); len(calls) != 2 {
		t.Fatalf("upstream called %d times, want 2 (stream plus retry)", len(calls))
	}
	for n := range 2 {
		if got := u.gotHeader(n, "X-Session-Affinity"); got != want {
			t.Fatalf("request %d: x-session-affinity = %q, want %q", n+1, got, want)
		}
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

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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
		requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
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

// brokenStreamServer fakes an upstream that streams then breaks the connection
// abruptly (RST), so the proxy sees a transport error, not a clean EOF.
func brokenStreamServer(t *testing.T, events string, lingerZero bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, events)
		_ = http.NewResponseController(w).Flush()
		if lingerZero {
			if hjer, ok := w.(http.Hijacker); ok {
				if conn, _, err := hjer.Hijack(); err == nil {
					if tcp, ok := conn.(*net.TCPConn); ok {
						_ = tcp.SetLinger(0)
					}
					_ = conn.Close()
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// addPlainModel exposes the fixture's model against an arbitrary server.
func (f *fixture) addModelAt(t *testing.T, srv *httptest.Server) storage.Model {
	t.Helper()
	p := f.addProvider(t, &upstream{Server: srv})
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	return m
}

// TestStreamTruncationIsAudited covers a generation the upstream breaks
// mid-response: the audit row must say so instead of recording a clean 200.
func TestStreamTruncationIsAudited(t *testing.T) {
	f := newFixture(t)
	srv := brokenStreamServer(t,
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n", true)
	f.addModelAt(t, srv)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !strings.Contains(out, `"content":"he"`) {
		t.Fatalf("complete event not delivered: %q", out)
	}

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error == "" {
		t.Fatal("truncated stream audited as clean: the error column is empty")
	}
}

// TestStreamPartialEventNotDispatched covers the SSE rule clients implement:
// only a blank line dispatches an event. An upstream dying mid-event leaves the
// fragment undelivered and the truncation audited.
func TestStreamPartialEventNotDispatched(t *testing.T) {
	f := newFixture(t)
	srv := brokenStreamServer(t,
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\ndata: {\"partial", true)
	f.addModelAt(t, srv)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if strings.Contains(out, "partial") {
		t.Fatalf("an event with no terminating blank line was dispatched: %q", out)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error == "" {
		t.Fatal("mid-event truncation audited as clean")
	}
}

// TestStreamDoneEndsStream covers the terminator: after [DONE] the proxy stops
// reading, so an upstream that holds the connection open cannot keep the
// request alive.
func TestStreamDoneEndsStream(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		_ = http.NewResponseController(w).Flush()
		<-release // the upstream never closes the connection
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	f.addModelAt(t, srv)

	type result struct {
		out    string
		status int
	}
	done := make(chan result, 1)
	go func() {
		out, status := f.streamGet(t, streamBody)
		done <- result{out, status}
	}()
	select {
	case r := <-done:
		if r.status != http.StatusOK || !strings.Contains(r.out, "[DONE]") {
			t.Fatalf("status = %d, body = %q", r.status, r.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not end at [DONE]; the proxy kept waiting on the upstream")
	}

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error != "" {
		t.Fatalf("clean [DONE] audited with error %q", r.Error)
	}
}

// TestStreamDoneWithoutBlankLine covers the quirk some upstreams show: the
// final [DONE] arrives without the blank line that formally terminates it. It
// must still reach the client.
func TestStreamDoneWithoutBlankLine(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n") // no blank line, then EOF
	}))
	t.Cleanup(srv.Close)
	f.addModelAt(t, srv)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !strings.Contains(out, "[DONE]") {
		t.Fatalf("final [DONE] without a blank line was dropped: %q", out)
	}
}

// TestStreamEventSizeBounded covers a hostile upstream: an event that never
// terminates must not buffer without limit.
func TestStreamEventSizeBounded(t *testing.T) {
	f := newFixture(t)
	big := "data: " + strings.Repeat("A", 17<<20)
	srv := brokenStreamServer(t, big, true)
	f.addModelAt(t, srv)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if strings.Contains(out, "AAAA") {
		t.Fatal("unterminated oversized event was forwarded")
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error == "" {
		t.Fatal("oversized unterminated event audited as clean")
	}
}

// TestStreamRetryFailureIsCurrent covers a compat retry that also fails: the
// client and the audit must see the retry's own error, not the stale
// stream_options rejection from the first attempt.
func TestStreamRetryFailureIsCurrent(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	u.failRetry = true
	f.addSSEModel(t, u)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
	if !strings.Contains(out, "rate limited") {
		t.Fatalf("client saw the stale first error, not the retry's: %q", out)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; !strings.Contains(r.Error, "rate limited") {
		t.Fatalf("audit recorded the stale first error: %q", r.Error)
	}
}

// TestStreamRetryTruncationIsAudited covers a compat retry whose stream the
// upstream breaks mid-response: the audit row must say so, like the first
// attempt's, instead of recording a clean 200.
func TestStreamRetryTruncationIsAudited(t *testing.T) {
	f := newFixture(t)
	u := newSSEUpstream(t)
	u.rejectOpts = true
	u.breakRetry = true
	f.addSSEModel(t, u)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the compat retry", status)
	}
	if !strings.Contains(out, `"content":"he"`) {
		t.Fatalf("event before the break not delivered: %q", out)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error == "" {
		t.Fatal("truncated retry stream audited as clean: the error column is empty")
	}
}

// TestStreamExplicitUsageOptOut pins the contract for clients that say no: an
// explicit include_usage:false (or an empty stream_options) must not earn a
// volunteered usage-only event, even when the upstream sends one.
func TestStreamExplicitUsageOptOut(t *testing.T) {
	for name, opts := range map[string]string{
		"explicit false": `"stream_options":{"include_usage":false}`,
		"empty object":   `"stream_options":{}`,
	} {
		f := newFixture(t)
		u := newSSEUpstream(t)
		u.usageAlways = true
		f.addSSEModel(t, u)

		out, status := f.streamGet(t,
			`{"model":"up/m","stream":true,`+opts+`,"messages":[]}`)
		if status != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", name, status)
		}
		if strings.Contains(out, `"usage"`) {
			t.Fatalf("%s: usage event forced on a client that opted out: %q", name, out)
		}
	}
}

// TestTransportBoundsHeaderWait pins the guard against a provider that accepts
// the connection but never answers: the wait for the first response bytes is
// bounded even though the stream itself may run long.
func TestTransportBoundsHeaderWait(t *testing.T) {
	tr := New(nil, nil, false).client.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout <= 0 {
		t.Fatal("transport has no ResponseHeaderTimeout: a silent upstream can hold requests forever")
	}
}

// TestStreamRedirectIsAnError covers a 3xx on a streaming call: redirects are
// no longer followed, so the 3xx must pass through as the upstream's error and
// be audited as one, not open an empty event stream recorded as a clean run.
func TestStreamRedirectIsAnError(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://elsewhere.example/v1")
		w.WriteHeader(http.StatusMovedPermanently)
		_, _ = io.WriteString(w, `{"error":{"message":"moved"}}`)
	}))
	t.Cleanup(srv.Close)
	f.addModelAt(t, srv)

	out, status := f.streamGet(t, streamBody)
	if status != http.StatusMovedPermanently {
		t.Fatalf("status = %d, want the 3xx passed through", status)
	}
	if !strings.Contains(out, "moved") {
		t.Fatalf("the 3xx body did not reach the client: %q", out)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Error == "" {
		t.Fatal("a 3xx stream was audited as a clean completion")
	}
}
