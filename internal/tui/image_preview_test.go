package tui

import (
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/tools"
)

// quadrants is an image with a different color in each corner, so a flipped,
// cropped or channel-swapped thumbnail is detectable.
func quadrants(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i, c := range []color.RGBA{{200, 0, 0, 255}, {0, 200, 0, 255}, {0, 0, 200, 255}, {200, 200, 0, 255}} {
		x, y := i%2*w/2, i/2*h/2
		draw.Draw(img, image.Rect(x, y, x+w/2, y+h/2), image.NewUniform(c), image.Point{}, draw.Src)
	}
	return img
}

func writeTestImage(t *testing.T, path string, img image.Image, encode func(io.Writer, image.Image) error) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func readImageResult(t *testing.T, path string) string {
	t.Helper()
	b, err := json.Marshal(tools.ReadImageOutput{Path: path, MIMEType: "image/png", Width: 1280, Height: 800, Size: 42})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLoadImagePreview(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	dir := t.TempDir()
	writeTestImage(t, filepath.Join(dir, "shot.png"), quadrants(1280, 800), png.Encode)
	writeTestImage(t, filepath.Join(dir, "shot.jpg"), quadrants(1280, 800), func(w io.Writer, m image.Image) error {
		return jpeg.Encode(w, m, nil)
	})
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"shot.png", "shot.jpg", filepath.Join(dir, "shot.png")} {
		p := loadImagePreview("ollama", dir, readImageResult(t, path))
		if p == nil {
			t.Fatalf("%s: no preview", path)
		}
		if p.w != 48 || p.h != 30 {
			t.Errorf("%s: size = %dx%d, want 48x30", path, p.w, p.h)
		}
		tl, tr, bl, br := p.at(0, 0), p.at(p.w-1, 0), p.at(0, p.h-1), p.at(p.w-1, p.h-1)
		if tl.R < 150 || tr.G < 150 || bl.B < 150 || br.R < 150 || br.G < 150 {
			t.Errorf("%s: corners = %v %v %v %v", path, tl, tr, bl, br)
		}
	}

	for name, p := range map[string]*imagePreview{
		"provider not sent the image": loadImagePreview("anthropic", dir, readImageResult(t, "shot.png")),
		"missing file":                loadImagePreview("ollama", dir, readImageResult(t, "gone.png")),
		"not an image":                loadImagePreview("ollama", dir, readImageResult(t, "notes.txt")),
		"error result":                loadImagePreview("ollama", dir, `{"error":"boom"}`),
		"not JSON":                    loadImagePreview("ollama", dir, "boom"),
	} {
		if p != nil {
			t.Errorf("%s: got a preview", name)
		}
	}
}

func TestImagePreviewTransparencyAndSmallImages(t *testing.T) {
	p := newImagePreview(image.NewRGBA(image.Rect(5, 5, 8, 8))) // 3x3, transparent, offset origin
	if p.w != 3 || p.h != 3 {
		t.Errorf("size = %dx%d, want 3x3: small images are not enlarged", p.w, p.h)
	}
	if got := p.at(1, 1); got != (color.RGBA{255, 255, 255, 255}) {
		t.Errorf("transparent pixel = %v, want white", got)
	}
	if got := len(renderImagePreview(p, 80)); got != 2 {
		t.Errorf("rows = %d, want 2 for an odd height of 3", got)
	}
	if p := newImagePreview(image.NewRGBA(image.Rect(0, 0, 5000, 2))); p.w != previewMaxCols || p.h != 1 {
		t.Errorf("banner size = %dx%d, want %dx1", p.w, p.h, previewMaxCols)
	}
}

// TestImagePreviewInTranscript drives a read_image result event through the
// turn renderer and the result handler, then checks the card.
func TestImagePreviewInTranscript(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	dir := t.TempDir()
	writeTestImage(t, filepath.Join(dir, "shot.png"), quadrants(1280, 800), png.Encode)
	var response map[string]any
	if err := json.Unmarshal([]byte(readImageResult(t, "shot.png")), &response); err != nil {
		t.Fatal(err)
	}

	ch := make(chan agentMsg, 1)
	tr := &turnRender{ch: ch, provider: "ollama", workDir: dir}
	ev := &session.Event{}
	tr.part(ev, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "read_image", Response: response}})
	msg, ok := (<-ch).(agentToolResultMsg)
	if !ok || msg.preview == nil {
		t.Fatalf("result message = %+v, want one with a preview", msg)
	}

	m := &model{cfg: Config{}, agentCh: make(chan agentMsg, 1)}
	m.chatModel.Messages = []message{{role: "tool", tool: "read_image", toolID: "c1"}}
	m.handleAgentToolResult(msg)
	if m.chatModel.Messages[0].preview != msg.preview {
		t.Error("the result handler did not put the preview on its card")
	}

	for _, width := range []int{40, 60, 120, 200} {
		td := ToolDisplayModel{Width: width}
		card := message{role: "tool", tool: "read_image", toolIn: "shot.png", content: toolResultSummary(msg.content), preview: msg.preview}
		out := td.RenderToolMessage(card)
		rows := 0
		for line := range strings.Lines(out) {
			plain := ansi.Strip(strings.TrimSuffix(line, "\n"))
			if !strings.Contains(plain, "▀") {
				continue
			}
			rows++
			if !strings.HasPrefix(plain, "  │ ▀") {
				t.Errorf("width %d: preview row is not under the gutter: %q", width, plain)
			}
			if got := ansi.StringWidth(line); got > width {
				t.Errorf("width %d: preview row is %d columns", width, got)
			}
		}
		if rows == 0 || rows > previewMaxRows {
			t.Errorf("width %d: preview rows = %d, want 1..%d", width, rows, previewMaxRows)
		}
		td.CompactTools = true
		if strings.Contains(td.RenderToolMessage(card), "▀") {
			t.Errorf("width %d: compact card shows the preview", width)
		}
	}

	bare := message{role: "tool", tool: "read_image", content: "x"}
	with := bare
	with.preview = msg.preview
	key := func(m message) uint64 { return m.renderKey(80, false, false, false, 0, false, VerbositySmart) }
	if key(bare) == key(with) {
		t.Error("the render cache key ignores the preview")
	}
}
