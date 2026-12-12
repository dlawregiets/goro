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
	value func(storage.UsageBucket) float64
}

// chartOptions overrides how svgBarChartOpts summarizes a window. The zero
// value keeps the default: the window total as the headline, bars scaled to
// the tallest day, and a day's share of the total as its readout.
type chartOptions struct {
	caption  string  // header caption; "total" when empty
	headline string  // header figure; the window total when empty
	max      float64 // fixed scale peak; the tallest day when zero
	// valueText overrides a day's title and readout. Set, the readout is that
	// text alone: a rate has no share of a window total worth showing.
	valueText func(storage.UsageBucket) string
}

// svgBarChart renders one stacked bar per bucket as a server-side SVG, the
// series drawn bottom-up in the order given. An all-zero or empty window renders
// a flat baseline instead of dividing by zero.
func svgBarChart(days []storage.UsageBucket, label string, series ...chartSeries) template.HTML {
	return svgBarChartOpts(days, label, chartOptions{}, series...)
}

func svgBarChartOpts(days []storage.UsageBucket, label string, opts chartOptions, series ...chartSeries) template.HTML {
	const (
		labelH  = 16
		legendH = 18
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
	// The series total sits above the bars; the selected day's share appears
	// right after it, at a fixed offset so the two never overlap. A rate chart
	// overrides both: its headline is the window average, not a sum.
	headline := abbr(total)
	if opts.headline != "" {
		headline = opts.headline
	}
	caption := "total"
	if opts.caption != "" {
		caption = opts.caption
	}
	shareX := int(float64(len(headline))*charW18) + 18

	// The legend carries each series' window total, so the stacked chart reports
	// how the combined total above splits, not only the sum. It abbreviates like
	// the headline, the column titles and the readout, so one figure is never
	// printed two ways. Hovering, clicking or focusing a bar swaps it (see the
	// per-column legend below) for that bar's breakdown instead.
	legendText := func(j int) string {
		return series[j].label + " " + abbr(seriesTotals[j])
	}
	dayLegendText := func(i, j int) string {
		return series[j].label + " " + abbr(series[j].value(days[i]))
	}
	// Bars past 14 narrow to hold the chart at its 14-bar natural width
	// (504 units), matching the width that pairs two-per-row on desktop.
	// Without this a 30-day chart is 1080 units wide, the card shrinks the
	// SVG to fit its half-row cell, and every number renders at roughly
	// half size. Narrower bars keep the type at full size; axis labels
	// thin out below so they do not collide at the narrower pitch.
	step := 24 + 12
	if len(days) > 14 {
		step = max(504/len(days), 1)
	}
	barWidth := step * 2 / 3 // the rest of the pitch is the gap
	// An axis label is ~28 units of 9px mono type; show only every
	// labelEvery-th bar's, counting back from the newest so the last
	// bucket (today) is always labelled.
	labelEvery := max(1, (28+step-1)/step)
	width := max(len(days)*step, 1)
	showLegend := len(series) > 1
	// legendX is each legend item's left edge. A slot is as wide as its widest
	// text - the window total or any bar's breakdown - so swapping the legend
	// on interaction never shifts the items. The width has to cover the legend
	// anyway: it can outgrow a short window's bars, and the root SVG clips to
	// its viewport.
	var legendX []int
	if showLegend {
		legendX = make([]int, len(series))
		legendW := 0
		for j := range series {
			legendX[j] = legendW
			w := len(legendText(j))
			for i := range days {
				w = max(w, len(dayLegendText(i, j)))
			}
			legendW += 11 + w*charW + 12
		}
		width = max(width, legendW)
	}
	// A fixed scale is invisible otherwise: every other chart scales the tallest
	// day to full height, so a reader would take this chart's tallest bar as
	// 100%. Draw the ceiling as a reference line and label it, widening the
	// chart so the label clears the headline.
	ceilText := ""
	if opts.max > 0 {
		ceilText = formatPercent(opts.max)
		width = max(width, shareX+len(ceilText)*charW+6)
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

	fmt.Fprintf(&b, `<text class="totalcap" x="0" y="10">%s</text>`, template.HTMLEscapeString(caption))
	fmt.Fprintf(&b, `<text class="total" x="0" y="28">%s</text>`, template.HTMLEscapeString(headline))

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

	// The legend row under the axis labels; the per-bar copies inside each
	// column reuse the same row, so the swap happens in place.
	legendY := totalBand + chartHeight + labelH + 12

	for i, d := range days {
		x := i * step
		// Each column is a focusable group: hovering, clicking or tapping it
		// reveals that day's values and share in the header, so touch works
		// without JavaScript. The values are not drawn on the bar itself.
		title := seriesTitle(series, d)
		if opts.valueText != nil {
			title = opts.valueText(d)
		}
		fmt.Fprintf(&b, `<g class="col" tabindex="0"><title>%s: %s</title>`,
			d.Bucket, title)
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
		shareText := abbr(totals[i]) + " &middot; " + shareOf(totals[i], total)
		if opts.valueText != nil {
			shareText = opts.valueText(d)
		}
		fmt.Fprintf(&b, `<text class="share" x="%d" y="28">%s</text>`, shareX, shareText)
		// The bar's own legend breakdown, at the legend's spots below the axis.
		// CSS shows it only while this column is hovered or focused, in place of
		// the window-total legend, so the two never sit on top of each other.
		if showLegend {
			fmt.Fprintf(&b, `<g class="legend-day">`)
			for j := range series {
				fmt.Fprintf(&b, `<rect class="bar seg%d" x="%d" y="%d" width="7" height="7"/>`,
					j, legendX[j], legendY-8)
				fmt.Fprintf(&b, `<text class="legend" x="%d" y="%d">%s</text>`,
					legendX[j]+11, legendY, template.HTMLEscapeString(dayLegendText(i, j)))
			}
			fmt.Fprintf(&b, `</g>`)
		}
		fmt.Fprintf(&b, `</g>`)
		if (len(days)-1-i)%labelEvery == 0 {
			fmt.Fprintf(&b, `<text class="axis" x="%d" y="%d">%s</text>`,
				x, totalBand+chartHeight+12, shortBucket(d.Bucket))
		}
	}

	if showLegend {
		fmt.Fprintf(&b, `<g class="legend-all">`)
		for j := range series {
			fmt.Fprintf(&b, `<rect class="bar seg%d" x="%d" y="%d" width="7" height="7"/>`,
				j, legendX[j], legendY-8)
			fmt.Fprintf(&b, `<text class="legend" x="%d" y="%d">%s</text>`,
				legendX[j]+11, legendY, template.HTMLEscapeString(legendText(j)))
		}
		fmt.Fprintf(&b, `</g>`)
	}

	if ceilText != "" {
		fmt.Fprintf(&b, `<line class="baseline" x1="0" y1="%d" x2="%d" y2="%d"/>`, totalBand, width, totalBand)
		fmt.Fprintf(&b, `<text class="axis" x="%d" y="%d" text-anchor="end">%s</text>`,
			width, totalBand-4, ceilText)
	}

	fmt.Fprintf(&b, `<line class="baseline" x1="0" y1="%d" x2="%d" y2="%d"/></svg>`,
		totalBand+chartHeight, width, totalBand+chartHeight)
	return template.HTML(b.String())
}

// svgCacheRateChart renders each bucket's input cache rate, with the window's
// weighted average (total cached over total input) as the headline: summing
// daily percentages would be meaningless, and busy days should count more
// than quiet ones. Bars scale to a fixed 100%, so heights stay comparable.
func svgCacheRateChart(days []storage.UsageBucket, unit string) template.HTML {
	var in, cached int
	for _, d := range days {
		in += d.TokensIn
		cached += d.TokensCacheRead
	}
	return svgBarChartOpts(days, "Cache rate per "+unit, chartOptions{
		caption:   "average",
		headline:  formatPercent(cacheRateOf(cached, in)),
		max:       100,
		valueText: cacheRateText,
	}, chartSeries{"cache rate", func(d storage.UsageBucket) float64 {
		return cacheRateOf(d.TokensCacheRead, d.TokensIn)
	}})
}

// cacheRateText reports a day's rate, or says there was nothing to measure: a
// day with no input tokens has no rate, and printing 0.0% would claim the
// upstream reported one.
func cacheRateText(d storage.UsageBucket) string {
	if d.TokensIn <= 0 {
		return "no traffic"
	}
	return formatPercent(cacheRateOf(d.TokensCacheRead, d.TokensIn))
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
func seriesTitle(series []chartSeries, d storage.UsageBucket) string {
	if len(series) == 1 {
		return abbr(series[0].value(d))
	}
	parts := make([]string, len(series))
	for i, s := range series {
		parts[i] = fmt.Sprintf("%s %s", s.label, abbr(s.value(d)))
	}
	return strings.Join(parts, " &middot; ")
}

// shortBucket renders a bucket label as an axis tick: MM-DD for a day, HH:MM
// for an hour.
func shortBucket(bucket string) string {
	switch len(bucket) {
	case len("2006-01-02"):
		return bucket[5:]
	case len("2006-01-02T15:00"):
		return bucket[11:]
	default:
		return bucket
	}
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
