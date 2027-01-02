package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

var testImage = []byte("\x89PNG\r\n\x1a\nfake pixels")

// readImageRequest is the request shape BuildReadImageCallback produces: the
// image sits on the Content that carries the read_image FunctionResponse.
func readImageRequest() *model.LLMRequest {
	return &model.LLMRequest{Contents: []*genai.Content{
		genai.NewContentFromText("what is in a.png?", genai.RoleUser),
		{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
			ID: "c1", Name: "read_image", Args: map[string]any{"file_path": "a.png"}}}}},
		{Role: "user", Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "read_image", Response: map[string]any{"path": "a.png"}}},
			genai.NewPartFromBytes(testImage, "image/png"),
		}},
	}}
}

// imageServer records request bodies. It answers with status reject to any body
// containing the image when reject is not 0, and a valid reply otherwise.
func imageServer(t *testing.T, reject int, reply string) (string, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if reject != 0 && strings.Contains(string(b), base64.StdEncoding.EncodeToString(testImage)) {
			w.WriteHeader(reject)
			_, _ = io.WriteString(w, `{"error":{"message":"this model does not support image input"}}`)
			return
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &bodies
}

const (
	chatReply      = `{"id":"x","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`
	responsesReply = `{"id":"r","object":"response","status":"completed","output":[{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`
	ollamaReply    = `{"model":"m","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`
)

func imageModels(t *testing.T) map[string]struct {
	reply string
	build func(url string) (model.LLM, error)
	// image locates the image in the last message of the decoded body.
	image func(body map[string]any) any
} {
	t.Helper()
	ctx := context.Background()
	last := func(body map[string]any, key string) map[string]any {
		list, _ := body[key].([]any)
		if len(list) == 0 {
			return nil
		}
		m, _ := list[len(list)-1].(map[string]any)
		return m
	}
	secondPart := func(m map[string]any) map[string]any {
		parts, _ := m["content"].([]any)
		if len(parts) != 2 {
			return nil
		}
		p, _ := parts[1].(map[string]any)
		return p
	}
	return map[string]struct {
		reply string
		build func(url string) (model.LLM, error)
		image func(body map[string]any) any
	}{
		"ollama": {ollamaReply,
			func(u string) (model.LLM, error) {
				return NewOllama(ctx, OllamaRouting{Model: "m", BaseURL: u}, "", nil)
			},
			func(b map[string]any) any {
				imgs, _ := last(b, "messages")["images"].([]any)
				if len(imgs) != 1 {
					return nil
				}
				return imgs[0]
			}},
		"agentgateway chat": {chatReply,
			func(u string) (model.LLM, error) {
				return NewAgentGateway(ctx, "ollama-cloud/deepseek-v4.1-flash:1214-cloud", "k", u, nil)
			},
			func(b map[string]any) any {
				img, _ := secondPart(last(b, "messages"))["image_url"].(map[string]any)
				return img["url"]
			}},
		"responses": {responsesReply,
			func(u string) (model.LLM, error) { return NewOpenAI(ctx, "gpt-5.6-luna", "k", u, nil) },
			func(b map[string]any) any { return secondPart(last(b, "input"))["image_url"] }},
	}
}

func generateText(t *testing.T, llm model.LLM, req *model.LLMRequest) string {
	t.Helper()
	var text strings.Builder
	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if failure := streamFailure(resp, err); failure != nil {
			t.Fatalf("GenerateContent: %v", failure)
		}
		for _, p := range resp.Content.Parts {
			text.WriteString(p.Text)
		}
	}
	return text.String()
}

