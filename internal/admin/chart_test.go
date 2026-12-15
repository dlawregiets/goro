package admin

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dlawregiets/goro/internal/storage"
)

// inSeries is the single-series chart the generic tests plot.
var inSeries = chartSeries{"tokens", func(d storage.UsageBucket) float64 { return float64(d.TokensIn) }}

func TestSVGBarChartScale(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-24", TokensIn: 10},
		{Bucket: "2026-11-25", TokensIn: 40},
		{Bucket: "2026-11-26", TokensIn: 20},
	}

	svg := string(svgBarChart(days, "Tokens per day", inSeries))
	if !strings.HasPrefix(svg, "<svg") {
		t.Fatalf("chart does not start with <svg: %s", svg)
	}
	if !strings.Contains(svg, "</svg>") {
		t.Fatalf("chart is not closed: %s", svg)
	}
	// Three bars, and the tallest must reach full height while the smallest is
	// a quarter of it.
	if got := strings.Count(svg, "<rect"); got != 3 {
		t.Fatalf("bars = %d, want 3: %s", got, svg)
	}
	if !strings.Contains(svg, `height="100"`) {
		t.Fatalf("tallest bar not at full height: %s", svg)
	}
	if !strings.Contains(svg, `height="25"`) {
		t.Fatalf("smallest bar not scaled to a quarter: %s", svg)
	}
}

func TestSVGBarChartAllZero(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-25"},
		{Bucket: "2026-11-26"},
	}

	svg := string(svgBarChart(days, "Tokens per day", inSeries))
	if !strings.Contains(svg, "</svg>") {
		t.Fatalf("all-zero chart is broken: %s", svg)
	}
	if strings.Contains(svg, "NaN") || strings.Contains(svg, "+Inf") {
		t.Fatalf("all-zero chart divides by zero: %s", svg)
	}
}

func TestSVGBarChartEmpty(t *testing.T) {
	svg := string(svgBarChart(nil, "Tokens per day", chartSeries{"tokens", func(storage.UsageBucket) float64 { return 0 }}))
	if !strings.Contains(svg, "</svg>") {
		t.Fatalf("empty chart is broken: %s", svg)
	}
}

// TestSVGBarChartUsesCSSClasses guards against var() in presentation attributes:
// SVG attributes cannot resolve CSS variables, so an invalid fill renders black.
func TestSVGBarChartUsesCSSClasses(t *testing.T) {
	svg := string(svgBarChart([]storage.UsageBucket{{Bucket: "2026-11-26", TokensIn: 5}}, "Tokens", inSeries))

	for _, bad := range []string{`fill="var(`, `stroke="var(`} {
		if strings.Contains(svg, bad) {
			t.Fatalf("chart uses %q, which browsers cannot resolve: %s", bad, svg)
		}
	}
	if !strings.Contains(svg, `class="bar seg0"`) {
		t.Fatalf("bar has no segment class for styling: %s", svg)
	}
	if !strings.Contains(svg, `class="axis"`) {
		t.Fatalf("axis label has no class for styling: %s", svg)
	}
}

// TestSVGBarChartShowsValueOnInteraction covers how a day's value is reachable:
// no label sits on the bar, the value comes from the header readout that a
// click or tap (which focuses the column) reveals, with the title as fallback.
func TestSVGBarChartShowsValueOnInteraction(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-25", TokensIn: 10},
		{Bucket: "2026-11-26", TokensIn: 40},
	}
	svg := string(svgBarChart(days, "Tokens", inSeries))

	if !strings.Contains(svg, `class="col"`) {
		t.Fatalf("bars are not wrapped in a focusable column group: %s", svg)
	}
	if !strings.Contains(svg, `tabindex="0"`) {
		t.Fatalf("column group is not focusable, so a click or tap cannot reveal the value: %s", svg)
	}
	// Nothing is drawn on the bars themselves.
	if got := strings.Count(svg, `class="tip"`); got != 0 {
		t.Fatalf("bars carry %d value labels, want none: %s", got, svg)
	}
	// The number is still reachable: a title per column, and the share readout.
	for _, want := range []string{"11-25: 10", "11-26: 40", ">10 &middot; 20.0%<", ">40 &middot; 80.0%<"} {
		if !strings.Contains(svg, want) {
			t.Fatalf("value %q missing: %s", want, svg)
		}
	}
}

