package oikadetest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// The tests in the package doc, the README, docs/testing.md and the home oikade init writes are
// examples that run: each one's body is in example_test.go, line for line.
func TestTheDocsTestsAreExamples(t *testing.T) {
	examples := statements(read(t, "example_test.go"))
	for name, doc := range map[string]string{
		"the package doc":        commented(read(t, "oikadetest.go")),
		"the README":             read(t, "../README.md"),
		"docs/testing.md":        read(t, "../docs/testing.md"),
		"oikade init's scaffold": read(t, "../cmd/oikade/home.go"),
	} {
		for _, body := range testBodies(t, name, doc) {
			if !strings.Contains(examples, body) {
				t.Errorf("%s's test isn't an example in example_test.go:\n%s", name, body)
			}
		}
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// commented is the code in a doc comment, without its comment markers.
func commented(src string) string {
	var out []string
	for line := range strings.Lines(src) {
		if code, ok := strings.CutPrefix(line, "//\t"); ok {
			out = append(out, code)
		} else if strings.TrimSpace(line) == "//" {
			out = append(out, "\n")
		}
	}
	return strings.Join(out, "")
}

// testFunc is a test that starts a simulated home, up to the brace that ends it.
var testFunc = regexp.MustCompile(`(?s)func Test\w+\(t \*testing\.T\) \{\n(\s*h := oikadetest\.New.*?)\n\}`)

// testBodies are the statements of each test in doc.
func testBodies(t *testing.T, name, doc string) []string {
	t.Helper()
	matches := testFunc.FindAllStringSubmatch(doc, -1)
	if matches == nil {
		t.Fatalf("%s has no test of a simulated home", name)
	}
	bodies := make([]string, 0, len(matches))
	for _, m := range matches {
		bodies = append(bodies, statements(m[1]))
	}
	return bodies
}

// statements are src's lines, trimmed, without the empty ones.
func statements(src string) string {
	var out []string
	for line := range strings.Lines(src) {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// qualified is a name in prose that's a package's or a type's, such as oikade.Device or Options.Devices.
var qualified = regexp.MustCompile(`\b([A-Za-z]\w*)\.([A-Z]\w*)\b`)

// The prose in oikadetest's doc comments names only what oikade and oikadetest have, so it can't
// outlive what it names.
func TestTheDocCommentsNameWhatExists(t *testing.T) {
	fset := token.NewFileSet()
	root, own := declared(t, fset, ".."), declared(t, fset, ".")
	for _, f := range parsed(t, fset, ".") {
		for _, c := range f.Comments {
			for line := range strings.Lines(c.Text()) {
				if strings.HasPrefix(line, "\t") {
					continue
				}
				for _, m := range qualified.FindAllStringSubmatch(line, -1) {
					x, y := m[1], m[2]
					var ok bool
					switch {
					case x == "oikade":
						ok = root.names[y]
					case own.types[x]:
						ok = own.has(x, y)
					case root.types[x]:
						ok = root.has(x, y)
					case unicode.IsLower(rune(x[0])):
						continue
					}
					if !ok {
						t.Errorf("%s names %s.%s, which neither oikade nor oikadetest has", fset.Position(c.Pos()), x, y)
					}
				}
			}
		}
	}
}

// api is what a package declares: its top-level names, its types, and each type's fields, methods
// and embedded types.
type api struct {
	names, types map[string]bool
	members      map[string]map[string]bool
	embeds       map[string][]string
}

func (a api) has(typ, name string) bool {
	if a.members[typ][name] {
		return true
	}
	for _, e := range a.embeds[typ] {
		if a.has(e, name) {
			return true
		}
	}
	return false
}

func declared(t *testing.T, fset *token.FileSet, dir string) api {
	t.Helper()
	a := api{
		names: map[string]bool{}, types: map[string]bool{},
		members: map[string]map[string]bool{}, embeds: map[string][]string{},
	}
	member := func(typ, name string) {
		if a.members[typ] == nil {
			a.members[typ] = map[string]bool{}
		}
		a.members[typ][name] = true
	}
	for _, f := range parsed(t, fset, dir) {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				if fn.Recv == nil {
					a.names[fn.Name.Name] = true
				} else {
					member(typeName(fn.Recv.List[0].Type), fn.Name.Name)
				}
				continue
			}
			for _, s := range d.(*ast.GenDecl).Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					for _, n := range s.Names {
						a.names[n.Name] = true
					}
				case *ast.TypeSpec:
					a.names[s.Name.Name], a.types[s.Name.Name] = true, true
					var fields *ast.FieldList
					switch typ := s.Type.(type) {
					case *ast.StructType:
						fields = typ.Fields
					case *ast.InterfaceType:
						fields = typ.Methods
					default:
						continue
					}
					for _, field := range fields.List {
						if len(field.Names) == 0 {
							a.embeds[s.Name.Name] = append(a.embeds[s.Name.Name], typeName(field.Type))
							member(s.Name.Name, typeName(field.Type))
						}
						for _, n := range field.Names {
							member(s.Name.Name, n.Name)
						}
					}
				}
			}
		}
	}
	return a
}

// typeName is a type's name, without a pointer, a package or type arguments.
func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.IndexExpr:
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.Ident:
		return e.Name
	}
	return ""
}

// parsed are the package's files in dir, without its tests.
func parsed(t *testing.T, fset *token.FileSet, dir string) []*ast.File {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}
