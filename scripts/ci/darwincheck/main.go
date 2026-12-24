// Command darwincheck type-checks the macOS node, which no Linux job compiles.
//
// It reads the node's source, its dependencies and the macOS installer's tests
// as a darwin/arm64 build without cgo would see them, and reports every type
// error. It generates no code, so it takes seconds where the build takes
// minutes, and can run on every change: a macOS file can call into any package,
// so no list of paths says which changes are safe. The image build still
// compiles and links the real binary.
//
// Usage (the repository root is the cwd):
//
//	go run ./scripts/ci/darwincheck
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	// The loader runs the go command on PATH with modules off, which ignores the
	// toolchain go.mod selects, and then refuses that version's standard library.
	goroot, err := exec.CommandContext(context.Background(), "go", "env", "GOROOT").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "darwincheck: go env GOROOT: %v\n", err)
		os.Exit(1)
	}
	path := filepath.Join(strings.TrimSpace(string(goroot)), "bin") + string(os.PathListSeparator) + os.Getenv("PATH")
	if err := os.Setenv("PATH", path); err != nil {
		fmt.Fprintf(os.Stderr, "darwincheck: set PATH: %v\n", err)
		os.Exit(1)
	}
	env := append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")

	failed := false
	for _, target := range []struct {
		pattern string
		tests   bool
	}{
		{"./cmd/silo", false},
		{"./internal/nodeinstall", true},
	} {
		loaded, err := packages.Load(&packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
				packages.NeedDeps | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
			Env:        env,
			BuildFlags: []string{"-tags=silo_node"},
			Tests:      target.tests,
		}, target.pattern)
		if err != nil {
			fmt.Fprintf(os.Stderr, "darwincheck: load %s: %v\n", target.pattern, err)
			os.Exit(1)
		}
		if len(loaded) == 0 {
			fmt.Fprintf(os.Stderr, "darwincheck: %s matches no package\n", target.pattern)
			os.Exit(1)
		}
		if packages.PrintErrors(loaded) > 0 {
			failed = true
		}
	}
	if failed {
		fmt.Println("::error::the macOS node does not type-check; see the errors above")
		os.Exit(1)
	}
	fmt.Println("the macOS node type-checks")
}
