package client

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestModuleBoundaryGate(t *testing.T) {
	const modulePrefix = "github.com/anaregdesign/lantern/"
	const sdkPath = modulePrefix + "sdks/go"
	forbidden := []string{modulePrefix + "core", modulePrefix + "server"}

	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != "." && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(name) != ".go" {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", path, err)
			}
			for _, prefix := range forbidden {
				if importPath == prefix || strings.HasPrefix(importPath, prefix+"/") {
					t.Errorf("%s imports forbidden Lantern module %q", path, importPath)
				}
			}
			source := filepath.ToSlash(path)
			isSDKImport := importPath == sdkPath || strings.HasPrefix(importPath, sdkPath+"/")
			if strings.HasPrefix(source, "internal/transport/") && isSDKImport {
				t.Errorf("%s imports SDK dispatch or feature code %q", path, importPath)
			}
			if strings.HasPrefix(source, "internal/dispatch/") && isSDKImport && importPath != sdkPath+"/internal/replay" {
				t.Errorf("%s imports SDK code outside replay %q", path, importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk Go SDK packages: %v", err)
	}

	goMod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, module := range forbidden {
		if strings.Contains(string(goMod), module) {
			t.Errorf("go.mod references forbidden Lantern module %q", module)
		}
	}
}
