package ptysession

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"sync"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/gofont/gomonobold"
	"golang.org/x/image/font/gofont/gomonobolditalic"
	"golang.org/x/image/font/gofont/gomonoitalic"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// pngFontSize is in pixels (the face is built at 72 DPI); the cell size
// derives from it, so the image is always cols*cellW by rows*cellH.
const pngFontSize = 14

var (
	pngDefaultFg = color.RGBA{0xd4, 0xd4, 0xd4, 0xff}
	pngDefaultBg = color.RGBA{0x1e, 0x1e, 0x1e, 0xff}

	// The xterm default 16 colours.
	pngBasic = [16]color.RGBA{
		{0x00, 0x00, 0x00, 0xff}, {0xcd, 0x00, 0x00, 0xff}, {0x00, 0xcd, 0x00, 0xff}, {0xcd, 0xcd, 0x00, 0xff},
		{0x00, 0x00, 0xee, 0xff}, {0xcd, 0x00, 0xcd, 0xff}, {0x00, 0xcd, 0xcd, 0xff}, {0xe5, 0xe5, 0xe5, 0xff},
		{0x7f, 0x7f, 0x7f, 0xff}, {0xff, 0x00, 0x00, 0xff}, {0x00, 0xff, 0x00, 0xff}, {0xff, 0xff, 0x00, 0xff},
		{0x5c, 0x5c, 0xff, 0xff}, {0xff, 0x00, 0xff, 0xff}, {0x00, 0xff, 0xff, 0xff}, {0xff, 0xff, 0xff, 0xff},
	}
	pngCubeLevels = [6]uint8{0, 95, 135, 175, 215, 255}

	pngFonts struct {
		once                          sync.Once
		err                           error
		regular, bold, italic, boldIt *opentype.Font
		cellW, cellH, ascent          int
	}
)

// PNGCellSize is the pixel size of one terminal cell in a PNG capture.
func PNGCellSize() (w, h int, err error) {
	if err := loadPNGFonts(); err != nil {
		return 0, 0, err
	}
	return pngFonts.cellW, pngFonts.cellH, nil
}

func loadPNGFonts() error {
	pngFonts.once.Do(func() {
		var err error
		parse := func(ttf []byte) *opentype.Font {
			if err != nil {
				return nil
			}
			var f *opentype.Font
			f, err = opentype.Parse(ttf)
			return f
		}
		pngFonts.regular = parse(gomono.TTF)
		pngFonts.bold = parse(gomonobold.TTF)
		pngFonts.italic = parse(gomonoitalic.TTF)
		pngFonts.boldIt = parse(gomonobolditalic.TTF)
		if err != nil {
			pngFonts.err = err
			return
		}
		face, err := newPNGFace(pngFonts.regular)
		if err != nil {
			pngFonts.err = err
			return
		}
		defer face.Close()
		adv, _ := face.GlyphAdvance('M')
		m := face.Metrics()
		pngFonts.cellW = adv.Round()
		pngFonts.cellH = m.Height.Ceil()
		pngFonts.ascent = m.Ascent.Round()
	})
	return pngFonts.err
}

func newPNGFace(f *opentype.Font) (font.Face, error) {
	return opentype.NewFace(f, &opentype.FaceOptions{Size: pngFontSize, DPI: 72, Hinting: font.HintingFull})
}

type pngCell struct {
	content string
	width   int
	style   uv.Style
}

// A PNG capture is bounded by grid size, since a client can vote the grid
// to 65535 columns and the image is held in memory as RGBA: 500x200 cells is
// 4000x3400 pixels, 54 MB, and well beyond any real terminal.
const (
	PNGMaxCols = 500
	PNGMaxRows = 200
)

// PNGCapture is a rendered screen as a PNG image.
type PNGCapture struct {
	Data       []byte
	Cols, Rows int
}

