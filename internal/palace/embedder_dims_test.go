package palace

import (
	"errors"
	"testing"
)

// When the model's vector length cannot be found out, stored vectors are kept:
// an outage must not cause a full re-embedding.
func TestVectorIsKeptWhenTheLengthIsUnknown(t *testing.T) {
	e := failingEmbedder{err: errors.New("down")}
	dims := embedderDims(e)
	if dims != 0 {
		t.Fatalf("dims = %d, want 0 for a failing embedder", dims)
	}
	if !vectorIsCurrent(e, 768, dims) {
		t.Error("a stored vector was given up")
	}
	if vectorIsCurrent(e, 0, dims) {
		t.Error("a chunk without a vector counts as embedded")
	}
}
