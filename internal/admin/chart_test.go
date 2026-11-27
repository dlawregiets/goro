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
