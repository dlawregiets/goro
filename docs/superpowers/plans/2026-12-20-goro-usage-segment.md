# Goro usage in pi-bar — implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `GET /v1/usage` to Goro and a `goro` segment to pi-bar showing today's Goro spend and tokens.

**Architecture:** Goro serves the key owner's current UTC-day bucket from the existing `requests` table over the existing Bearer-key auth. pi-bar gains a small helper module for config/parse/fetch and a `goro` segment that refreshes at session start and after each turn.

**Tech Stack:** Go 1.x (stdlib, `encoding/json/v2`), TypeScript, Bun test, `tsc --noEmit`.

**Spec:** `docs/superpowers/specs/2026-12-20-goro-usage-segment-design.md` (in the `goro` worktree `~/code/worktrees/goro/feat-usage-endpoint`).

## Global Constraints

- Goro worktree: `~/code/worktrees/goro/feat-usage-endpoint` (branch `feat/usage-endpoint`, already created with this plan and spec committed). pi-bar worktree: `~/code/worktrees/pi-bar/feat-goro-usage-segment` (branch `feat/goro-usage-segment`); create it per `~/.agents/AGENTS.md` before editing pi-bar. If `~/code/pi-bar` is read-only in your environment, say so and stop before editing it.
- No new dependencies, no new pi-bar settings.
- `goro` must not be in `DEFAULT_SEGMENTS`; the stock footer stays unchanged.
- Goro gates, in order: `go fix ./...`, `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`, `govulncheck ./...`, `go test -race ./...`, `go build ./...`. Report any missing tool by name instead of skipping it silently.
- pi-bar gates: `bun test` and `bun run typecheck`.
- Commit on the feature branch, never on `main`. Review the branch with `/ponytail-review` before finishing.

## Review Focus

- Goro unreachable, 401, or returning bad JSON: the footer never blocks, throws, or crashes; the segment stays hidden or keeps the last good figure.
- A day with cost but zero tokens (or an empty day): the segment still renders as `G$0.00` rather than disappearing.
- `pi-goro` not installed, or its provider not registered yet at `session_start`: env fallback is used; with no key, no fetch is attempted at all.
- `GORO_URL` or the stored credential URL has a trailing slash: the request goes to `<base>/usage`, never `//usage`.
- A successful fetch followed by a failed one: the previous figure stays on screen.

---

### Task 1: Goro `GET /v1/usage`

**Repo/worktree:** `~/code/worktrees/goro/feat-usage-endpoint`

**Files:**
- Modify: `internal/proxy/proxy.go` (route, handler, response types)
- Create: `internal/proxy/usage_summary_test.go`
- Modify: `README.md`, `CHANGELOG.md`

**Interfaces:**
- Produces: `GET /v1/usage`, Bearer auth, 200 JSON
  `{"date":"YYYY-MM-DD","requests":N,"cost":F,"tokens":{"input":N,"output":N,"cache_read":N,"cache_write":N}}`;
  401 with the existing OpenAI error envelope; 500 `internal error` on storage failure.
  Types `usageSummaryResponse`, `usageSummaryTokens`; handler `func (p *Proxy) usageSummary(w http.ResponseWriter, r *http.Request)`.

- [ ] **Step 1: Write the failing tests**

Create `internal/proxy/usage_summary_test.go`:

