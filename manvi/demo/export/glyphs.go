package export

import (
	"strconv"
	"strings"
	"sync"
)

// shape is part of a drawn character, in a cellW by cellH box. A zero Width
// fills the path; otherwise it is stroked that wide. A zero Alpha is opaque.
type shape struct {
	D     string  `json:"d"`
	Width float64 `json:"w,omitzero"`
	Alpha float64 `json:"a,omitzero"`
}

// boxArms describes U+250C to U+254B and the other joinable box characters as
// the weight of their up, right, down and left arms: 0 none, 1 light, 2 heavy,
// 3 double. It is built on first use: every manvi command would pay for it at
// start, and only a demo export draws.
var boxArms = sync.OnceValue(func() map[rune]string {
	m := map[rune]string{0x2500: "0101", 0x2501: "0202", 0x2502: "1010", 0x2503: "2020"}
	add := func(first rune, arms string) {
		for i, a := range strings.Fields(arms) {
			m[first+rune(i)] = a
		}
	}
	add(0x250C, `0110 0210 0120 0220 0011 0012 0021 0022 1100 1200 2100 2200 1001 1002 2001 2002
		1110 1210 2110 1120 2120 2210 1220 2220 1011 1012 2011 1021 2021 2012 1022 2022
		0111 0112 0211 0212 0121 0122 0221 0222 1101 1102 1201 1202 2101 2102 2201 2202
		1111 1112 1211 1212 2111 1121 2121 2112 2211 1122 1221 2212 1222 2122 2221 2222`)
	add(0x2550, `0303 3030 0310 0130 0330 0013 0031 0033 1300 3100 3300 1003 3001 3003
		1310 3130 3330 1013 3031 3033 0313 0131 0333 1303 3101 3303 1313 3131 3333`)
	add(0x2574, `0001 1000 0100 0010 0002 2000 0200 0020 0201 1020 0102 2010`)
	return m
})

// dashed maps the dashed lines to their dash count and weight.
var dashed = map[rune]struct {
	n        int
	weight   float64
	vertical bool
}{
	0x2504: {3, light, false}, 0x2505: {3, heavy, false}, 0x2506: {3, light, true}, 0x2507: {3, heavy, true},
	0x2508: {4, light, false}, 0x2509: {4, heavy, false}, 0x250A: {4, light, true}, 0x250B: {4, heavy, true},
	0x254C: {2, light, false}, 0x254D: {2, heavy, false}, 0x254E: {2, light, true}, 0x254F: {2, heavy, true},
}

const (
	light      = 1.2
	heavy      = 2.6
	doubleGap  = 1.8
	doubleLine = 1.0
)

var curves = map[rune]string{
	0x256D: "M5 20L5 15Q5 10 10 10",
	0x256E: "M0 10Q5 10 5 15L5 20",
	0x256F: "M0 10Q5 10 5 5L5 0",
	0x2570: "M5 0L5 5Q5 10 10 10",
	0x2571: "M0 20L10 0",
	0x2572: "M0 0L10 20",
	0x2573: "M0 20L10 0M0 0L10 20",
}

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// box is a filled rectangle from (x0,y0) to (x1,y1).
func box(x0, y0, x1, y1 float64) string {
	return "M" + num(x0) + " " + num(y0) + "H" + num(x1) + "V" + num(y1) + "H" + num(x0) + "Z"
}

// shapesFor returns the drawing for a box or block character, or false for a
// character the font should draw. Lines reach the cell's edges exactly, so
// neighbouring cells join whatever font the viewer has.
func shapesFor(r rune) ([]shape, bool) {
	if d, ok := curves[r]; ok {
		return []shape{{D: d, Width: light}}, true
	}
	if a, ok := boxArms()[r]; ok {
		return []shape{{D: armPath(a)}}, true
	}
	if d, ok := dashed[r]; ok {
		var b strings.Builder
		length := float64(cellW)
		if d.vertical {
			length = cellH
		}
		step := length / float64(d.n)
		for i := range d.n {
			from, to := float64(i)*step+step*0.15, float64(i+1)*step-step*0.15
			if d.vertical {
				b.WriteString(box(cellW/2-d.weight/2, from, cellW/2+d.weight/2, to))
			} else {
				b.WriteString(box(from, cellH/2-d.weight/2, to, cellH/2+d.weight/2))
			}
		}
		return []shape{{D: b.String()}}, true
	}
	return blockShapes(r)
}

