// Command openapinorm turns the per-file documents under -raw into the one
// committed contract: openapi.json under -out. It is the second step of
// the generation chain (api/generate.go).
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	raw := flag.String("raw", "gen/raw", "directory holding the per-file *.openapi.json documents")
	out := flag.String("out", "gen", "directory receiving openapi.json")
	flag.Parse()
	if err := run(*raw, *out); err != nil {
		fmt.Fprintln(os.Stderr, "openapinorm:", err)
		os.Exit(1)
	}
}

func run(rawDir, outDir string) error {
	srcs, err := loadRaw(rawDir)
	if err != nil {
		return err
	}
	doc, err := merge(srcs)
	if err != nil {
		return err
	}
	asJSON, err := renderJSON(doc)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "openapi.json"), asJSON, 0o644); err != nil {
		return err
	}
	// The per-file documents are an intermediate: once merged, the tree is
	// removed. buf does not clean its output, so a proto file that is gone
	// would otherwise leave a document behind for the next run to merge.
	return os.RemoveAll(rawDir)
}
