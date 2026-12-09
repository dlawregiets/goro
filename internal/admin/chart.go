package admin

import (
	"fmt"
	"html/template"
	"math"
	"strings"

	"github.com/dlawregiets/goro/internal/storage"
)

// chartHeight is the bar chart's plot height in SVG units.
const chartHeight = 100

// totalBand is the header space above the plot, holding the series total and the
// selected day's share of it.
const totalBand = 34

// chartSeries is one stack segment of a bar chart. value is that segment's size
// for a day; label names it in the legend, the column titles and the column
// readout.
type chartSeries struct {
	label string
	value func(storage.DayUsage) float64
}

// chartOptions overrides how svgBarChartOpts summarizes a window. The zero
// value keeps the default: the window total as the headline, bars scaled to
// the tallest day, and a day's share of the total as its readout.
type chartOptions struct {
	caption  string  // header caption; "total" when empty
	headline string  // header figure; the window total when empty
	max      float64 // fixed scale peak; the tallest day when zero
	// valueFormat formats a day's value in its title and readout; abbr when
	// nil. Set, the readout is the formatted value alone: a rate has no
	// share of a total worth showing.
	valueFormat func(float64) string
}

// svgBarChart renders one stacked bar per day as a server-side SVG, the series
// drawn bottom-up in the order given. An all-zero or empty window renders a flat
// baseline instead of dividing by zero.
func svgBarChart(days []storage.DayUsage, label string, series ...chartSeries) template.HTML {
	return svgBarChartOpts(days, label, chartOptions{}, series...)
}