// armPath draws a junction. The arms are in the order up, right, down, left.
func armPath(arms string) string {
	var w [4]int
	for i := range w {
		w[i] = int(arms[i] - '0')
	}
	thick := func(k int) float64 {
		switch w[k] {
		case 1:
			return light
		case 2:
			return heavy
		case 3:
			return doubleGap*2 + doubleLine
		}
		return 0
	}
	var b strings.Builder
	for k := range 4 {
		if w[k] == 0 {
			continue
		}
		// The two arms at right angles to this one, ordered by the side of the
		// centre they are on: the smaller coordinate first.
		low, high := 3, 1
		if k == 1 || k == 3 {
			low, high = 0, 2
		}
		if w[k] != 3 {
			reach := max(thick(low), thick(high)) / 2
			b.WriteString(armBox(k, 0, thick(k), reach))
			continue
		}
		for _, side := range []struct {
			offset     float64
			near, away int
		}{{-doubleGap, low, high}, {doubleGap, high, low}} {
			reach := doubleLine / 2
			switch {
			case w[side.near] == 3:
				reach = -doubleGap + doubleLine/2
			case w[side.away] == 3:
				reach = doubleGap + doubleLine/2
			case w[side.near] != 0 || w[side.away] != 0:
				reach = max(thick(low), thick(high)) / 2
			}
			b.WriteString(armBox(k, side.offset, doubleLine, reach))
		}
	}
	return b.String()
}

// armBox is arm k from the cell's edge to reach past its centre.
func armBox(k int, offset, width, reach float64) string {
	const cx, cy = cellW / 2.0, cellH / 2.0
	switch k {
	case 0:
		return box(cx+offset-width/2, 0, cx+offset+width/2, cy+reach)
	case 1:
		return box(cx-reach, cy+offset-width/2, cellW, cy+offset+width/2)
	case 2:
		return box(cx+offset-width/2, cy-reach, cx+offset+width/2, cellH)
	}
	return box(0, cy+offset-width/2, cx+reach, cy+offset+width/2)
}

// blockShapes draws the block elements, U+2580 to U+259F.
func blockShapes(r rune) ([]shape, bool) {
	const w, h = float64(cellW), float64(cellH)
	fill := func(d string) ([]shape, bool) { return []shape{{D: d}}, true }
	switch {
	case r == 0x2580:
		return fill(box(0, 0, w, h/2))
	case r >= 0x2581 && r <= 0x2588:
		return fill(box(0, h-h*float64(r-0x2580)/8, w, h))
	case r >= 0x2589 && r <= 0x258F:
		return fill(box(0, 0, w*float64(0x2590-r)/8, h))
	case r == 0x2590:
		return fill(box(w/2, 0, w, h))
	case r >= 0x2591 && r <= 0x2593:
		return []shape{{D: box(0, 0, w, h), Alpha: float64(r-0x2590) * 0.25}}, true
	case r == 0x2594:
		return fill(box(0, 0, w, h/8))
	case r == 0x2595:
		return fill(box(w-w/8, 0, w, h))
	case r >= 0x2596 && r <= 0x259F:
		// Bits are upper left, upper right, lower left, lower right.
		quads := [...]int{4, 8, 1, 13, 9, 7, 11, 2, 6, 14}[r-0x2596]
		var b strings.Builder
		for i := range 4 {
			if quads&(1<<i) != 0 {
				x, y := float64(i%2)*w/2, float64(i/2)*h/2
				b.WriteString(box(x, y, x+w/2, y+h/2))
			}
		}
		return fill(b.String())
	}
	return nil, false
}
