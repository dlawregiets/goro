package admin

import (
	"fmt"
	"html/template"
	"math"
	"strings"

	"goro/internal/storage"
)

// chartHeight is the bar chart's plot height in SVG units.
const chartHeight = 100

// svgBarChart renders one bar per day as a server-side SVG. value picks the
// series to plot. An all-zero or empty series renders a flat baseline instead of
// dividing by zero.
func svgBarChart(days []storage.DayUsage, label string, value func(storage.DayUsage) float64) template.HTML {
	const (
		barWidth = 24
		gap      = 12
		labelH   = 16
	)
	width := max(len(days)*(barWidth+gap), 1)
	height := chartHeight + labelH

	var peak float64
	values := make([]float64, len(days))
	for i, d := range days {
		v := value(d)
		values[i] = v
		peak = math.Max(peak, v)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" width="100%%" height="%d" role="img" aria-label="%s" style="max-width:%dpx">`,
		width, height, height, template.HTMLEscapeString(label), width)
	fmt.Fprintf(&b, `<title>%s</title>`, template.HTMLEscapeString(label))

	for i, d := range days {
		v := values[i]
		barH := 0.0
		if peak > 0 {
			barH = math.Round(v / peak * chartHeight)
		}
		x := i * (barWidth + gap)
		y := chartHeight - barH
		// Each column is a focusable group: hovering or tapping it (which focuses
		// it) reveals the value, so touch works without JavaScript.
		fmt.Fprintf(&b, `<g class="col" tabindex="0"><title>%s: %s</title>`, d.Day, formatValue(v))
		fmt.Fprintf(&b, `<rect class="bar" x="%d" y="%.0f" width="%d" height="%.0f" rx="2"/>`,
			x, y, barWidth, barH)
		fmt.Fprintf(&b, `<text class="tip" x="%d" y="%.0f" text-anchor="middle">%s</text>`,
			x+barWidth/2, max(y-4, 10), formatValue(v))
		fmt.Fprintf(&b, `</g>`)
		fmt.Fprintf(&b, `<text class="axis" x="%d" y="%d">%s</text>`,
			x, chartHeight+12, shortDay(d.Day))
	}

	fmt.Fprintf(&b, `<line class="baseline" x1="0" y1="%d" x2="%d" y2="%d"/></svg>`,
		chartHeight, width, chartHeight)
	return template.HTML(b.String())
}

// shortDay renders a YYYY-MM-DD day as MM-DD for an axis tick.
func shortDay(day string) string {
	if len(day) == len("2006-01-02") {
		return day[5:]
	}
	return day
}

// formatValue renders a chart value without trailing zeros.
func formatValue(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.4g", v)
}
