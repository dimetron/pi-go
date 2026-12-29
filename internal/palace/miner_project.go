package palace

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MineProject walks a directory, chunks source files, and inserts them as
// drawers into the palace. It respects .gitignore and mempalace.yaml room
// definitions. The wing defaults to the directory basename if not set in cfg.
//
// This implementation uses batch embedding and single-pass collection
// for significantly faster mining.
func MineProject(ctx context.Context, palace *Palace, dir string, cfg *MineConfig) (*MineResult, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("mine: resolve dir: %w", err)
	}
	cfg = mineConfigFor(absDir, cfg)

	// Phase 1: collect the files worth mining.
	tasks, err := collectMineTasks(absDir, cfg)
	if err != nil {
		return nil, err
	}

	// Phase 2: flatten them into chunks.
	result := &MineResult{}
	allChunks := collectChunks(tasks, cfg, result)
	if len(allChunks) == 0 {
		return result, nil
	}

	// Phase 2b: drop chunks that have not changed since the last run.
	allChunks = dropUnchangedChunks(ctx, cfg, palace, cfg.Wing, allChunks, result)
	if len(allChunks) == 0 {
		return result, nil
	}

	// Phase 3: embed what is left.
	embeddings := embedChunks(palace, cfg, allChunks)

	// Phase 4 and 5: build the drawers and persist them.
	drawers := buildDrawers(allChunks, embeddings, result)
	insertDrawers(ctx, palace, cfg, drawers, result)

	return result, nil
}

// mineConfigFor resolves the effective mine config: the caller's, else
// mempalace.yaml, else defaults — with the wing defaulting to the directory
// basename.
func mineConfigFor(absDir string, cfg *MineConfig) *MineConfig {
	if cfg == nil {
		loaded, err := readMempalaceYAML(absDir)
		if err != nil {
			cfg = &MineConfig{Wing: filepath.Base(absDir)}
		} else {
			cfg = loaded
		}
	}
	if cfg.Wing == "" {
		cfg.Wing = filepath.Base(absDir)
	}
	return cfg
}

// fileTask is one source file that survived filtering, already chunked.
type fileTask struct {
	relPath string
	room    string
	chunks  []string
}

// chunkJob is a single chunk of a file, addressed by its position in the wing.
type chunkJob struct {
	wing     string
	room     string
	relPath  string
	chunkIdx int
	content  string
}

// collectMineTasks walks absDir and returns the chunked files worth mining,
// skipping ignored trees, unsupported extensions, binaries and oversized files.
func collectMineTasks(absDir string, cfg *MineConfig) ([]fileTask, error) {
	// Try git first for accurate .gitignore handling (nested files, ** globs,
	// negation, parent .gitignore). Fall back to manual parsing if not a repo.
	ignoredSet := gitIgnoredSet(absDir)
	var gitignorePatterns []string
	if ignoredSet == nil {
		gitignorePatterns = loadGitignore(absDir)
	}

	var tasks []fileTask
	err := filepath.WalkDir(absDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // continue walking
		}
		if d.IsDir() {
			return skipMinedDir(absDir, path, d, ignoredSet)
		}

		relPath, err := filepath.Rel(absDir, path)
		if err != nil {
			return nil
		}
		if !isMineableFile(path, relPath, d, ignoredSet, gitignorePatterns) {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			slog.Warn("mine: read file", "path", relPath, "error", err)
			return nil
		}
		content := string(data)
		if strings.TrimSpace(content) == "" {
			return nil
		}

		chunks := chunkText(content, defaultChunkSize, defaultChunkOverlap)
		if len(chunks) == 0 {
			return nil
		}
		tasks = append(tasks, fileTask{
			relPath: relPath,
			room:    detectRoom(relPath, cfg.Rooms),
			chunks:  chunks,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("mine: walk: %w", err)
	}
	return tasks, nil
}

// skipMinedDir prunes dot-directories, known build directories, and trees git
// reports as fully ignored. Pruning beats filtering file by file: git reports a
// fully-ignored directory as one entry, and descending into it means embedding
// everything inside.
func skipMinedDir(absDir, path string, d os.DirEntry, ignoredSet map[string]bool) error {
	name := d.Name()
	if name[0] == '.' && name != "." || skipDirNames[name] {
		return filepath.SkipDir
	}
	if rel, err := filepath.Rel(absDir, path); err == nil && rel != "." {
		if isGitIgnoredSet(rel, ignoredSet) {
			return filepath.SkipDir
		}
	}
	return nil
}

// isMineableFile reports whether a file should be chunked and embedded.
func isMineableFile(path, relPath string, d os.DirEntry, ignoredSet map[string]bool, gitignorePatterns []string) bool {
	// An empty ext means the file has no "." suffix at all (LICENSE, Makefile,
	// a stray binary) — never mine those.
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" || !supportedExtensions[ext] {
		return false
	}

	// A permitted extension is not proof of text: minified blobs and embedded
	// payloads turn up under .json/.txt, and embedding them costs exactly as
	// much as real source while producing a meaningless vector.
	if isBinaryFile(path) {
		return false
	}
	if isGitIgnoredSet(relPath, ignoredSet) || (ignoredSet == nil && isGitignored(relPath, gitignorePatterns)) {
		return false
	}

	// Skip large files (> 512KB).
	info, err := d.Info()
	if err != nil || info.Size() > 512*1024 {
		return false
	}
	return true
}