func svgBarChartOpts(days []storage.DayUsage, label string, opts chartOptions, series ...chartSeries) template.HTML {
	const (
		barWidth = 24
		gap      = 12
		labelH   = 16
		legendH  = 18
		// charW is the monospace advance of the legend at 10px (0.6em), used to
		// lay its items out. charW18 is the same for the 18px total, used to place
		// the share readout right after it.
		charW   = 6
		charW18 = 10.8
	)
	// The peak is a day's stack total, so every bar keeps its true height.
	peak, total := 0.0, 0.0
	totals := make([]float64, len(days))
	seriesTotals := make([]float64, len(series))
	for i, d := range days {
		for j, s := range series {
			v := s.value(d)
			totals[i] += v
			seriesTotals[j] += v
		}
		peak = math.Max(peak, totals[i])
		total += totals[i]
	}
	// The legend carries each series' window total, so the stacked chart reports
	// how the combined total above splits, not only the sum. It abbreviates like
	// the headline, the column titles and the readout, so one figure is never
	// printed two ways.
	legendText := func(j int) string {
		return series[j].label + " " + abbr(seriesTotals[j])
	}
	width := max(len(days)*(barWidth+gap), 1)
	showLegend := len(series) > 1
	if showLegend {
		// The legend can outgrow a short window's bars, and the root SVG clips to
		// its viewport, so the natural width has to cover it too.
		legendW := 0
		for j := range series {
			legendW += 11 + len(legendText(j))*charW + 12
		}
		width = max(width, legendW)
	}
	height := totalBand + chartHeight + labelH
	if showLegend {
		height += legendH
	}

	var b strings.Builder
	// The width is the chart's natural size, not 100%: the card around it shrinks
	// to fit, so the bars fill their box instead of half of a wide one.
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="%s" style="max-width:100%%;height:auto">`,
		width, height, width, height, template.HTMLEscapeString(seriesLabels(label, series)))
	fmt.Fprintf(&b, `<title>%s</title>`, template.HTMLEscapeString(label))

	// The series total sits above the bars; the selected day's share appears
	// right after it, at a fixed offset so the two never overlap. A rate chart
	// overrides both: its headline is the window average, not a sum.
	valueText := func(v float64) string {
		if opts.valueFormat != nil {
			return opts.valueFormat(v)
		}
		return abbr(v)
	}
	headline := opts.headline
	if headline == "" {
		headline = abbr(total)
	}
	caption := opts.caption
	if caption == "" {
		caption = "total"
	}
	shareX := int(float64(len(headline))*charW18) + 18
	fmt.Fprintf(&b, `<text class="totalcap" x="0" y="10">%s</text>`, caption)
	fmt.Fprintf(&b, `<text class="total" x="0" y="28">%s</text>`, headline)

	// scale turns a token count into plot units; a zero peak keeps every segment
	// flat instead of dividing by zero. A fixed max (a rate's 100%) wins over
	// the tallest day, so bar heights keep their absolute meaning.
	scalePeak := peak
	if opts.max > 0 {
		scalePeak = opts.max
	}
	scale := func(v float64) float64 {
		if scalePeak == 0 {
			return 0
		}
		return math.Round(v / scalePeak * chartHeight)
	}

	for i, d := range days {
		x := i * (barWidth + gap)
		// Each column is a focusable group: hovering, clicking or tapping it
		// reveals that day's values and share in the header, so touch works
		// without JavaScript. The values are not drawn on the bar itself.
		fmt.Fprintf(&b, `<g class="col" tabindex="0"><title>%s: %s</title>`,
			d.Day, seriesTitle(series, d, valueText))
		// Segments stack from the baseline. Cumulative heights are rounded, not
		// each segment, so the stack's top matches the bar total and no hairline
		// gap or overlap appears between segments.
		cum := 0.0
		for j, s := range series {
			from := scale(cum)
			cum += s.value(d)
			to := scale(cum)
			fmt.Fprintf(&b, `<rect class="bar seg%d" x="%d" y="%.0f" width="%d" height="%.0f" rx="2"/>`,
				j, x, totalBand+chartHeight-to, barWidth, to-from)
		}
		// The share is inside the column, so the focused bar is the one that shows
		// it; CSS hides it for every other column. A formatted rate stands alone.
		shareText := valueText(totals[i]) + " &middot; " + shareOf(totals[i], total)
		if opts.valueFormat != nil {
			shareText = valueText(totals[i])
		}
		fmt.Fprintf(&b, `<text class="share" x="%d" y="28">%s</text>`, shareX, shareText)
		fmt.Fprintf(&b, `</g>`)
		fmt.Fprintf(&b, `<text class="axis" x="%d" y="%d">%s</text>`,
			x, totalBand+chartHeight+12, shortDay(d.Day))
	}

	if showLegend {
		legendX := 0
		legendY := totalBand + chartHeight + labelH + 12
		for j := range series {
			fmt.Fprintf(&b, `<rect class="bar seg%d" x="%d" y="%d" width="7" height="7"/>`,
				j, legendX, legendY-8)
			fmt.Fprintf(&b, `<text class="legend" x="%d" y="%d">%s</text>`,
				legendX+11, legendY, template.HTMLEscapeString(legendText(j)))
			legendX += 11 + len(legendText(j))*charW + 12
		}
	}

	fmt.Fprintf(&b, `<line class="baseline" x1="0" y1="%d" x2="%d" y2="%d"/></svg>`,
		totalBand+chartHeight, width, totalBand+chartHeight)
	return template.HTML(b.String())
}

// svgCacheRateChart renders each day's input cache rate, with the window's
// weighted average (total cached over total input) as the headline: summing
// daily percentages would be meaningless, and busy days should count more
// than quiet ones. Bars scale to a fixed 100%, so heights stay comparable.
func svgCacheRateChart(days []storage.DayUsage) template.HTML {
	var in, cached int
	for _, d := range days {
		in += d.TokensIn
		cached += d.TokensCacheRead
	}
	return svgBarChartOpts(days, "Cache rate per day", chartOptions{
		caption:     "average",
		headline:    formatPercent(cacheRateOf(cached, in)),
		max:         100,
		valueFormat: formatPercent,
	}, chartSeries{"cache rate", func(d storage.DayUsage) float64 {
		return cacheRateOf(d.TokensCacheRead, d.TokensIn)
	}})
}

// seriesLabels names the chart and the series it stacks, for the accessible
// label.
func seriesLabels(label string, series []chartSeries) string {
	if len(series) < 2 {
		return label
	}
	labels := make([]string, len(series))
	for i, s := range series {
		labels[i] = s.label
	}
	return label + " (" + strings.Join(labels, ", ") + ")"
}

// seriesTitle lists a day's values across all series, for the column tooltip. A
// single series needs no name.
func seriesTitle(series []chartSeries, d storage.DayUsage, format func(float64) string) string {
	if len(series) == 1 {
		return format(series[0].value(d))
	}
	parts := make([]string, len(series))
	for i, s := range series {
		parts[i] = fmt.Sprintf("%s %s", s.label, format(s.value(d)))
	}
	return strings.Join(parts, " &middot; ")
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
	return formatPercent(value / total * 100)
}

// formatPercent renders a percentage under a sliver too small for one decimal.
func formatPercent(pct float64) string {
	if pct > 0 && pct < 0.1 {
		return "<0.1%"
	}
	return fmt.Sprintf("%.1f%%", pct)
}

// formatValue renders a value under a thousand without trailing zeros.
func formatValue(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.4g", v)
}