```go
package proxy

import (
	"encoding/json/v2"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

type usageBody struct {
	Date     string  `json:"date"`
	Requests int     `json:"requests"`
	Cost     float64 `json:"cost"`
	Tokens   struct {
		Input      int `json:"input"`
		Output     int `json:"output"`
		CacheRead  int `json:"cache_read"`
		CacheWrite int `json:"cache_write"`
	} `json:"tokens"`
}

func TestUsageSummaryEmpty(t *testing.T) {
	f := newFixture(t)
	resp, err := f.get(t, "/v1/usage", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body usageBody
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Date != time.Now().UTC().Format("2006-01-02") {
		t.Fatalf("date = %q, want today UTC", body.Date)
	}
	if body.Requests != 0 || body.Cost != 0 || body.Tokens.Input != 0 || body.Tokens.Output != 0 ||
		body.Tokens.CacheRead != 0 || body.Tokens.CacheWrite != 0 {
		t.Fatalf("empty usage = %+v, want all zero", body)
	}
}

func TestUsageSummarySumsOwnRequestsToday(t *testing.T) {
	f := newFixture(t)
	m := f.addModel(t, "openrouter/deepseek", true)
	now := time.Now().UTC()
	costA, costB := 0.25, 0.5
	reqs := []storage.Request{
		{TS: now, UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 100, TokensOut: 50, TokensCacheRead: 10, TokensCacheWrite: 7, Cost: &costA, Status: 200},
		{TS: now, UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 200, TokensOut: 25, Cost: &costB, Status: 200},
		// Yesterday: outside the one-day window.
		{TS: now.AddDate(0, 0, -1), UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 777, Cost: &costA, Status: 200},
	}
	bob, err := f.db.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	// Another user's traffic must not show up under alice's key.
	reqs = append(reqs, storage.Request{TS: now, UserID: bob.ID, APIKeyID: 99, ModelID: m.ID, ProviderID: m.ProviderID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID, TokensIn: 9999, Cost: &costB, Status: 200})
	for i, r := range reqs {
		if err := f.db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
	}

	resp, err := f.get(t, "/v1/usage", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body usageBody
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Requests != 2 {
		t.Fatalf("requests = %d, want 2", body.Requests)
	}
	if math.Abs(body.Cost-0.75) > 1e-9 {
		t.Fatalf("cost = %v, want 0.75", body.Cost)
	}
	if body.Tokens.Input != 300 || body.Tokens.Output != 75 || body.Tokens.CacheRead != 10 || body.Tokens.CacheWrite != 7 {
		t.Fatalf("tokens = %+v, want input 300 output 75 cache_read 10 cache_write 7", body.Tokens)
	}

	unauth, err := f.get(t, "/v1/usage", "")
	if err != nil {
		t.Fatalf("get unauth: %v", err)
	}
	defer unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauth.StatusCode)
	}
}
```

- [ ] **Step 2: Run the tests and watch them fail**

Run: `go test ./internal/proxy/ -run TestUsageSummary -count=1`
Expected: FAIL with 404 (route not registered).

- [ ] **Step 3: Implement the endpoint**

In `internal/proxy/proxy.go`, register `mux.Handle("GET /v1/usage", p.auth(http.HandlerFunc(p.usageSummary)))` in `Handler()` next to `/v1/models`.

Add the response types and handler:

```go
type usageSummaryResponse struct {
	Date     string             `json:"date"`
	Requests int                `json:"requests"`
	Cost     float64            `json:"cost"`
	Tokens   usageSummaryTokens `json:"tokens"`
}

type usageSummaryTokens struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}

// usageSummary returns the key owner's usage for the current UTC day.
func (p *Proxy) usageSummary(w http.ResponseWriter, r *http.Request) {
	user, err := p.keyUser(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	buckets, err := p.db.DailyUsage(user.ID, 1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	b := buckets[0]
	writeJSON(w, http.StatusOK, usageSummaryResponse{
		Date:     b.Bucket,
		Requests: b.Requests,
		Cost:     b.Cost,
		Tokens: usageSummaryTokens{
			Input:      b.TokensIn,
			Output:     b.TokensOut,
			CacheRead:  b.TokensCacheRead,
			CacheWrite: b.TokensCacheWrite,
		},
	})
}
```

`DailyUsage(user.ID, 1)` always returns exactly one padded bucket for today (UTC), so `buckets[0]` is safe.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/proxy/ -run TestUsageSummary -count=1`
Expected: PASS.

- [ ] **Step 5: Update README and CHANGELOG**

In `README.md`, under `## Notes`, add a bullet:

```markdown
- `GET /v1/usage` returns the API key owner's usage for the current UTC day:
  requests, recorded cost, and input/output/cache-read/cache-write tokens.
  pi-bar's `goro` segment reads it.
```

In `CHANGELOG.md`, under `## [Unreleased]` → `### Added`, add:

```markdown
- `GET /v1/usage` returns the API key owner's usage for the current UTC day.
```

- [ ] **Step 6: Run the Go gates**

```bash
go fix ./...
gofmt -l .
go vet ./...
golangci-lint run ./...
govulncheck ./...
go test -race ./...
go build ./...
```

Expected: `go fix` exits 0; `gofmt -l .` prints nothing; vet, lint, vulns, tests and build pass. Read `go fix`'s diff and keep it in this change.

- [ ] **Step 7: Commit**

```bash
git add internal/proxy/proxy.go internal/proxy/usage_summary_test.go README.md CHANGELOG.md docs/superpowers/specs/2026-12-20-goro-usage-segment-design.md docs/superpowers/plans/2026-12-20-goro-usage-segment.md
git commit -m "feat(proxy): add GET /v1/usage for the key owner's daily usage"
```