// collectChunks flattens the per-file chunks into one addressable list,
// reporting scan progress as it goes.
func collectChunks(tasks []fileTask, cfg *MineConfig, result *MineResult) []chunkJob {
	var allChunks []chunkJob
	for i, task := range tasks {
		for j, chunk := range task.chunks {
			allChunks = append(allChunks, chunkJob{
				wing:     cfg.Wing,
				room:     task.room,
				relPath:  task.relPath,
				chunkIdx: j,
				content:  chunk,
			})
		}
		result.Processed += len(task.chunks)
		if cfg.Progress == nil {
			continue
		}
		// Report progress: file scanning phase (0-30% of total progress).
		cfg.Progress(task.relPath, len(task.chunks), 0, 0)
		// Also report intermediate progress for large file lists.
		if i > 0 && i%50 == 0 {
			cfg.Progress("", 0, 0, 0) // empty = progress update only
		}
	}
	return allChunks
}

// dropUnchangedChunks removes chunks whose stored content hash still matches.
//
// This must happen *before* embedding: embedding is ~80% of a mining run's CPU,
// so re-embedding a chunk only to discover it is identical is the single most
// expensive thing the miner can do. A drawer's ID is derived from (source_file,
// chunk_index) and says nothing about content, so the stored content hash is the
// only way to tell.
//
// A store lookup failure is not fatal — fall back to embedding everything,
// which is merely the old behavior.
func dropUnchangedChunks(ctx context.Context, cfg *MineConfig, palace *Palace, wing string, allChunks []chunkJob, result *MineResult) []chunkJob {
	// DrawerHashes reads every stored hash for the wing in one query. On a large
	// palace that is seconds to minutes with nothing on screen, so announce it
	// rather than letting the run look hung.
	if cfg.Phase != nil {
		cfg.Phase("dedupe", "loading stored content hashes", 0, 0)
	}
	existing, err := palace.store.DrawerHashes(ctx, wing)
	if err != nil {
		slog.Warn("mine: could not load content hashes; re-embedding everything", "error", err)
		return allChunks
	}
	if len(existing) == 0 {
		return allChunks
	}

	dims := embedderDims(palace.embedder)
	kept := allChunks[:0]
	for _, c := range allChunks {
		id := GenerateDrawerID(c.wing, c.room, c.relPath, c.chunkIdx, c.content)
		if prev := existing[id]; prev.Hash == HashContent(c.content) && vectorIsCurrent(palace.embedder, prev.Dims, dims) {
			result.Skipped++
			continue
		}
		kept = append(kept, c)
	}
	if skipped := len(allChunks) - len(kept); skipped > 0 {
		slog.Info("mine: skipping unchanged chunks", "skipped", skipped, "to_embed", len(kept))
	}
	return kept
}

// embedderDims returns the vector length e produces, or 0 when it is unknown.
func embedderDims(e Embedder) int {
	if e == nil {
		return 0
	}
	vecs, err := e.Embed([]string{"dimensions"})
	if err != nil || len(vecs) == 0 {
		return 0
	}
	return len(vecs[0])
}

// vectorIsCurrent reports whether a stored vector of length stored can be kept.
// Without an embedder there is nothing better to replace it with. With one, a
// chunk mined without a vector, or with a model of another vector length, is
// embedded again: neither can be compared with a query.
func vectorIsCurrent(e Embedder, stored, want int) bool {
	if e == nil {
		return true
	}
	return stored > 0 && (want == 0 || stored == want)
}