// CapturePNG is CaptureScreen drawn as a PNG image, sized cols*cellW by
// rows*cellH (see PNGCellSize). Errors on a raw session.
func (s *Session) CapturePNG(settle, timeout time.Duration) (*PNGCapture, error) {
	if s.raw {
		return nil, errors.New("rendered capture unavailable on a raw session")
	}
	if err := loadPNGFonts(); err != nil {
		return nil, err
	}
	s.waitSettle(settle, timeout)
	budget := defaultSettleTimeout
	if timeout > 0 {
		budget = timeout
	}
	if !s.lockTimeout(budget) {
		return nil, errors.New("capture timed out")
	}
	w, h := s.term.Width(), s.term.Height()
	if w > PNGMaxCols || h > PNGMaxRows {
		s.mu.Unlock()
		return nil, fmt.Errorf("screen is %dx%d, too large for a PNG capture (at most %dx%d)", w, h, PNGMaxCols, PNGMaxRows)
	}
	cells := make([]pngCell, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := s.term.CellAt(x, y)
			if c == nil {
				continue
			}
			cells[y*w+x] = pngCell{content: c.Content, width: c.Width, style: c.Style}
			if c.Width > 1 {
				x += c.Width - 1
			}
		}
	}
	p := s.term.CursorPosition()
	cursorOn := s.cursorVisible
	s.mu.Unlock()

	data, err := renderPNG(cells, w, h, p.X, p.Y, cursorOn)
	if err != nil {
		return nil, err
	}
	return &PNGCapture{Data: data, Cols: w, Rows: h}, nil
}

func renderPNG(cells []pngCell, cols, rows, curX, curY int, cursorOn bool) ([]byte, error) {
	cw, ch, ascent := pngFonts.cellW, pngFonts.cellH, pngFonts.ascent
	img := image.NewRGBA(image.Rect(0, 0, cols*cw, rows*ch))
	draw.Draw(img, img.Bounds(), image.NewUniform(pngDefaultBg), image.Point{}, draw.Src)

	curX = pngCursorColumn(cells, cols, curX, curY)

	var faces [4]font.Face
	defer func() {
		for _, f := range faces {
			if f != nil {
				f.Close()
			}
		}
	}()
	face := func(bold, italic bool) (font.Face, error) {
		i := 0
		fonts := [4]*opentype.Font{pngFonts.regular, pngFonts.bold, pngFonts.italic, pngFonts.boldIt}
		if bold {
			i |= 1
		}
		if italic {
			i |= 2
		}
		if faces[i] == nil {
			f, err := newPNGFace(fonts[i])
			if err != nil {
				return nil, err
			}
			faces[i] = f
		}
		return faces[i], nil
	}

	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			c := cells[y*cols+x]
			span := c.width
			if span < 1 {
				span = 1
			}
			st := c.style
			reverse := st.Attrs&uv.AttrReverse != 0
			if cursorOn && x == curX && y == curY {
				reverse = !reverse
			}
			fg := pngResolve(st.Fg, pngDefaultFg)
			bg := pngResolve(st.Bg, pngDefaultBg)
			if reverse {
				fg, bg = bg, fg
			}
			if st.Attrs&uv.AttrFaint != 0 {
				fg = pngBlend(fg, bg)
			}
			px, py := x*cw, y*ch
			cell := image.Rect(px, py, px+span*cw, py+ch).Intersect(img.Bounds())
			if bg != pngDefaultBg {
				draw.Draw(img, cell, image.NewUniform(bg), image.Point{}, draw.Src)
			}
			if c.content != "" && c.content != " " && st.Attrs&uv.AttrConceal == 0 {
				f, err := face(st.Attrs&uv.AttrBold != 0, st.Attrs&uv.AttrItalic != 0)
				if err != nil {
					return nil, err
				}
				// Clipped to the cell, or the two of a wide character, so an
				// oversized glyph cannot paint over its neighbour.
				d := font.Drawer{Dst: img.SubImage(cell).(*image.RGBA), Src: image.NewUniform(fg), Face: f, Dot: fixed.P(px, py+ascent)}
				d.DrawString(c.content)
			}
			if st.Underline != ansi.UnderlineNone {
				ul := fg
				if st.UnderlineColor != nil {
					ul = pngResolve(st.UnderlineColor, fg)
				}
				pngLine(img, cell, ascent+2, ul)
			}
			if st.Attrs&uv.AttrStrikethrough != 0 {
				pngLine(img, cell, ascent*2/3, fg)
			}
			x += span - 1
		}
	}

	return encodePNG(img)
}

