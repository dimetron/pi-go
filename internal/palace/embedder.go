package palace

import (
	"math"
	"sort"
)

// Embedder produces embedding vectors for text.
//
// ollamaEmbedder is the only implementation outside tests. A palace without an
// embedder searches by keyword alone (FTS5, ranked by BM25). Vectors from
// different models live in different spaces, so changing the model means
// re-indexing.
type Embedder interface {
	// Embed returns one vector per input text, in order.
	Embed(texts []string) ([][]float32, error)
	// Close releases any resources held by the embedder.
	Close()
}

// CosineSimilarity computes the cosine similarity between two vectors.
// Returns 0 if either vector has zero magnitude.
func CosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		ai, bi := float64(a[i]), float64(b[i])
		dot += ai * bi
		normA += ai * ai
		normB += bi * bi
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return float32(dot / denom)
}

// FindDuplicates returns candidates whose cosine similarity to embedding exceeds threshold.
func FindDuplicates(embedding []float32, candidates []EmbeddingRow, threshold float32) []DuplicateResult {
	var results []DuplicateResult
	for _, c := range candidates {
		sim := CosineSimilarity(embedding, c.Embedding)
		if sim >= threshold {
			results = append(results, DuplicateResult{
				ExistingID: c.DrawerID,
				Similarity: sim,
			})
		}
	}
	return results
}

// RankBySimilarity sorts candidates by cosine similarity to query descending and
// returns the top limit. Vectors of another length come from another model and
// cannot be compared, so they are left out rather than ranked at 0, where they
// would crowd out keyword matches.
func RankBySimilarity(query []float32, candidates []EmbeddingRow, limit int) []ScoredResult {
	scored := make([]ScoredResult, 0, len(candidates))
	for _, c := range candidates {
		if len(c.Embedding) != len(query) {
			continue
		}
		scored = append(scored, ScoredResult{
			DrawerID:   c.DrawerID,
			Similarity: CosineSimilarity(query, c.Embedding),
		})
	}
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].Similarity > scored[j].Similarity
	})
	if limit > 0 && limit < len(scored) {
		scored = scored[:limit]
	}
	return scored
}
