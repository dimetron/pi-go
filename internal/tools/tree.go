package tools

import (
	"fmt"
	"io/fs"
	gopath "path"
	"path/filepath"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
)

const (
	defaultTreeDepth  = 3
	maxTreeDepth      = 10
	maxTreeEntries    = 500
	treeConnector     = "├── "
	treeLastConnector = "└── "
	treeIndent        = "│   "
	treeLastIndent    = "    "
)

// skip hidden dirs and common non-code dirs
var skipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "__pycache__": true,
	".git": true, ".hg": true, ".svn": true, ".idea": true, ".vscode": true,
	"dist": true, "build": true, ".next": true, ".cache": true,
}

// TreeInput defines the parameters for the tree tool.
type TreeInput struct {
	// Directory path to show. Defaults to current directory.
	Path string `json:"path,omitempty"`
	// Maximum depth to recurse. Default 3, max 10.
	Depth int `json:"depth,omitempty"`
}

// TreeOutput contains the tree listing.
type TreeOutput struct {
	Tree  string `json:"tree"`
	Dirs  int    `json:"dirs"`
	Files int    `json:"files"`
	// FullOutputPath holds the whole listing when Tree was cut short.
	FullOutputPath string `json:"full_output_path,omitempty"`
}

func newTreeTool(sb *Sandbox) (tool.Tool, error) {
	return newTool("tree", "Show directory tree structure. Parameters: 'path' (directory to list, default '.') and 'depth' (max recursion depth, default 3, max 10). Returns an indented tree view of files and directories. Skips hidden and common non-code directories.", func(ctx agent.Context, input TreeInput) (TreeOutput, error) {
		out, full, err := treeRender(sb, input)
		if err == nil && len(out.Tree) < len(full) {
			out.FullOutputPath = Spill(ctx, full)
		}
		return out, err
	})
}

func treeHandler(sb *Sandbox, input TreeInput) (TreeOutput, error) {
	out, _, err := treeRender(sb, input)
	return out, err
}

// treeRender returns the output along with the untruncated listing, so the tool
// can spill what truncateOutput cut.
func treeRender(sb *Sandbox, input TreeInput) (TreeOutput, string, error) {
	root := input.Path
	if root == "" {
		root = "."
	}

	depth := input.Depth
	if depth <= 0 {
		depth = defaultTreeDepth
	}
	if depth > maxTreeDepth {
		depth = maxTreeDepth
	}

	rel, err := sb.Resolve(root)
	if err != nil {
		return TreeOutput{}, "", err
	}

	fsys := sb.FS()
	var b strings.Builder
	b.WriteString(root)
	b.WriteString("\n")

	dirs, files, count := 0, 0, 0
	// fs.FS paths are slash-separated on every OS; Resolve returns an OS path.
	buildTree(fsys, filepath.ToSlash(rel), "", depth, &b, &dirs, &files, &count)

	summary := fmt.Sprintf("\n%d directories, %d files", dirs, files)
	if count >= maxTreeEntries {
		summary += " (truncated)"
	}
	b.WriteString(summary)

	return TreeOutput{
		Tree:  truncateOutput(b.String()),
		Dirs:  dirs,
		Files: files,
	}, b.String(), nil
}

func buildTree(fsys fs.FS, dir, prefix string, depth int, b *strings.Builder, dirs, files, count *int) {
	if depth <= 0 || *count >= maxTreeEntries {
		return
	}

	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return
	}

	// Filter out hidden dirs and skip dirs.
	var visible []fs.DirEntry
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") && e.IsDir() {
			continue
		}
		if e.IsDir() && skipDirs[name] {
			continue
		}
		visible = append(visible, e)
	}

	for i, e := range visible {
		if *count >= maxTreeEntries {
			b.WriteString(prefix + treeLastConnector + "... (truncated)\n")
			return
		}
		*count++

		isLast := i == len(visible)-1
		connector := treeConnector
		childPrefix := prefix + treeIndent
		if isLast {
			connector = treeLastConnector
			childPrefix = prefix + treeLastIndent
		}

		name := e.Name()
		if e.IsDir() {
			*dirs++
			b.WriteString(prefix + connector + name + "/\n")
			// gopath.Join, not filepath.Join: a backslash-joined name is not a
			// path fs.ReadDir can open, so on Windows the tree stopped one
			// level down and reported no nested files at all.
			buildTree(fsys, gopath.Join(dir, name), childPrefix, depth-1, b, dirs, files, count)
		} else {
			*files++
			b.WriteString(prefix + connector + name + "\n")
		}
	}
}