// embedChunks embeds every chunk in batches and returns the
// vectors indexed in lockstep with allChunks. It returns nil when the palace
// has no embedder.
//
// The result is indexed rather than appended: building it with append() and
// only on success meant a single failed batch shifted every later chunk onto
// someone else's vector — silently, since the caller just reads embeddings[i].
// Writing results at their own index cannot drift, so a failed batch leaves
// nils and those chunks are stored without an embedding rather than a wrong one.
func embedChunks(palace *Palace, cfg *MineConfig, allChunks []chunkJob) [][]float32 {
	if palace.embedder == nil {
		return nil
	}

	texts := make([]string, len(allChunks))
	for i, c := range allChunks {
		texts[i] = c.content
	}
	embeddings := make([][]float32, len(texts))

	name := embedderName(palace.embedder)
	slog.Info("mine: embedding chunks",
		"count", len(texts), "batch", ollamaEmbedBatchSize, "backend", name)

	// Claim the line before the first batch lands. Otherwise the previous
	// stage's status sits on screen through model load and the first request —
	// the slowest, most "is it stuck"-looking part of the whole run.
	if cfg.Phase != nil {
		cfg.Phase("embed", fmt.Sprintf("embedding %d chunks via %s", len(texts), name), 0, 0)
	}

	// One batch at a time: ollamaEmbedder serializes requests anyway, and the
	// daemon parallelizes within a batch.
	done := 0
	for start := 0; start < len(texts); start += ollamaEmbedBatchSize {
		end := min(start+ollamaEmbedBatchSize, len(texts))
		out, err := palace.embedder.Embed(texts[start:end])
		if err != nil {
			slog.Warn("mine: embedding batch failed", "error", err)
			// Leave nils: better no vector than a misaligned one.
			continue
		}
		copy(embeddings[start:end], out)

		// Only Phase reports here: Progress also redraws the line, and would
		// overwrite this one.
		done += end - start
		if cfg.Phase != nil {
			cfg.Phase("embed", allChunks[start].relPath, done, len(texts))
		}
	}

	if cfg.Phase != nil {
		cfg.Phase("embed", "", len(texts), len(texts))
	}
	return embeddings
}

// buildDrawers turns chunks and their vectors into drawers, dropping any
// duplicate ID produced within the same run.
func buildDrawers(allChunks []chunkJob, embeddings [][]float32, result *MineResult) []*Drawer {
	now := time.Now().UTC()
	drawers := make([]*Drawer, 0, len(allChunks))
	seenIDs := make(map[string]bool)

	for i, chunk := range allChunks {
		var embedding []float32
		if i < len(embeddings) {
			embedding = embeddings[i]
		}

		id := GenerateDrawerID(chunk.wing, chunk.room, chunk.relPath, chunk.chunkIdx, chunk.content)
		if seenIDs[id] {
			result.Skipped++
			continue
		}
		seenIDs[id] = true

		drawers = append(drawers, &Drawer{
			ID:         id,
			Wing:       chunk.wing,
			Room:       chunk.room,
			Content:    chunk.content,
			SourceFile: chunk.relPath,
			ChunkIndex: chunk.chunkIdx,
			AddedBy:    "miner:project",
			Importance: 3,
			Embedding:  embedding,
			CreatedAt:  now,
			// Recorded so the next run can recognize this chunk as unchanged and
			// skip re-embedding it.
			ContentHash: HashContent(chunk.content),
		})
	}
	return drawers
}

// insertDrawers persists the drawers in one transaction, falling back to
// individual inserts so one bad row cannot lose the whole batch.
func insertDrawers(ctx context.Context, palace *Palace, cfg *MineConfig, drawers []*Drawer, result *MineResult) {
	if len(drawers) == 0 {
		return
	}

	// One transaction for every drawer: no incremental progress is available
	// from inside it, so name the step and let the caller's heartbeat show the
	// process is still alive.
	if cfg.Phase != nil {
		cfg.Phase("insert", fmt.Sprintf("writing %d drawers in one transaction", len(drawers)), 0, 0)
	}
	inserted, err := palace.store.BatchInsertDrawers(ctx, drawers)
	if err == nil {
		result.Added = inserted
		if cfg.Progress != nil {
			cfg.Progress("", 100, 0, 0)
		}
		return
	}

	slog.Warn("mine: batch insert failed, falling back to individual inserts", "error", err)
	for i, drawer := range drawers {
		if insErr := palace.store.InsertDrawer(ctx, drawer); insErr != nil {
			result.Errors++
		} else {
			result.Added++
		}
		// Report insert progress (70-100% of total).
		if cfg.Progress != nil {
			cfg.Progress("", 70+(100-70)*i/len(drawers), 0, 0)
		}
	}
}

// embedderName identifies the backend for logs.
func embedderName(e Embedder) string {
	if o, ok := e.(*ollamaEmbedder); ok {
		return "ollama/" + o.model
	}
	return "custom"
}