// TestSVGBarChartShowsTotalAndShare covers the header band: the series total in
// big type, and per column the day's value as a share of it, revealed only for
// the column that has focus.
func TestSVGBarChartShowsTotalAndShare(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-25", TokensIn: 10},
		{Bucket: "2026-11-26", TokensIn: 30},
	}
	svg := string(svgBarChart(days, "Tokens", inSeries))

	if !strings.Contains(svg, `class="total"`) || !strings.Contains(svg, `>40<`) {
		t.Fatalf("chart lacks the series total 40: %s", svg)
	}
	if got := strings.Count(svg, `class="share"`); got != len(days) {
		t.Fatalf("share readouts = %d, want %d: %s", got, len(days), svg)
	}
	for _, want := range []string{">10 &middot; 25.0%<", ">30 &middot; 75.0%<"} {
		if !strings.Contains(svg, want) {
			t.Fatalf("share readout %s missing: %s", want, svg)
		}
	}
	// The readout must sit after the total, not on top of it.
	var totalX, shareX int
	if _, err := fmt.Sscanf(svg[strings.Index(svg, `class="total"`):], `class="total" x="%d"`, &totalX); err != nil {
		t.Fatalf("parse total x: %v", err)
	}
	if _, err := fmt.Sscanf(svg[strings.Index(svg, `class="share"`):], `class="share" x="%d"`, &shareX); err != nil {
		t.Fatalf("parse share x: %v", err)
	}
	if shareX <= totalX {
		t.Fatalf("share x = %d, total x = %d; the readout overlaps the total", shareX, totalX)
	}
}

// TestShareOf covers the percentage formatting edges: a zero total, a sliver too
// small for one decimal, and a whole.
func TestShareOf(t *testing.T) {
	cases := []struct {
		value, total float64
		want         string
	}{
		{5, 0, "0%"},
		{1, 10000, "<0.1%"},
		{1, 3, "33.3%"},
		{4, 4, "100.0%"},
	}
	for _, c := range cases {
		if got := shareOf(c.value, c.total); got != c.want {
			t.Fatalf("shareOf(%v, %v) = %q, want %q", c.value, c.total, got, c.want)
		}
	}
}

func TestShortBucket(t *testing.T) {
	cases := []struct {
		bucket, want string
	}{
		{"2026-11-26", "11-26"},
		{"2026-11-26T09:00", "09:00"},
		{"weird", "weird"},
	}
	for _, c := range cases {
		if got := shortBucket(c.bucket); got != c.want {
			t.Fatalf("shortBucket(%q) = %q, want %q", c.bucket, got, c.want)
		}
	}
}

// TestChartCSSSelectsAndDims pins the stylesheet contract the markup relies on:
// the share is hidden until its column is hovered or focused, and that fades
// the other columns.
func TestChartCSSSelectsAndDims(t *testing.T) {
	page, err := templateFS.ReadFile("templates/layout.html")
	if err != nil {
		t.Fatalf("read layout: %v", err)
	}
	css := string(page)
	for _, want := range []string{
		".chart .share {",
		".chart .col:hover .share, .chart .col:focus .share { opacity:1; }",
		".chart .legend-day {",
		".chart .col:hover .legend-day, .chart .col:focus .legend-day { opacity:1; }",
		".chart svg:has(.col:is(:hover, :focus)) .legend-all { opacity:0; }",
		".chart svg:has(.col:is(:hover, :focus)) .col:not(:hover, :focus) { opacity:.3; }",
		".chart .total {",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("stylesheet lacks %q", want)
		}
	}
}

// TestSVGBarChartSizesToContent covers the chart's width contract: the natural
// size comes from the bars, and the card around it shrinks to fit. A 100% width
// made the chart stretch inside a wide card and look half empty.
func TestSVGBarChartSizesToContent(t *testing.T) {
	days := []storage.UsageBucket{{Bucket: "2026-11-25"}, {Bucket: "2026-11-26"}}
	svg := string(svgBarChart(days, "Tokens per day", chartSeries{"tokens", func(storage.UsageBucket) float64 { return 0 }}))

	if !strings.Contains(svg, `width="72"`) { // 2 bars at 24 + 12 gap
		t.Fatalf("chart lacks its natural width: %s", svg)
	}
	if !strings.Contains(svg, `style="max-width:100%;height:auto"`) {
		t.Fatalf("chart cannot shrink on a narrow screen: %s", svg)
	}
	if strings.Contains(svg, `width="100%"`) {
		t.Fatalf("chart still stretches to its container: %s", svg)
	}
}