// TestImagesReachTheWire checks the exact image bytes leave in the field each
// API reads images from, in a user message after the tool result.
func TestImagesReachTheWire(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(testImage)
	for name, tc := range imageModels(t) {
		t.Run(name, func(t *testing.T) {
			url, bodies := imageServer(t, 0, tc.reply)
			llm, err := tc.build(url)
			if err != nil {
				t.Fatal(err)
			}
			if got := generateText(t, llm, readImageRequest()); got != "ok" {
				t.Errorf("reply = %q, want ok", got)
			}
			if len(*bodies) != 1 {
				t.Fatalf("requests = %d, want 1", len(*bodies))
			}
			var body map[string]any
			if err := json.Unmarshal([]byte((*bodies)[0]), &body); err != nil {
				t.Fatal(err)
			}
			got, _ := tc.image(body).(string)
			if got != encoded && got != "data:image/png;base64,"+encoded {
				t.Errorf("image on the wire = %q\nbody: %s", got, (*bodies)[0])
			}
			if !strings.Contains((*bodies)[0], toolImageLabel) {
				t.Error("image message is not labeled")
			}
		})
	}
}

// TestImageRejectionRetriesWithoutImage pins that a text-only model costs one
// extra request instead of failing every later step of the session.
func TestImageRejectionRetriesWithoutImage(t *testing.T) {
	for name, tc := range imageModels(t) {
		for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				url, bodies := imageServer(t, status, tc.reply)
				llm, err := tc.build(url)
				if err != nil {
					t.Fatal(err)
				}
				req := readImageRequest()
				if got := generateText(t, llm, req); got != "ok" {
					t.Errorf("reply = %q, want ok", got)
				}
				if len(*bodies) != 2 {
					t.Fatalf("requests = %d, want 2", len(*bodies))
				}
				if !strings.Contains((*bodies)[1], imageRejectedNote) {
					t.Errorf("retry does not tell the model the image is missing: %s", (*bodies)[1])
				}
				if len(genaiImages(req.Contents[2].Parts)) != 1 {
					t.Error("the caller's request was modified")
				}
			})
		}
	}
}

// TestOllamaSingleImageLimitFallsBack covers parallel read_image calls on a
// model that takes one image: Ollama answers 500, which no status rule matches.
func TestOllamaSingleImageLimitFallsBack(t *testing.T) {
	var images []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n := strings.Count(string(b), base64.StdEncoding.EncodeToString(testImage))
		images = append(images, n)
		w.Header().Set("Content-Type", "application/json")
		if n > 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"this model only supports one image while more than one image requested"}`)
			return
		}
		_, _ = io.WriteString(w, ollamaReply)
	}))
	t.Cleanup(srv.Close)
	llm, err := NewOllama(context.Background(), OllamaRouting{Model: "m", BaseURL: srv.URL}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	req := readImageRequest()
	req.Contents[2].Parts = append(req.Contents[2].Parts, genai.NewPartFromBytes(testImage, "image/png"))
	if got := generateText(t, llm, req); got != "ok" {
		t.Errorf("reply = %q, want ok", got)
	}
	if !slices.Equal(images, []int{2, 0}) {
		t.Errorf("images per request = %v, want [2 0]", images)
	}
}

// TestUserTextTravelsWithImage covers an image next to the user's own text, and
// that a non-image blob is not sent as an image.
func TestUserTextTravelsWithImage(t *testing.T) {
	contents := []*genai.Content{{Role: "user", Parts: []*genai.Part{
		genai.NewPartFromText("describe"),
		genai.NewPartFromBytes(testImage, "image/png"),
		genai.NewPartFromBytes([]byte("plain"), "text/plain"),
	}}}
	msgs, _ := ollamaContentsToMessages(contents, nil)
	if len(msgs) != 1 || msgs[0].Content != "describe" || len(msgs[0].Images) != 1 {
		t.Errorf("messages = %+v, want one message with the text and one image", msgs)
	}
}

func TestImageFallbackLeavesOtherErrorsAlone(t *testing.T) {
	for msg, want := range map[string]bool{
		"POST \"http://x/v1\": OpenAI API error: 400 Bad Request":          true,
		"500 Internal Server Error: model is missing data for image input": true,
		"401 Unauthorized": false,
		"429 Too Many Requests: image quota exceeded": false,
	} {
		if got := imageRejected(streamFailure(&model.LLMResponse{ErrorCode: "STREAM_ERROR", ErrorMessage: msg}, nil)); got != want {
			t.Errorf("imageRejected(%q) = %v, want %v", msg, got, want)
		}
	}
}
