// Command staticgate fails when a Linux binary needs a dynamic loader.
//
// Usage:
//
//	go run ./hack/staticgate <binary>...
//
// CGO_ENABLED=0 does not guarantee a static binary: a dependency such as
// ebitengine/purego can still import symbols from glibc's libdl. The result
// starts on Debian and fails with "not found" on musl systems such as Alpine,
// which no glibc CI runner would notice.
package main

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "staticgate:", err)
		os.Exit(1)
	}
}

func run(paths []string, out io.Writer) error {
	// An unmatched glob or empty list must not read as a pass.
	if len(paths) == 0 {
		return errors.New("no binaries given")
	}
	var errs []error
	for _, path := range paths {
		if err := checkStatic(path); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		fmt.Fprintf(out, "%s: static\n", path)
	}
	return errors.Join(errs...)
}

// checkStatic reports an error if the ELF file names a program interpreter or
// any shared library.
func checkStatic(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	for _, prog := range f.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		interp, err := io.ReadAll(prog.Open())
		if err != nil {
			return fmt.Errorf("reading interpreter: %w", err)
		}
		return fmt.Errorf("dynamically linked, interpreter %q", strings.TrimRight(string(interp), "\x00"))
	}

	libs, err := f.ImportedLibraries()
	if err != nil {
		return fmt.Errorf("reading imported libraries: %w", err)
	}
	if len(libs) > 0 {
		return fmt.Errorf("dynamically linked against %s", strings.Join(libs, ", "))
	}
	return nil
}
