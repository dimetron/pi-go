package provider

import (
	"context"
	"encoding/base64"
	"iter"
	"slices"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

const (
	// toolImageLabel introduces an image that arrived with a tool result and no
	// text of its own. The tool role cannot carry images on every wire (OpenAI
	// Chat Completions refuses them), so the image follows the tool results in a
	// user message, and this says where it came from.
	toolImageLabel = "[Image output of the tool call above]"

	// imageRejectedNote replaces an image the model refused, so the model knows
	// it saw nothing instead of guessing from the file name.
	imageRejectedNote = "[Image omitted: the model API rejected the request that carried it, so its contents are unknown]"
)

// genaiIsImage reports whether part is an inline image. read_image does not
// refuse other files, so the MIME type is checked rather than assumed.
func genaiIsImage(part *genai.Part) bool {
	return part != nil && part.InlineData != nil && len(part.InlineData.Data) > 0 &&
		strings.HasPrefix(part.InlineData.MIMEType, "image/")
}

// genaiImages returns the inline images among parts, in order.
func genaiImages(parts []*genai.Part) []*genai.Blob {
	var images []*genai.Blob
	for _, part := range parts {
		if genaiIsImage(part) {
			images = append(images, part.InlineData)
		}
	}
	return images
}

// imageMessageText is the text that accompanies images in one user message.
func imageMessageText(textParts []string) string {
	if len(textParts) == 0 {
		return toolImageLabel
	}
	return strings.Join(textParts, "\n")
}

// imageDataURL encodes an image as the data: URL the OpenAI wires take.
func imageDataURL(blob *genai.Blob) string {
	return "data:" + blob.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(blob.Data)
}

// generateWithImageFallback runs generate, and once more without the images
// when the model rejects them before producing any output.
//
// The image is re-injected on every agentic step, so without this a single
// read_image call on a text-only model would fail every later request in the
// session.
func generateWithImageFallback(
	ctx context.Context,
	req *model.LLMRequest,
	generate func(*model.LLMRequest) iter.Seq2[*model.LLMResponse, error],
) iter.Seq2[*model.LLMResponse, error] {
	stripped, hasImages := withoutImages(req)
	if !hasImages {
		return generate(req)
	}
	return func(yield func(*model.LLMResponse, error) bool) {
		emitted, rejected := false, false
		for resp, err := range generate(req) {
			if !emitted && ctx.Err() == nil && imageRejected(streamFailure(resp, err)) {
				rejected = true
				break
			}
			emitted = true
			if !yield(resp, err) {
				return
			}
		}
		if rejected {
			generate(stripped)(yield)
		}
	}
}

// imageRejections are the failures that may mean "no images here". They are
// matched as text because streaming failures reach this layer as text. The
// statuses carry the decision: openai-go keeps the provider's message out of its
// error string. 413 is here because an image can push a request over a gateway's
// size limit when the text alone fits. The last two are how a local Ollama words
// it, under a 500: no image support, and several images where one is allowed.
var imageRejections = []string{
	"400 bad request",
	"413 request entity too large",
	"415 unsupported media type",
	"422 unprocessable entity",
	"image input",
	"only supports one image",
}

// imageRejected reports whether err may be a provider refusing an image. A 400
// with some other cause fails again on the second request and is then reported
// as usual, so a false match costs one request.
func imageRejected(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return slices.ContainsFunc(imageRejections, func(s string) bool { return strings.Contains(msg, s) })
}

// withoutImages returns a copy of req with each inline image replaced by a text
// note, and whether there were any. req itself is not modified.
func withoutImages(req *model.LLMRequest) (*model.LLMRequest, bool) {
	found := false
	contents := make([]*genai.Content, len(req.Contents))
	for i, content := range req.Contents {
		contents[i] = content
		if content == nil || len(genaiImages(content.Parts)) == 0 {
			continue
		}
		found = true
		replaced := *content
		replaced.Parts = make([]*genai.Part, len(content.Parts))
		for j, part := range content.Parts {
			if genaiIsImage(part) {
				part = genai.NewPartFromText(imageRejectedNote)
			}
			replaced.Parts[j] = part
		}
		contents[i] = &replaced
	}
	if !found {
		return req, false
	}
	out := *req
	out.Contents = contents
	return &out, true
}
