package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildStatic cross-compiles a trivial static linux/amd64 binary.
func buildStatic(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "static")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// addInterpreter copies bin with one non-PT_LOAD program header retyped as
// PT_INTERP, which is what marks an ELF file as needing a loader.
func addInterpreter(t *testing.T, bin string) string {
	t.Helper()
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	phoff := le.Uint64(data[0x20:])
	phentsize := uint64(le.Uint16(data[0x36:]))
	phnum := uint64(le.Uint16(data[0x38:]))
	for i := range phnum {
		header := data[phoff+i*phentsize:]
		if elf.ProgType(le.Uint32(header)) == elf.PT_NOTE {
			le.PutUint32(header, uint32(elf.PT_INTERP))
			out := filepath.Join(t.TempDir(), "dynamic")
			if err := os.WriteFile(out, data, 0o600); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatal("no PT_NOTE program header to retype")
	return ""
}

func TestRun(t *testing.T) {
	static := buildStatic(t)
	dynamic := addInterpreter(t, static)
	notELF := filepath.Join(t.TempDir(), "text")
	if err := os.WriteFile(notELF, []byte("this is plain text, not an ELF binary"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{"static passes", []string{static}, ""},
		{"interpreter fails", []string{dynamic}, "dynamically linked"},
		{"one bad binary fails the set", []string{static, dynamic}, "dynamically linked"},
		{"no paths fails", nil, "no binaries given"},
		{"missing file fails", []string{static + "-missing"}, "static-missing"},
		{"non-ELF fails", []string{notELF}, "bad magic number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run(tt.paths, io.Discard)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("run() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("run() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}

	var out bytes.Buffer
	if err := run([]string{static}, &out); err != nil || !strings.Contains(out.String(), ": static") {
		t.Errorf("run() output = %q, err = %v", out.String(), err)
	}
}
