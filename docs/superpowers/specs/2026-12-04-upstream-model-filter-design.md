# Upstream model filter design

## Intent

The provider models page lists every upstream model its snapshot entry
publishes. A provider like OpenRouter publishes hundreds, and today the only
way to reach one is to scroll and expand rows. An admin picking models to
expose wants to type part of a model ID and see only the rows that match.

## Goals

- Typing in a search box above "Available upstream" narrows the visible
  upstream rows to model IDs containing the query, case-insensitively.
- A live "showing N of M" count and an empty note name the result; clearing
  the box restores the full list.
- With JavaScript off, the page is unchanged: the full list renders.

## Non-goals

- Server-side `?q=` filtering. The whole list already renders, so a roundtrip
  buys nothing.
- Fuzzy matching, or matching prices and other row text. Model ID substring
  only, as requested.
- Filtering the "Exposed to clients" section. That list is short and the
  admin already knows those aliases.

## Constraints

- SQLite admin, server-rendered Go templates (`internal/admin/templates`),
  shared page shell in `layout.html`, mobile-friendly CSS there.
- Existing inline-JS pattern: `addHeaderRow` in `layout.html`'s footer script.

## Approaches considered

1. **Client-side substring filter (chosen).** A search input plus a small
   script in the existing footer block: each upstream `<details>` row carries
   its model ID in a `data-` attribute, the script hides rows whose ID lacks
   the lowercased query and updates the count and empty note. No handler
   change, no roundtrip, degrades to the full list without JS.
2. **Server-side `?q=` filter.** Keeps rendering when the list outgrows the
   page, but costs a roundtrip per keystroke plus handler and template
   changes for a list that already ships in full.
3. **`<datalist>` jump-to.** Native and tiny, but it only completes one ID at
   a time and cannot narrow a browsable list.

## Design

- `models.html`: search `<input type="search" id="upstream-filter">` with a
  `<label>`, a `<p id="upstream-count">` count line, and a
  `<p id="upstream-empty" hidden>` empty note above the "Available upstream"
  `.mlist`; each upstream `<details>` gains `data-model-id="{{.ID}}"`.
- `layout.html` footer script: a `filterUpstream(button)`-style function
  following the `addHeaderRow` pattern (guard for the elements' absence so
  other pages are unaffected). Matching: `row.dataset.modelId.toLowerCase()`
  contains the trimmed, lowercased query.
- Test: admin page test asserting the input, count, empty note, and row
  `data-model-id` hooks render on the models page.

## Left to the builder

- Exact label and empty-note wording (short, matching the page's muted tone).
- Whether the script lives in `layout.html`'s footer or `models.html`; prefer
  the footer next to `addHeaderRow` unless the plan says otherwise.