---

### Task 2: pi-bar Goro helper module

**Repo/worktree:** `~/code/pi-bar` → create worktree `~/code/worktrees/pi-bar/feat-goro-usage-segment` on branch `feat/goro-usage-segment` first.

**Files:**
- Create: `extensions/goro-usage.ts`
- Create: `extensions/goro-usage.test.ts`

**Interfaces:**
- Produces:
  - `interface GoroUsage { cost: number; tokens: number }`
  - `interface GoroConfig { baseUrl: string; key: string }`
  - `interface GoroAuth { auth?: { apiKey?: string; baseUrl?: string }; env?: Record<string, string | undefined> }`
  - `const DEFAULT_GORO_BASE_URL = "https://localhost:8443/v1"`
  - `function goroConfig(auth: GoroAuth | undefined, env: { GORO_URL?: string; GORO_API_KEY?: string }): GoroConfig | undefined`
  - `function parseGoroUsage(body: unknown): GoroUsage | undefined`
  - `async function fetchGoroUsage(config: GoroConfig, fetchImpl?: typeof fetch): Promise<GoroUsage>`

- [ ] **Step 1: Write the failing tests**

Create `extensions/goro-usage.test.ts`:

```ts
import { describe, expect, test } from "bun:test";
import { DEFAULT_GORO_BASE_URL, fetchGoroUsage, goroConfig, parseGoroUsage } from "./goro-usage";

const response = {
	date: "2026-12-20",
	requests: 3,
	cost: 0.12,
	tokens: { input: 1000, output: 200, cache_read: 20000, cache_write: 5 },
};

describe("goroConfig", () => {
	test("uses the stored login first, then env, then the default URL", () => {
		expect(goroConfig({ auth: { apiKey: "stored", baseUrl: "https://goro.example/v1" } }, { GORO_URL: "http://env/v1", GORO_API_KEY: "env" }))
			.toEqual({ baseUrl: "https://goro.example/v1", key: "stored" });
		expect(goroConfig(undefined, { GORO_URL: "http://env/v1/", GORO_API_KEY: "env" }))
			.toEqual({ baseUrl: "http://env/v1", key: "env" });
		expect(goroConfig(undefined, { GORO_API_KEY: "env" }))
			.toEqual({ baseUrl: DEFAULT_GORO_BASE_URL, key: "env" });
	});

	test("returns undefined without a key", () => {
		expect(goroConfig(undefined, {})).toBeUndefined();
		expect(goroConfig({ auth: { baseUrl: "http://goro/v1" } }, {})).toBeUndefined();
	});
});

describe("parseGoroUsage", () => {
	test("sums all four token counts and keeps cost", () => {
		expect(parseGoroUsage(response)).toEqual({ cost: 0.12, tokens: 21205 });
	});

	test("accepts a zero day", () => {
		expect(parseGoroUsage({ ...response, cost: 0, tokens: { input: 0, output: 0, cache_read: 0, cache_write: 0 } }))
			.toEqual({ cost: 0, tokens: 0 });
	});

	test("rejects a body without a numeric cost or all token fields", () => {
		expect(parseGoroUsage(undefined)).toBeUndefined();
		expect(parseGoroUsage({ ...response, cost: "0.12" })).toBeUndefined();
		expect(parseGoroUsage({ ...response, tokens: { input: 1, output: 2, cache_read: 3 } })).toBeUndefined();
	});
});

describe("fetchGoroUsage", () => {
	test("calls /usage with the bearer key and parses the response", async () => {
		const calls: { url: string; auth: string | null }[] = [];
		const fake = (async (input: any, init?: any) => {
			calls.push({ url: String(input), auth: init?.headers?.Authorization ?? null });
			return Response.json(response);
		}) as unknown as typeof fetch;
		expect(await fetchGoroUsage({ baseUrl: "https://goro.example/v1", key: "k" }, fake)).toEqual({ cost: 0.12, tokens: 21205 });
		expect(calls).toEqual([{ url: "https://goro.example/v1/usage", auth: "Bearer k" }]);
	});

	test("throws on a non-2xx response or a bad body", async () => {
		const unauthorized = (async () => new Response("no", { status: 401 })) as unknown as typeof fetch;
		await expect(fetchGoroUsage({ baseUrl: "https://goro.example/v1", key: "k" }, unauthorized)).rejects.toThrow("HTTP 401");
		const bad = (async () => Response.json({ nope: true })) as unknown as typeof fetch;
		await expect(fetchGoroUsage({ baseUrl: "https://goro.example/v1", key: "k" }, bad)).rejects.toThrow("unexpected");
	});
});
```

