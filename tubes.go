package main

import (
	"image"
	"math/rand/v2"

	"github.com/gdamore/tcell/v2"
	ui "github.com/metaspartan/gotui"
)

// The colors of the tubes screensaver, as slots of tubesPalette.
const (
	tubeBackground = iota // between the tubes
	tubeCore              // the white-hot middle, and glare
	tubeRed
	tubeBlue
	tubeTeal
	tubeAmber
	tubeEmber // the glow fading out below the core
)

// tubesPalette has only slots 0-7 to draw with, like matrixPalette, and
// repeats them as 8-15. Slot 7 is unused.
var tubesPalette = [16]uint32{
	0x000000, 0xfff6f0, 0xe0203c, 0x1c90f8, 0x10a890, 0xf0b840, 0x803028, 0x000000,
	0x000000, 0xfff6f0, 0xe0203c, 0x1c90f8, 0x10a890, 0xf0b840, 0x803028, 0x000000,
}

// The layout: widths in columns, heights in pixels of half a row, which is
// about square in an 8 x 16 font.
const (
	tubeWidth  = 2
	tubePitch  = tubeWidth + 1 // with the gap to the next tube
	bankTubes  = 6
	bankWidth  = bankTubes*tubePitch - 1
	bankPitch  = bankWidth + 3
	tubeHeight = 9
	shelfPitch = tubeHeight + 2

	// tubeChange is the chance, one in this many per frame, that an end of a
	// tube changes, and tubeGlare how many frames it glares white while it does.
	tubeChange = 14
	tubeGlare  = 2
)

// lightTubes is a screensaver: shelves of glowing glass tubes, both ends of
// each changing color on their own.
type lightTubes struct {
	ui.Block
	th     *theme
	colors [tubeEmber + 1]ui.Color
	rng    *rand.Rand
	size   image.Point
	tubes  [][]tube // [shelf][tube], across all banks of the shelf
}

type tube struct{ top, bottom tubeEnd }

type tubeEnd struct {
	color int  // a slot of tubesPalette
	lit   bool // the tip shines white
	glare int  // frames left of the glare of a change
}

func newLightTubes(console bool) *lightTubes {
	// #nosec G404 -- the animation needs no cryptographic randomness
	l := &lightTubes{Block: *ui.NewBlock(), th: &theme{palette: &tubesPalette}, rng: rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))}
	l.Border = false
	for slot := range l.colors {
		l.colors[slot] = tcell.PaletteColor(slot)
		if !console {
			l.colors[slot] = l.th.rgb(l.colors[slot])
		}
	}
	return l
}

func (l *lightTubes) consoleTheme() *theme { return l.th }

// fit fills the rect with tubes, starting afresh when the size changes. Banks
// and shelves that only partly fit are cut off at the edges.
func (l *lightTubes) fit() {
	size := l.GetRect().Size()
	if size == l.size {
		return
	}
	l.size = size
	l.tubes = make([][]tube, 2*size.Y/shelfPitch+2)
	for s := range l.tubes {
		l.tubes[s] = make([]tube, (size.X/bankPitch+2)*bankTubes)
		for t := range l.tubes[s] {
			l.tubes[s][t] = tube{top: l.end(), bottom: l.end()}
		}
	}
}

func (l *lightTubes) end() tubeEnd {
	return tubeEnd{color: tubeRed + l.rng.IntN(tubeAmber-tubeRed+1), lit: l.rng.IntN(3) == 0}
}

// step advances the animation by one frame.
func (l *lightTubes) step() {
	l.fit()
	for _, shelf := range l.tubes {
		for t := range shelf {
			for _, e := range []*tubeEnd{&shelf[t].top, &shelf[t].bottom} {
				if e.glare > 0 {
					e.glare--
				} else if l.rng.IntN(tubeChange) == 0 {
					*e = l.end()
					e.glare = tubeGlare
				}
			}
		}
	}
}

// slot returns the color at column x and pixel y of the wall of tubes.
func (l *lightTubes) slot(x, y int) int {
	bank, x := x/bankPitch, x%bankPitch
	shelf, y := y/shelfPitch, y%shelfPitch
	if x >= bankWidth || y >= tubeHeight || x%tubePitch >= tubeWidth {
		return tubeBackground
	}
	return l.tubes[shelf][bank*bankTubes+x/tubePitch].slot(y)
}

// slot returns the tube's color at pixel y from its top.
func (t tube) slot(y int) int {
	switch {
	case y == 3 || y == 4:
		return tubeCore
	case y < 3:
		if t.top.glare > 0 || y == 0 && t.top.lit {
			return tubeCore
		}
		return t.top.color
	case y == 5:
		return tubeEmber
	case y == tubeHeight-1 && t.bottom.lit:
		return tubeCore
	case y == tubeHeight-1:
		return tubeBackground
	default:
		// Only the tip glares here, so the core stays the brightest part.
		if t.bottom.glare > 0 && y == tubeHeight-2 {
			return tubeCore
		}
		return t.bottom.color
	}
}

// tubesOffset is where the wall of tubes starts to show, so that whole tubes
// are centered in size: size less the gap after the last one, split evenly.
func tubesOffset(size, length, pitch int) int {
	whole := max(1, (size+pitch-length)/pitch)
	margin := (size - (whole*pitch - (pitch - length))) / 2
	return ((-margin)%pitch + pitch) % pitch
}

func (l *lightTubes) Draw(buf *ui.Buffer) {
	l.fit()
	r := l.GetRect()
	left := tubesOffset(r.Dx(), bankWidth, bankPitch)
	top := tubesOffset(2*r.Dy(), tubeHeight, shelfPitch)
	for y := range r.Dy() {
		for x := range r.Dx() {
			// Two pixels per cell: the upper as background, the lower as a half block.
			upper, lower := l.slot(left+x, top+2*y), l.slot(left+x, top+2*y+1)
			glyph := '▄'
			if upper == lower {
				glyph = ' '
			}
			buf.SetCell(ui.NewCell(glyph, ui.NewStyle(l.colors[lower], l.colors[upper])), image.Pt(r.Min.X+x, r.Min.Y+y))
		}
	}
}
