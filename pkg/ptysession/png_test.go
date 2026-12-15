package ptysession

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func capturePNGOf(t *testing.T, script string, cols, rows int) image.Image {
	t.Helper()
	s, err := Start(Config{Command: "sh", Args: []string{"-c", script + "; sleep 5"}, Cols: cols, Rows: rows})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	c, err := s.CapturePNG(200*time.Millisecond, 3*time.Second)
	if err != nil {
		t.Fatalf("CapturePNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(c.Data))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return img
}

func rgbaAt(img image.Image, x, y int) color.RGBA {
	return color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
}

func TestCapturePNGColours(t *testing.T) {
	cw, ch, err := PNGCellSize()
	if err != nil {
		t.Fatal(err)
	}
	img := capturePNGOf(t, `printf '\033[41mX\033[0m  \033[7mR\033[0m\033[48;2;1;2;3m \033[0m\r\n\033[48;5;21m \033[0m'`, 40, 5)
	if got, want := img.Bounds(), image.Rect(0, 0, 40*cw, 5*ch); got != want {
		t.Fatalf("bounds = %v, want %v", got, want)
	}
	// Sample the top-left pixel of a cell: no glyph ink reaches the corner.
	cell := func(x, y int) color.RGBA { return rgbaAt(img, x*cw, y*ch) }
	if got, want := cell(0, 0), (color.RGBA{0xcd, 0, 0, 0xff}); got != want {
		t.Errorf("SGR 41 cell = %v, want %v", got, want)
	}
	if got := cell(1, 0); got != pngDefaultBg {
		t.Errorf("default cell = %v, want %v", got, pngDefaultBg)
	}
	if got := cell(3, 0); got != pngDefaultFg {
		t.Errorf("reverse video cell = %v, want %v", got, pngDefaultFg)
	}
	if got, want := cell(4, 0), (color.RGBA{1, 2, 3, 0xff}); got != want {
		t.Errorf("truecolor cell = %v, want %v", got, want)
	}
	if got, want := cell(0, 1), (color.RGBA{0, 0, 0xff, 0xff}); got != want {
		t.Errorf("256-colour cell = %v, want %v", got, want)
	}
	// The glyph draws ink: some pixel of the red cell differs from its bg.
	ink := false
	for y := 0; y < ch && !ink; y++ {
		for x := 0; x < cw; x++ {
			if rgbaAt(img, x, y) != cell(0, 0) {
				ink = true
				break
			}
		}
	}
	if !ink {
		t.Error("glyph X left no ink in its cell")
	}
}

func TestCapturePNGCursor(t *testing.T) {
	cw, ch, err := PNGCellSize()
	if err != nil {
		t.Fatal(err)
	}
	img := capturePNGOf(t, `printf 'ab'`, 10, 3)
	if got := rgbaAt(img, 2*cw, 0); got != pngDefaultFg {
		t.Errorf("cursor cell = %v, want inverted %v", got, pngDefaultFg)
	}
	if got := rgbaAt(img, 5*cw, ch); got != pngDefaultBg {
		t.Errorf("other cell = %v, want %v", got, pngDefaultBg)
	}
}

func TestCapturePNGRawSessionErrors(t *testing.T) {
	s, err := Start(Config{Command: "cat", Raw: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CapturePNG(0, time.Second); err == nil {
		t.Fatal("CapturePNG on a raw session succeeded, want error")
	}
}

func TestPNGCellSizeIsPinned(t *testing.T) {
	cw, ch, err := PNGCellSize()
	if err != nil {
		t.Fatal(err)
	}
	if cw != 8 || ch != 17 {
		t.Fatalf("cell = %dx%d, want 8x17 (PROTOCOL.md constants)", cw, ch)
	}
	img := capturePNGOf(t, `true`, 80, 24)
	if b := img.Bounds(); b.Dx() != 640 || b.Dy() != 408 {
		t.Fatalf("80x24 image = %dx%d, want 640x408", b.Dx(), b.Dy())
	}
}

func TestCapturePNGSizeCap(t *testing.T) {
	for _, c := range []struct{ cols, rows int }{{PNGMaxCols + 1, 24}, {80, PNGMaxRows + 1}} {
		s, err := Start(Config{Command: "cat", Cols: c.cols, Rows: c.rows})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.CapturePNG(0, time.Second)
		s.Close()
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("%dx%d: CapturePNG err = %v, want too large", c.cols, c.rows, err)
		}
	}
	s, err := Start(Config{Command: "cat", Cols: PNGMaxCols, Rows: PNGMaxRows})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CapturePNG(0, 5*time.Second); err != nil {
		t.Errorf("%dx%d at the cap: %v", PNGMaxCols, PNGMaxRows, err)
	}
}

func TestPNGCursorColumn(t *testing.T) {
	cells := make([]pngCell, 6)
	cells[1] = pngCell{content: "世", width: 2}
	for _, c := range []struct{ in, want int }{{0, 0}, {1, 1}, {2, 1}, {3, 3}, {6, 5}, {7, 5}} {
		if got := pngCursorColumn(cells, 6, c.in, 0); got != c.want {
			t.Errorf("cursor at %d draws on column %d, want %d", c.in, got, c.want)
		}
	}
}

// colourfulScript prints a screen of cols*rows cells, each with a random
// background and foreground out of the 256-colour palette and a random letter.
func colourfulScript(t *testing.T, cols, rows int, text bool) string {
	t.Helper()
	rng := rand.New(rand.NewSource(1))
	var b strings.Builder
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			ch := byte(' ')
			if text {
				ch = byte('a' + rng.Intn(26))
			}
			fmt.Fprintf(&b, "\x1b[48;5;%d;38;5;%dm%c", rng.Intn(256), rng.Intn(256), ch)
		}
		if y < rows-1 {
			b.WriteString("\x1b[0m\r\n")
		}
	}
	path := filepath.Join(t.TempDir(), "screen")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return "cat " + path
}

func capturePNGBytes(t *testing.T, script string, cols, rows int) []byte {
	t.Helper()
	s, err := Start(Config{Command: "sh", Args: []string{"-c", script + "; sleep 5"}, Cols: cols, Rows: rows})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	c, err := s.CapturePNG(500*time.Millisecond, 10*time.Second)
	if err != nil {
		t.Fatalf("CapturePNG: %v", err)
	}
	return c.Data
}

// A screen of at most 256 colours is written paletted, which is a fraction of
// the RGBA size; one with more falls back to RGBA.
func TestPNGPalettedWhenAtMost256Colours(t *testing.T) {
	// Background-only cells: no glyph antialiasing, so 256 colours exactly.
	few := capturePNGBytes(t, colourfulScript(t, 100, 30, false), 100, 30)
	img, err := png.Decode(bytes.NewReader(few))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := img.(*image.Paletted); !ok {
		t.Fatalf("a screen of at most 256 colours decoded as %T, want *image.Paletted", img)
	}

	// Glyphs blend into the backgrounds: far more than 256 colours.
	many := capturePNGBytes(t, colourfulScript(t, 100, 30, true), 100, 30)
	img, err = png.Decode(bytes.NewReader(many))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := img.(*image.Paletted); ok {
		t.Fatal("a screen of more than 256 colours was written paletted")
	}
	if rgba := rgbaAt(img, 0, 0); rgba.A != 0xff {
		t.Fatalf("pixel = %v", rgba)
	}
	t.Logf("paletted %d bytes, rgba %d bytes", len(few), len(many))
}

func TestPNGColoursSurviveThePalette(t *testing.T) {
	cw, ch, _ := PNGCellSize()
	img := capturePNGOf(t, `printf '\033[41mX\033[0m \033[48;5;21m \033[0m'`, 10, 2)
	if _, ok := img.(*image.Paletted); !ok {
		t.Fatalf("decoded as %T, want *image.Paletted", img)
	}
	if got, want := rgbaAt(img, 0, 0), (color.RGBA{0xcd, 0, 0, 0xff}); got != want {
		t.Errorf("red cell = %v, want %v", got, want)
	}
	if got, want := rgbaAt(img, 2*cw, 0), (color.RGBA{0, 0, 0xff, 0xff}); got != want {
		t.Errorf("blue cell = %v, want %v", got, want)
	}
	if got := rgbaAt(img, 5*cw, ch); got != pngDefaultBg {
		t.Errorf("default cell = %v", got)
	}
}