// encodePNG writes img as a paletted PNG when it holds at most 256 distinct
// colours, which is typical and far smaller than RGBA, and as RGBA otherwise.
func encodePNG(img *image.RGBA) ([]byte, error) {
	var out image.Image = img
	if pal := paletteOf(img); pal != nil {
		pi := image.NewPaletted(img.Bounds(), pal)
		index := make(map[color.RGBA]uint8, len(pal))
		for i, c := range pal {
			index[c.(color.RGBA)] = uint8(i)
		}
		var last color.RGBA
		var lastIdx uint8
		for i := 0; i < len(img.Pix); i += 4 {
			c := color.RGBA{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}
			if i == 0 || c != last {
				last, lastIdx = c, index[c]
			}
			pi.Pix[i/4] = lastIdx
		}
		out = pi
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// paletteOf lists the colours of img, or nil when there are more than 256.
func paletteOf(img *image.RGBA) color.Palette {
	var pal color.Palette
	seen := make(map[color.RGBA]struct{}, 256)
	var last color.RGBA
	for i := 0; i < len(img.Pix); i += 4 {
		c := color.RGBA{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}
		// Runs of one colour are the common case; skip the map for them.
		if i > 0 && c == last {
			continue
		}
		last = c
		if _, ok := seen[c]; ok {
			continue
		}
		if len(pal) == 256 {
			return nil
		}
		seen[c] = struct{}{}
		pal = append(pal, c)
	}
	return pal
}

// pngCursorColumn is the column of the cell the cursor is drawn on: the wide
// cell when it sits on that cell's right half, and the last column for the
// pending-wrap position one past the end of the row.
func pngCursorColumn(cells []pngCell, cols, curX, curY int) int {
	if curX >= cols {
		curX = cols - 1
	}
	if curY < 0 || curX < 0 || curY*cols >= len(cells) {
		return curX
	}
	for x := 0; x < cols; {
		span := cells[curY*cols+x].width
		if span < 1 {
			span = 1
		}
		if curX < x+span {
			return x
		}
		x += span
	}
	return curX
}

// pngLine draws a 1px horizontal line across cell, dy pixels below its top.
func pngLine(img *image.RGBA, cell image.Rectangle, dy int, c color.RGBA) {
	r := image.Rect(cell.Min.X, cell.Min.Y+dy, cell.Max.X, cell.Min.Y+dy+1).Intersect(cell)
	draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
}

// pngBlend is the faint (SGR 2) colour: fg halfway to bg.
func pngBlend(fg, bg color.RGBA) color.RGBA {
	return color.RGBA{uint8((int(fg.R) + int(bg.R)) / 2), uint8((int(fg.G) + int(bg.G)) / 2), uint8((int(fg.B) + int(bg.B)) / 2), 0xff}
}

func pngResolve(c color.Color, def color.RGBA) color.RGBA {
	switch v := c.(type) {
	case nil:
		return def
	case ansi.BasicColor:
		return pngBasic[v&15]
	case ansi.IndexedColor:
		switch {
		case v < 16:
			return pngBasic[v]
		case v < 232:
			i := int(v) - 16
			return color.RGBA{pngCubeLevels[i/36], pngCubeLevels[(i/6)%6], pngCubeLevels[i%6], 0xff}
		default:
			g := uint8(8 + 10*(int(v)-232))
			return color.RGBA{g, g, g, 0xff}
		}
	}
	r, g, b, _ := c.RGBA()
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 0xff}
}
