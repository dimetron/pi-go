package tui

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"  // decoder for previews
	_ "image/jpeg" // decoder for previews
	_ "image/png"  // decoder for previews
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dimetron/pi-go/internal/extension"
)

const (
	readImageTool = "read_image"

	// A thumbnail cell is one column wide and two pixels tall (see
	// renderImagePreview), so 55 columns by 15 rows holds a 16:10 screenshot
	// without letterboxing. 15 rows is also what a text result may take.
	previewMaxCols = 55
	previewMaxRows = maxRegularToolLines

	// previewMaxPixels bounds the decode: a small file can declare a huge image.
	previewMaxPixels = 50_000_000
)

// imagePreview is an image scaled down to thumbnail size. It is immutable once
// built, because it crosses from the agent goroutine to the UI.
type imagePreview struct {
	w, h int
	pix  []color.RGBA // row-major, opaque
}

func (p *imagePreview) at(x, y int) color.RGBA { return p.pix[y*p.w+x] }

// loadImagePreview builds the thumbnail for a read_image result, or nil when
// there is nothing to show. It returns nil for a provider that is not sent the
// image, so a preview on screen means the picture went out with the request.
//
// It reads and decodes a file, so it must not run on the Update goroutine.
func loadImagePreview(provider, workDir, resultJSON string) *imagePreview {
	if !extension.ProviderForwardsInlineImages(provider) {
		return nil
	}
	if os.Getenv("NO_COLOR") != "" {
		return nil // without color a thumbnail is a solid block
	}
	var result struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(resultJSON), &result) != nil || result.Path == "" {
		return nil
	}
	path := result.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > previewMaxPixels/cfg.Height {
		return nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	img, _, err := image.Decode(f)
	if err != nil {
		return nil
	}
	return newImagePreview(img)
}

// newImagePreview scales img to fit the thumbnail bounds.
func newImagePreview(img image.Image) *imagePreview {
	b := img.Bounds()
	w, h := fitPreview(b.Dx(), b.Dy(), previewMaxCols)
	return scalePreview(w, h, b.Dx(), b.Dy(), func(x, y int) color.RGBA {
		return onWhite(img.At(b.Min.X+x, b.Min.Y+y))
	})
}

// fitPreview returns the largest size with w:h's proportions that fits in cols
// columns and previewMaxRows rows, never larger than the image itself.
func fitPreview(w, h, cols int) (int, int) {
	scale := min(1, float64(cols)/float64(w), float64(previewMaxRows*2)/float64(h))
	return max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))
}

// previewSamples caps the source pixels averaged per axis for one output pixel,
// which keeps the cost of a large screenshot flat.
const previewSamples = 8

// scalePreview averages a srcW x srcH source down to w x h. Averaging rather
// than picking single pixels is what keeps text and thin lines visible.
func scalePreview(w, h, srcW, srcH int, at func(x, y int) color.RGBA) *imagePreview {
	p := &imagePreview{w: w, h: h, pix: make([]color.RGBA, 0, w*h)}
	for y := range h {
		y0, y1 := y*srcH/h, max((y+1)*srcH/h, y*srcH/h+1)
		for x := range w {
			x0, x1 := x*srcW/w, max((x+1)*srcW/w, x*srcW/w+1)
			var r, g, b, n int
			for sy := y0; sy < y1; sy += max(1, (y1-y0)/previewSamples) {
				for sx := x0; sx < x1; sx += max(1, (x1-x0)/previewSamples) {
					c := at(sx, sy)
					r, g, b, n = r+int(c.R), g+int(c.G), b+int(c.B), n+1
				}
			}
			p.pix = append(p.pix, color.RGBA{R: uint8(r / n), G: uint8(g / n), B: uint8(b / n), A: 255})
		}
	}
	return p
}

// onWhite flattens transparency onto white, as image viewers and models do.
func onWhite(c color.Color) color.RGBA {
	r, g, b, a := c.RGBA() // alpha-premultiplied, 16 bit
	rest := 0xffff - a
	return color.RGBA{R: uint8((r + rest) >> 8), G: uint8((g + rest) >> 8), B: uint8((b + rest) >> 8), A: 255}
}

// renderImagePreview draws the thumbnail as text, at most cols columns wide. An
// upper half block shows two pixels per cell: the glyph takes the foreground
// color and the lower half the background. Plain text scrolls, clips and
// repaints with the transcript, which terminal image protocols do not.
func renderImagePreview(p *imagePreview, cols int) []string {
	if p == nil || cols < 1 {
		return nil
	}
	if p.w > cols {
		w, h := fitPreview(p.w, p.h, cols)
		p = scalePreview(w, h, p.w, p.h, p.at)
	}
	lines := make([]string, 0, (p.h+1)/2)
	for y := 0; y < p.h; y += 2 {
		var b strings.Builder
		for x := range p.w {
			top := p.at(x, y)
			fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%d", top.R, top.G, top.B)
			if y+1 < p.h {
				bottom := p.at(x, y+1)
				fmt.Fprintf(&b, ";48;2;%d;%d;%d", bottom.R, bottom.G, bottom.B)
			}
			b.WriteString("m▀")
		}
		b.WriteString("\x1b[m")
		lines = append(lines, b.String())
	}
	return lines
}