// TestSVGBarChartManyBarsKeepTypeSize covers a 30-bar window: bars narrow
// to hold the 14-bar natural width (30 bars at a 16-unit pitch = 480), so
// the card does not shrink the SVG and halve every number. Axis labels
// thin to every other bar, anchored on the newest.
func TestSVGBarChartManyBarsKeepTypeSize(t *testing.T) {
	days := make([]storage.UsageBucket, 30)
	for i := range days {
		days[i] = storage.UsageBucket{Bucket: fmt.Sprintf("2026-11-%02d", i+1), TokensIn: 10}
	}
	svg := string(svgBarChart(days, "Tokens per day", inSeries))

	if !strings.Contains(svg, `width="480"`) {
		t.Fatalf("30-bar chart does not hold the paired width: %s", svg[:strings.Index(svg, ">")])
	}
	if !strings.Contains(svg, `width="10"`) { // bar width at a 16-unit pitch
		t.Fatalf("30-bar chart bars did not narrow: %s", svg)
	}
	if got := strings.Count(svg, `class="axis"`); got != 15 {
		t.Fatalf("axis labels = %d, want every other bar (15)", got)
	}
	for _, want := range []string{">11-02<", ">11-30<"} { // second bar through today
		if !strings.Contains(svg, want) {
			t.Fatalf("axis lacks %q: %s", want, svg)
		}
	}
	if strings.Contains(svg, ">11-01<") {
		t.Fatalf("axis labels did not thin from the newest bar: %s", svg)
	}
}

// TestSVGBarChartStacksSeries covers the stacked token chart: one segment per
// series, stacked from the baseline without gaps or overlaps, scaled by the
// day's total rather than by one series, with a legend naming them and their
// window totals, swapped per bar on interaction.
func TestSVGBarChartStacksSeries(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-25", TokensIn: 100, TokensCacheRead: 40, TokensCacheWrite: 10, TokensOut: 60},
		// A second, smaller day keeps the peak on day one while making the legend
		// totals a sum rather than a copy of the newest day.
		{Bucket: "2026-11-26", TokensIn: 10, TokensOut: 5},
	}
	svg := string(svgBarChart(days, "Tokens per day", tokenSeries...))

	// in = 100 - 40 - 10 = 50, out = 60, cache read = 40, cache write = 10; the
	// day totals 160, so the tallest allowed stack is chartHeight. Cumulative
	// heights are rounded: 50/160 of 100 is 31, 110/160 is 69, 150/160 is 94 and
	// 160/160 is 100, so the segments are 31, 38, 25 and 6 tall from the baseline.
	for _, want := range []string{
		`class="bar seg0" x="0" y="103" width="24" height="31"`,
		`class="bar seg1" x="0" y="65" width="24" height="38"`,
		`class="bar seg2" x="0" y="40" width="24" height="25"`,
		`class="bar seg3" x="0" y="34" width="24" height="6"`,
	} {
		if !strings.Contains(svg, want) {
			t.Fatalf("segment %q missing: %s", want, svg)
		}
	}
	// The tooltip and the readout carry the day total, not one segment.
	if !strings.Contains(svg, "in 50 &middot; out 60 &middot; cache read 40 &middot; cache write 10") {
		t.Fatalf("column title lacks the per-series values: %s", svg)
	}
	// 160 + 15 over the window.
	if !strings.Contains(svg, `>160 &middot; 91.4%<`) {
		t.Fatalf("readout lacks the day total: %s", svg)
	}
	// A legend names each segment: by default its window total, summed over
	// both days, and per column that bar's own breakdown, for the swap on
	// hover, click or focus. A single-series chart needs neither.
	if got := strings.Count(svg, `class="legend-all"`); got != 1 {
		t.Fatalf("window-total legends = %d, want 1: %s", got, svg)
	}
	if got := strings.Count(svg, `class="legend-day"`); got != len(days) {
		t.Fatalf("per-bar legends = %d, want %d: %s", got, len(days), svg)
	}
	// Each per-bar legend sits inside its column - the only place the
	// hover/focus CSS can reach it - so everything before the first axis
	// label (i.e. the first column) carries the first bar's breakdown.
	firstCol := svg[:strings.Index(svg, `class="axis"`)]
	if !strings.Contains(firstCol, `class="legend-day"`) || !strings.Contains(firstCol, ">in 50<") {
		t.Fatalf("first bar lacks its own legend breakdown: %s", firstCol)
	}
	for _, want := range []string{
		">in 60<", ">out 65<", ">cache read 40<", ">cache write 10<", // window totals
		">in 50<", ">out 60<", // first bar (its cache figures are the window totals above)
		">in 10<", ">out 5<", ">cache read 0<", ">cache write 0<", // second bar
	} {
		if !strings.Contains(svg, want) {
			t.Fatalf("legend lacks %q: %s", want, svg)
		}
	}
	if strings.Contains(string(svgBarChart(days, "Cost", tokenSeries[:1]...)), `class="legend"`) {
		t.Fatal("a single-series chart draws a legend")
	}
}