- [ ] **Step 2: Run the test and watch it fail**

Run: `bun test extensions/goro-usage.test.ts`
Expected: FAIL — module `./goro-usage` does not exist.

- [ ] **Step 3: Implement `extensions/goro-usage.ts`**

- `goroConfig`: pick the first non-empty value of `auth?.auth?.baseUrl`, `auth?.env?.GORO_URL`, `env.GORO_URL`, `DEFAULT_GORO_BASE_URL`; trim it and strip trailing `/`. Pick the first non-empty of `auth?.auth?.apiKey`, `env.GORO_API_KEY`; trim it. Return `undefined` when the key is empty.
- `parseGoroUsage`: accept only an object whose `cost` is a finite number and whose `tokens` is an object with finite numeric `input`, `output`, `cache_read`, `cache_write`; return `{ cost, tokens: sum of the four }`, else `undefined`.
- `fetchGoroUsage(config, fetchImpl = fetch)`: GET `${config.baseUrl}/usage` with `Authorization: Bearer ${config.key}`, `Accept: application/json`, and `signal: AbortSignal.timeout(5000)`. Throw `Error("goro usage: HTTP <status>")` on `!response.ok`, and `Error("goro usage: unexpected response")` when `parseGoroUsage(await response.json())` is undefined; otherwise return the usage.

- [ ] **Step 4: Run the test to verify it passes**

Run: `bun test extensions/goro-usage.test.ts`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add extensions/goro-usage.ts extensions/goro-usage.test.ts
git commit -m "feat: add Goro usage config, parse and fetch helpers"
```

---

### Task 3: pi-bar `goro` segment rendering

**Files:**
- Modify: `extensions/status-bar.ts`
- Test: `extensions/status-bar.test.ts`

**Interfaces:**
- Consumes: `GoroUsage` from `./goro-usage` (Task 2).
- Produces: `"goro"` in `SEGMENTS`, `goro?: GoroUsage` in `BarData`, `DEFAULT_COLORS.goro`, and `formatGoroUsage(usage: GoroUsage): string`.

- [ ] **Step 1: Update the tests and add the new ones**

In `extensions/status-bar.test.ts`:
- Import `formatGoroUsage` from `../extensions/status-bar`.
- Add `goro: { cost: 0.12, tokens: 1234567 }` to `base`, so the existing "every advertised segment renders" test covers the new segment.
- Add to the `buildSegments` describe:

```ts
	test("shows Goro's daily cost and tokens in goro", () => {
		expect(buildSegments(["goro"], base, plain)).toEqual(["G$0.12 1.2M"]);
	});

	test("drops the goro segment until usage is fetched", () => {
		expect(buildSegments(["goro"], { ...base, goro: undefined }, plain)).toEqual([]);
	});
```

- Add to the `formatTokens` area (or its own describe):

```ts
describe("formatGoroUsage", () => {
	test("omits the token count when the day has none", () => {
		expect(formatGoroUsage({ cost: 0, tokens: 0 })).toBe("G$0.00");
		expect(formatGoroUsage({ cost: 1.5, tokens: 12345 })).toBe("G$1.50 12k");
	});
});
```

- In the `segment colours` theme stub, add `"syntaxNumber"` to the allowed `getFgAnsi` token list.

- [ ] **Step 2: Run `bun test` and watch it fail**

Run: `bun test extensions/status-bar.test.ts`
Expected: FAIL — `goro` is not a known segment and `formatGoroUsage` is missing.

- [ ] **Step 3: Implement the segment**

In `extensions/status-bar.ts`:
- `import type { GoroUsage } from "./goro-usage";`
- `SEGMENTS = ["tps", "ttft", "tokens", "cache", "cache_session", "cost", "goro", "context", "model"] as const;` (leave `DEFAULT_SEGMENTS` unchanged).
- `DEFAULT_COLORS` gains `goro: "syntaxNumber"`.
- `BarData` gains `goro?: GoroUsage;`.
- Add:

```ts
/** Today's Goro spend and total tokens, e.g. `G$0.12 1.2M`. */
export function formatGoroUsage(usage: GoroUsage): string {
	const cost = `G$${usage.cost.toFixed(2)}`;
	return usage.tokens > 0 ? `${cost} ${formatTokens(usage.tokens)}` : cost;
}
```

- In `buildSegments`, add:

```ts
			case "goro":
				if (data.goro) bits.push(formatGoroUsage(data.goro));
				break;
