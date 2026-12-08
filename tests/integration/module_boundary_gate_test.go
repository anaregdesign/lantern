package integration_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLanternModuleBoundaries(t *testing.T) {
	const lantern = "github.com/anaregdesign/lantern"
	const tarp = "github.com/anaregdesign/tarp"
	const protoSchemaPackage = lantern + "/server/internal/protoschema"
	const requestBudgetPackage = lantern + "/server/internal/requestbudget"
	inPath := func(path, owner string) bool {
		return path == owner || strings.HasPrefix(path, owner+"/")
	}
	for _, module := range []struct {
		path    string
		imports []string
	}{
		{path: "pb"},
		{path: "core"},
		{path: "server", imports: []string{"pb", "core"}},
		{path: "sdks/go", imports: []string{"pb"}},
		{path: "mcp", imports: []string{"pb", "sdks/go"}},
	} {
		t.Run(module.path, func(t *testing.T) {
			root := filepath.Join("..", "..", filepath.FromSlash(module.path))
			allowed := append(slices.Clone(module.imports), module.path)
			files := token.NewFileSet()
			err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					name := entry.Name()
					if path != root && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
						return filepath.SkipDir
					}
					return nil
				}
				if filepath.Ext(path) != ".go" {
					return nil
				}
				relative, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				source := filepath.ToSlash(relative)
				file, err := parser.ParseFile(files, path, nil, parser.ImportsOnly)
				if err != nil {
					return err
				}
				for _, spec := range file.Imports {
					imported, err := strconv.Unquote(spec.Path.Value)
					if err != nil {
						return err
					}
					if inPath(imported, lantern) && !slices.ContainsFunc(allowed, func(owner string) bool {
						return inPath(imported, lantern+"/"+owner)
					}) {
						t.Errorf("%s imports %q across the %s module boundary", source, imported, module.path)
					}
					if module.path == "sdks/go" && (inPath(imported, tarp) || inPath(source, "internal") && imported == lantern+"/sdks/go") {
						t.Errorf("%s bypasses the SDK transport boundary with %q", source, imported)
					}
					if module.path == "core" && inPath(source, "graph") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, tarp) || inPath(imported, lantern+"/core/graphstore") || inPath(imported, lantern+"/core/graphcache")) {
						t.Errorf("%s imports %q from the graph rules package", source, imported)
					}
					if module.path == "core" && inPath(source, "mutationlog") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, tarp) || inPath(imported, lantern+"/core/filewal")) {
						t.Errorf("%s imports %q from the mutation stream package", source, imported)
					}
					if module.path == "server" && inPath(source, "internal/dataruntime") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, "go.opentelemetry.io/otel") || inPath(imported, "github.com/prometheus/client_golang")) {
						t.Errorf("%s imports observability implementation %q from the data runtime", source, imported)
					}
					if module.path == "server" && inPath(source, "replication") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, lantern+"/core/graphstore") || inPath(imported, lantern+"/core/storage/tarp") || inPath(imported, tarp)) {
						t.Errorf("%s imports physical storage implementation %q from replication", source, imported)
					}
					if module.path == "server" && inPath(source, "internal/rpcwire") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, tarp) || inPath(imported, lantern) && !inPath(imported, lantern+"/pb") &&
							imported != protoSchemaPackage && imported != requestBudgetPackage) {
						t.Errorf("%s imports %q from the wire codec package", source, imported)
					}
					if module.path == "server" && inPath(source, "internal/protoschema") && !strings.HasSuffix(source, "_test.go") &&
						(inPath(imported, tarp) || inPath(imported, lantern)) {
						t.Errorf("%s imports %q from the transport-independent protobuf schema package", source, imported)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("certified GraphOnly Snapshot publisher", func(t *testing.T) {
		const source = "../../server/provider/snapshot_installer.go"
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, source, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok {
				switch selector.Sel.Name {
				case "GraphCache", "NewGraphOnlySnapshotInstaller", "NewStoredGraphOnlySnapshotInstaller", "NewStoredGraphOnlySnapshotInstallerWithVolumeBudget":
					t.Errorf("%s uses %s instead of the certified Snapshot publisher", files.Position(selector.Pos()), selector.Sel.Name)
				}
			}
			return true
		})
	})
}