// TestSVGBarChartAbbreviatesEverywhere pins the chart's one number format: the
// headline, the column title, the readout and the legend all abbreviate, so the
// same figure never appears as "1K" in one place and "1,049" in another.
func TestSVGBarChartAbbreviatesEverywhere(t *testing.T) {
	days := []storage.UsageBucket{{Bucket: "2026-11-25", TokensIn: 1049, TokensOut: 1049}}
	svg := string(svgBarChart(days, "Tokens per day", tokenSeries...))

	for _, want := range []string{
		`class="total" x="0" y="28">2.1K<`,
		"2026-11-25: in 1K &middot; out 1K &middot; cache read 0 &middot; cache write 0",
		`>2.1K &middot; 100.0%<`,
		">in 1K<",
		">out 1K<",
		">cache read 0<",
		">cache write 0<",
	} {
		if !strings.Contains(svg, want) {
			t.Fatalf("chart lacks the abbreviated figure %q: %s", want, svg)
		}
	}
	if strings.Contains(svg, "1,049") {
		t.Fatalf("chart mixes in a grouped number: %s", svg)
	}
}

// TestUncached covers the split the token tables show: cache reads and writes
// come out of the prompt total and can never make it negative.
func TestUncached(t *testing.T) {
	cases := []struct{ in, cachedRead, cachedWrite, want int }{
		{100, 40, 0, 60},
		{100, 0, 10, 90},
		{100, 40, 60, 0},
		{100, 0, 0, 100},
		{100, 250, 0, 0}, // an upstream that reports cache reads above the total
		{100, 250, 50, 0},
	}
	for _, c := range cases {
		if got := uncached(c.in, c.cachedRead, c.cachedWrite); got != c.want {
			t.Errorf("uncached(%d, %d, %d) = %d, want %d", c.in, c.cachedRead, c.cachedWrite, got, c.want)
		}
	}
}

// TestCacheRateOf covers the input cache rate: its edges are no input at all
// and an upstream reporting more cached tokens than input.
func TestCacheRateOf(t *testing.T) {
	cases := []struct {
		cached, in int
		want       float64
	}{
		{0, 0, 0},
		{40, 100, 40},
		{0, 100, 0},
		{100, 100, 100},
		{250, 100, 100},
		{-5, 100, 0}, // a negative counter must not draw a negative bar
		{10, 0, 0},
	}
	for _, c := range cases {
		if got := cacheRateOf(c.cached, c.in); got != c.want {
			t.Errorf("cacheRateOf(%d, %d) = %v, want %v", c.cached, c.in, got, c.want)
		}
	}
}

// TestSVGCacheRateChart covers the rate chart: bars scale to a fixed 100%,
// so a 40% day is 40 units tall even when another day reaches 90%, and the
// headline is the window's weighted average (49 cached of 110 in = 44.5%),
// not the sum or mean of the daily rates.
func TestSVGCacheRateChart(t *testing.T) {
	days := []storage.UsageBucket{
		{Bucket: "2026-11-25", TokensIn: 100, TokensCacheRead: 40, TokensCacheWrite: 5},
		{Bucket: "2026-11-26", TokensIn: 10, TokensCacheRead: 9},
		{Bucket: "2026-11-27"}, // no traffic: a zero bar, no divide by zero
	}
	svg := string(svgCacheRateChart(days, "day"))

	for _, want := range []string{
		`height="40"`, `height="90"`, `height="0"`,
		`class="totalcap" x="0" y="10">average<`,
		`class="total" x="0" y="28">44.5%<`,
		"2026-11-25: 40.0%", "2026-11-26: 90.0%", "2026-11-27: no traffic",
		">40.0%<", ">90.0%<", ">no traffic<",
		// The fixed scale is invisible without telling the reader where 100% is.
		`text-anchor="end">100.0%<`,
	} {
		if !strings.Contains(svg, want) {
			t.Fatalf("cache rate chart lacks %q: %s", want, svg)
		}
	}
	if strings.Contains(svg, "NaN") || strings.Contains(svg, "+Inf") {
		t.Fatalf("cache rate chart produces NaN/Inf: %s", svg)
	}
	// The share-of-total readout a count chart shows would be nonsense here,
	// so each day's readout is its rate alone, not "rate · share".
	for _, bad := range []string{"40.0% &middot;", "90.0% &middot;", "0.0% &middot;"} {
		if strings.Contains(svg, bad) {
			t.Fatalf("day readout %q carries a share: %s", bad, svg)
		}
	}
}