```

- [ ] **Step 4: Run `bun test` to verify it passes**

Run: `bun test`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add extensions/status-bar.ts extensions/status-bar.test.ts
git commit -m "feat: add the goro segment"
```

---

### Task 4: pi-bar refresh wiring, footer test and README

**Files:**
- Modify: `extensions/status-bar.ts`
- Test: `extensions/status-bar.footer.test.ts`
- Modify: `README.md`

**Interfaces:**
- Consumes: `goroConfig`, `fetchGoroUsage`, `GoroUsage`, `GoroAuth` (Task 2); `goro` segment (Task 3).

- [ ] **Step 1: Add the failing footer tests**

In `extensions/status-bar.footer.test.ts`, add a describe:

```ts
describe("goro usage", () => {
	test("shows today's Goro usage and refreshes after a turn", async () => {
		const realFetch = globalThis.fetch;
		const savedUrl = process.env.GORO_URL;
		const savedKey = process.env.GORO_API_KEY;
		process.env.GORO_URL = "http://goro.test/v1/";
		process.env.GORO_API_KEY = "k";
		let cost = 0.12;
		const calls: { url: string; auth: string | null }[] = [];
		globalThis.fetch = (async (input: any, init?: any) => {
			calls.push({ url: String(input), auth: init?.headers?.Authorization ?? null });
			return Response.json({ date: "2026-12-20", requests: 1, cost, tokens: { input: 1000, output: 200, cache_read: 20000, cache_write: 0 } });
		}) as unknown as typeof fetch;
		try {
			const h = harness({ statusBar: { segments: ["goro", "model"] } });
			await h.start();
			await Bun.sleep(5);
			expect(calls[0]).toEqual({ url: "http://goro.test/v1/usage", auth: "Bearer k" });
			expect(h.lines(80)[1].trimStart().startsWith("G$0.12 21k")).toBe(true);

			cost = 0.34;
			await h.emit("turn_end");
			await Bun.sleep(5);
			expect(calls.length).toBeGreaterThanOrEqual(2);
			expect(h.lines(80)[1].trimStart().startsWith("G$0.34 21k")).toBe(true);
		} finally {
			globalThis.fetch = realFetch;
			if (savedUrl === undefined) delete process.env.GORO_URL; else process.env.GORO_URL = savedUrl;
			if (savedKey === undefined) delete process.env.GORO_API_KEY; else process.env.GORO_API_KEY = savedKey;
		}
	});

	test("hides the segment when the fetch fails and keeps the last good figure", async () => {
		const realFetch = globalThis.fetch;
		const savedUrl = process.env.GORO_URL;
		const savedKey = process.env.GORO_API_KEY;
		process.env.GORO_URL = "http://goro.test/v1";
		process.env.GORO_API_KEY = "k";
		let fail = false;
		globalThis.fetch = (async () => {
			if (fail) return new Response("no", { status: 500 });
			return Response.json({ date: "2026-12-20", requests: 1, cost: 0.5, tokens: { input: 10, output: 10, cache_read: 0, cache_write: 0 } });
		}) as unknown as typeof fetch;
		try {
			const h = harness({ statusBar: { segments: ["goro", "model"] } });
			await h.start();
			await Bun.sleep(5);
			expect(h.lines(80)[1]).toContain("G$0.50 20");
			fail = true;
			await h.emit("turn_end");
			await Bun.sleep(5);
			expect(h.lines(80)[1]).toContain("G$0.50 20");
		} finally {
			globalThis.fetch = realFetch;
			if (savedUrl === undefined) delete process.env.GORO_URL; else process.env.GORO_URL = savedUrl;
			if (savedKey === undefined) delete process.env.GORO_API_KEY; else process.env.GORO_API_KEY = savedKey;
		}
	});

	test("does not fetch without a key or when the segment is not configured", async () => {
		const realFetch = globalThis.fetch;
		const savedKey = process.env.GORO_API_KEY;
		delete process.env.GORO_API_KEY;
		let calls = 0;
		globalThis.fetch = (async () => {
			calls++;
			return Response.json({});
		}) as unknown as typeof fetch;
		try {
			const h = harness({ statusBar: { segments: ["goro", "model"] } });
			await h.start();
			await Bun.sleep(5);
			expect(calls).toBe(0);
			expect(h.lines(80)[1]).not.toContain("G$");

			process.env.GORO_API_KEY = "k";
			const h2 = harness();
			await h2.start();
			await h2.emit("turn_end");
			await Bun.sleep(5);
			expect(calls).toBe(0);
		} finally {
			globalThis.fetch = realFetch;
			if (savedKey === undefined) delete process.env.GORO_API_KEY; else process.env.GORO_API_KEY = savedKey;
		}
	});
});
```

