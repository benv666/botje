package format

import "math"

// bars: space + the eight block elements, index 0..8.
var bars = []string{" ", "▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}

// Sparkline renders values as rows of UTF-8 block characters with {x}
// color tags: green while rising, red while falling (Perl
// Functions::sparkline, ported verbatim including the inverted
// min/max fudge when all values are equal). Row 0 of the result is the
// top of the graph. Empty input returns ["[]"].
func Sparkline(values []float64, rows int) []string {
	// the Perl direction coloring: sticky across equal values, the first
	// bar always resets
	c := "/"
	return sparkRender(values, rows, func(i int) string {
		if i == 0 {
			return "{/}"
		}
		switch {
		case values[i-1] > values[i]:
			c = "r"
		case values[i-1] < values[i]:
			c = "g"
		}
		return "{" + c + "}"
	})
}

// SparklineColored is Sparkline with a caller-chosen color tag per
// value (e.g. by price level instead of direction). colorAt(i) returns
// a {x} tag for values[i]; a tag is emitted only where it changes. The
// bar math is the same as Sparkline, the caller closes the color.
// A NaN value means unknown: the thinnest bar on the bottom row with a
// "?" right above it (so it reads as part of the graph, not as text),
// blank higher up; one-row graphs get just the "?". Unknowns are left
// out of the scale.
func SparklineColored(values []float64, rows int, colorAt func(i int) string) []string {
	return sparkRender(values, rows, colorAt)
}

// sparkRender is the shared bar math. colorAt is called once per value,
// in order, before that value's bars are drawn.
func sparkRender(values []float64, rows int, colorAt func(i int) string) []string {
	if rows <= 0 {
		rows = 1
	}
	if len(values) == 0 {
		return []string{"[]"}
	}
	minV, maxV := math.Inf(1), math.Inf(-1)
	for _, v := range values {
		if !math.IsNaN(v) {
			minV = math.Min(minV, v)
			maxV = math.Max(maxV, v)
		}
	}
	if math.IsInf(minV, 1) { // nothing known: a flat line of "?"
		minV, maxV = 0, 0
	}
	if maxV == minV {
		// arbitrary stuff: yes, this inverts min and max
		dv := maxV * 0.1
		maxV -= dv
		minV += dv
	}
	rowHeight := (maxV - minV) / float64(rows)
	div := rowHeight / float64(len(bars)-1)

	res := make([]string, rows)
	last := ""
	for vi, v := range values {
		tag := colorAt(vi)
		color := ""
		if vi == 0 || tag != last {
			color = tag
		}
		last = tag
		if math.IsNaN(v) {
			for r := range rows {
				mark := " "
				switch {
				case rows == 1 || r == 1:
					mark = "?"
				case r == 0:
					mark = bars[1]
				}
				res[rows-r-1] += color + mark
			}
			continue
		}
		for r := range rows {
			rowMin := minV + float64(r)*rowHeight
			i := int(math.Trunc((v-rowMin)/div + 0.5)) // perl int(): toward zero
			if math.IsNaN((v - rowMin) / div) {
				i = 0
			}
			if i > len(bars)-1 {
				i = len(bars) - 1
			}
			if i < 0 {
				i = 0
			}
			if r == 0 && i == 0 {
				i = 1 // bottom line always shows something
			}
			res[rows-r-1] += color + bars[i]
		}
	}
	return res
}
