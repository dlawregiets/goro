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

// totalBand is the header space above the plot, holding the series total and the
// selected day's share of it.
const totalBand = 34

// svgBarChart renders one bar per day as a server-side SVG. value picks the
// series to plot. An all-zero or empty series renders a flat baseline instead of
// dividing by zero.
func svgBarChart(days []storage.DayUsage, label string, value func(storage.DayUsage) float64) template.HTML {
	const (
		barWidth = 24
		gap      = 12
		labelH   = 16
		// charW is the monospace advance at the total's 18px size (0.6em), used
		// to place the share readout right after the total.
		charW = 10.8
	)
	width := max(len(days)*(barWidth+gap), 1)
	height := totalBand + chartHeight + labelH

	var peak, total float64
	values := make([]float64, len(days))
	for i, d := range days {
		v := value(d)
		values[i] = v
		peak = math.Max(peak, v)
		total += v
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" width="100%%" height="%d" role="img" aria-label="%s" style="max-width:%dpx">`,
		width, height, height, template.HTMLEscapeString(label), width)
	fmt.Fprintf(&b, `<title>%s</title>`, template.HTMLEscapeString(label))

	// The series total sits above the bars; the selected day's share appears
	// right after it, at a fixed offset so the two never overlap.
	totalText := formatValue(total)
	shareX := int(float64(len(totalText))*charW) + 18
	fmt.Fprintf(&b, `<text class="totalcap" x="0" y="10">total</text>`)
	fmt.Fprintf(&b, `<text class="total" x="0" y="28">%s</text>`, totalText)

	for i, d := range days {
		v := values[i]
		barH := 0.0
		if peak > 0 {
			barH = math.Round(v / peak * chartHeight)
		}
		x := i * (barWidth + gap)
		y := totalBand + chartHeight - barH
		// Each column is a focusable group: hovering or tapping it (which focuses
		// it) reveals the value, so touch works without JavaScript.
		fmt.Fprintf(&b, `<g class="col" tabindex="0"><title>%s: %s</title>`, d.Day, formatValue(v))
		fmt.Fprintf(&b, `<rect class="bar" x="%d" y="%.0f" width="%d" height="%.0f" rx="2"/>`,
			x, y, barWidth, barH)
		fmt.Fprintf(&b, `<text class="tip" x="%d" y="%.0f" text-anchor="middle">%s</text>`,
			x+barWidth/2, max(y-4, totalBand+10), formatValue(v))
		// The share is inside the column, so the focused bar is the one that shows
		// it; CSS hides it for every other column.
		fmt.Fprintf(&b, `<text class="share" x="%d" y="28">%s &middot; %s</text>`,
			shareX, formatValue(v), shareOf(v, total))
		fmt.Fprintf(&b, `</g>`)
		fmt.Fprintf(&b, `<text class="axis" x="%d" y="%d">%s</text>`,
			x, totalBand+chartHeight+12, shortDay(d.Day))
	}

	fmt.Fprintf(&b, `<line class="baseline" x1="0" y1="%d" x2="%d" y2="%d"/></svg>`,
		totalBand+chartHeight, width, totalBand+chartHeight)
	return template.HTML(b.String())
}

// shortDay renders a YYYY-MM-DD day as MM-DD for an axis tick.
func shortDay(day string) string {
	if len(day) == len("2006-01-02") {
		return day[5:]
	}
	return day
}

// shareOf renders value as a percentage of total, for the selected-day readout.
func shareOf(value, total float64) string {
	if total <= 0 {
		return "0%"
	}
	pct := value / total * 100
	if pct > 0 && pct < 0.1 {
		return "<0.1%"
	}
	return fmt.Sprintf("%.1f%%", pct)
}

// formatValue renders a chart value without trailing zeros.
func formatValue(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.4g", v)
}
