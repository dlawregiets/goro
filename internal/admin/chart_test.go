package admin

import (
	"strings"
	"testing"

	"goro/internal/storage"
)

func TestSVGBarChartScale(t *testing.T) {
	days := []storage.DayUsage{
		{Day: "2026-11-24", TokensIn: 10},
		{Day: "2026-11-25", TokensIn: 40},
		{Day: "2026-11-26", TokensIn: 20},
	}

	svg := string(svgBarChart(days, "Tokens per day", func(d storage.DayUsage) float64 { return float64(d.TokensIn) }))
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
	days := []storage.DayUsage{
		{Day: "2026-11-25"},
		{Day: "2026-11-26"},
	}

	svg := string(svgBarChart(days, "Tokens per day", func(d storage.DayUsage) float64 { return float64(d.TokensIn) }))
	if !strings.Contains(svg, "</svg>") {
		t.Fatalf("all-zero chart is broken: %s", svg)
	}
	if strings.Contains(svg, "NaN") || strings.Contains(svg, "+Inf") {
		t.Fatalf("all-zero chart divides by zero: %s", svg)
	}
}

func TestSVGBarChartEmpty(t *testing.T) {
	svg := string(svgBarChart(nil, "Tokens per day", func(d storage.DayUsage) float64 { return 0 }))
	if !strings.Contains(svg, "</svg>") {
		t.Fatalf("empty chart is broken: %s", svg)
	}
}

// TestSVGBarChartUsesCSSClasses guards against var() in presentation attributes:
// SVG attributes cannot resolve CSS variables, so an invalid fill renders black.
func TestSVGBarChartUsesCSSClasses(t *testing.T) {
	svg := string(svgBarChart([]storage.DayUsage{{Day: "2026-11-26", TokensIn: 5}}, "Tokens", func(d storage.DayUsage) float64 {
		return float64(d.TokensIn)
	}))

	for _, bad := range []string{`fill="var(`, `stroke="var(`} {
		if strings.Contains(svg, bad) {
			t.Fatalf("chart uses %q, which browsers cannot resolve: %s", bad, svg)
		}
	}
	if !strings.Contains(svg, `class="bar"`) {
		t.Fatalf("bar has no class for styling: %s", svg)
	}
	if !strings.Contains(svg, `class="axis"`) {
		t.Fatalf("axis label has no class for styling: %s", svg)
	}
}

// TestSVGBarChartShowsValueOnInteraction covers the value label each bar must
// reveal on hover and on click (which focuses it, so touch works too).
func TestSVGBarChartShowsValueOnInteraction(t *testing.T) {
	days := []storage.DayUsage{
		{Day: "2026-11-25", TokensIn: 10},
		{Day: "2026-11-26", TokensIn: 40},
	}
	svg := string(svgBarChart(days, "Tokens", func(d storage.DayUsage) float64 { return float64(d.TokensIn) }))

	if !strings.Contains(svg, `class="col"`) {
		t.Fatalf("bars are not wrapped in a focusable column group: %s", svg)
	}
	if !strings.Contains(svg, `tabindex="0"`) {
		t.Fatalf("column group is not focusable, so a click or tap cannot reveal the value: %s", svg)
	}
	// One value label per bar, carrying the number for that day.
	if got := strings.Count(svg, `class="tip"`); got != len(days) {
		t.Fatalf("value labels = %d, want %d: %s", got, len(days), svg)
	}
	for _, want := range []string{">10<", ">40<"} {
		if !strings.Contains(svg, want) {
			t.Fatalf("value label %s missing: %s", want, svg)
		}
	}
}