- [ ] **Step 2: Run `bun test` and watch the new tests fail**

Run: `bun test extensions/status-bar.footer.test.ts`
Expected: FAIL — the `goro` segment never populates.

- [ ] **Step 3: Wire the refresh**

In `extensions/status-bar.ts`:
- Import `fetchGoroUsage`, `goroConfig`, and the types `GoroAuth`, `GoroUsage` from `./goro-usage` (keep `GoroUsage` used by `BarData`).
- Add state `let goro: GoroUsage | undefined; let goroFetching = false;`.
- Add:

```ts
	// Today's Goro usage is user-wide, so it is fetched once at start and after each turn.
	const refreshGoro = async () => {
		if (!segments.includes("goro") || goroFetching || !ctx) return;
		let auth: GoroAuth | undefined;
		try {
			auth = await ctx.modelRegistry?.getProviderAuth?.("goro");
		} catch {
			auth = undefined;
		}
		const config = goroConfig(auth, process.env);
		if (!config) return;
		goroFetching = true;
		try {
			goro = await fetchGoroUsage(config);
			tui?.requestRender();
		} catch {
			// Keep the last good figure; the segment stays hidden until a fetch succeeds.
		} finally {
			goroFetching = false;
		}
	};
```

- In `session_start`: reset `goro = undefined;` with the other resets; after the `context.mode !== "tui"` early return (so the footer exists) call `void refreshGoro();`.
- In `barData`: add `goro,`.
- Change `pi.on("turn_end", () => repaint());` to `pi.on("turn_end", () => { repaint(); void refreshGoro(); });`.
- In the `/bar` command, after `segments = next;` add `void refreshGoro();`.
- In `session_shutdown`, also reset `goro = undefined;`.

Note: `ctx.modelRegistry?.getProviderAuth?.("goro")` is optional-chained because the test harness and non-tui contexts may not have `modelRegistry`; the `try/catch` covers a rejected auth lookup.

- [ ] **Step 4: Run `bun test` to verify it passes**

Run: `bun test`
Expected: PASS.

- [ ] **Step 5: Update `README.md`**

- Intro: mention Goro usage alongside the other figures.
- Segment table: add a row `| \`goro\` | today's Goro spend and total tokens across your Goro clients (needs Goro's \`GET /v1/usage\`) |`.
- Colour table: add `| \`goro\` | \`syntaxNumber\` | orange |` (match the theme's actual look if it differs).
- After the colour section's "Segments with nothing to show are skipped" line, mention `goro` is hidden until a fetch succeeds.
- Add a `### Goro usage` subsection under Configure:

````markdown
### Goro usage

The `goro` segment shows today's spend and total tokens (input + output +
cache) for your Goro user, across every client that uses the same Goro
account. It is not in the default list:

```json
{ "statusBar": { "segments": ["tokens", "cache", "cost", "goro", "context", "model"] } }
```

It reads the URL and API key from `pi-goro`'s `/login goro` credential, or
from `GORO_URL` and `GORO_API_KEY`, and defaults to
`https://localhost:8443/v1`. A self-signed Goro certificate needs
`NODE_EXTRA_CA_CERTS=/path/to/goro/cert.pem`. Without a key the segment is
hidden; a failed fetch keeps the last good figure. It refreshes at session
start and after each turn. The day boundary is UTC, like Goro's own stats.
````

- [ ] **Step 6: Run the gates**

```bash
bun test
bun run typecheck
```

Expected: all tests pass, no type errors.

- [ ] **Step 7: Commit**

```bash
git add extensions/status-bar.ts extensions/status-bar.footer.test.ts README.md
git commit -m "feat: refresh Goro usage at start and after each turn"
```

---

## Finishing

- Both branches get `/ponytail-review` before the work is called done.
- The pi-bar branch needs the goro endpoint deployed (or running locally) to see the segment live; unit tests cover both sides without a server.
