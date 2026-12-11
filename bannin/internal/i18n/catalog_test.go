package i18n

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// TestCatalogComplete: every key exists in every language, no translation
// is empty, and all translations of a key use the same parameters.
func TestCatalogComplete(t *testing.T) {
	en := Keys(EN)
	if len(en) == 0 {
		t.Fatal("empty English catalog")
	}
	for _, l := range Supported {
		if got := Keys(l); !reflect.DeepEqual(got, en) {
			t.Errorf("%s: keys differ from en:\n  missing: %v\n  extra:   %v", l, diff(en, got), diff(got, en))
		}
		for _, k := range en {
			tpl, ok := Template(l, k)
			if !ok {
				continue
			}
			if strings.TrimSpace(tpl) == "" {
				t.Errorf("%s: %s: empty translation", l, k)
			}
			want, _ := Template(EN, k)
			if p, q := Params(tpl), Params(want); !reflect.DeepEqual(p, q) {
				t.Errorf("%s: %s: parameters %v, English has %v", l, k, p, q)
			}
		}
	}
	// The English catalog is English, the Russian one is Russian (catches a
	// text pasted into the wrong file).
	for _, k := range en {
		if tpl, _ := Template(EN, k); hasCyrillic(tpl) {
			t.Errorf("en: %s: Cyrillic in the English catalog: %q", k, tpl)
		}
	}
}

func diff(a, b []string) []string {
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	var out []string
	for _, x := range a {
		if !in[x] {
			out = append(out, x)
		}
	}
	return out
}

// keyArg — which argument of an i18n call is the catalog key.
var keyArg = map[string]int{"M": 0, "T": 1, "Errorf": 0, "Wrap": 1}

// wrapperArg — helpers outside the package that take a key literal
// (method or function name → argument index), e.g. cli.say(w, key, …).
var wrapperArg = map[string]int{"say": 1}

// TestKeysUsed: every catalog key referenced in code exists, every catalog
// key is referenced (no dead entries), and keys are string literals (so this
// test can see them).
func TestKeysUsed(t *testing.T) {
	root := repoRoot(t)
	used := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(root, path, d) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		inPkg := f.Name.Name == "i18n"
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var fn string
			idx, ok := -1, false
			switch x := call.Fun.(type) {
			case *ast.SelectorExpr:
				if id, isID := x.X.(*ast.Ident); isID && id.Name == "i18n" {
					fn = x.Sel.Name
					idx, ok = keyArg[fn]
				} else {
					fn = x.Sel.Name
					idx, ok = wrapperArg[fn]
				}
			case *ast.Ident:
				fn = x.Name
				if inPkg {
					idx, ok = keyArg[fn]
				} else {
					idx, ok = wrapperArg[fn]
				}
			}
			if !ok || len(call.Args) <= idx {
				return true
			}
			pos := fset.Position(call.Pos())
			lit, ok := call.Args[idx].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				if !inPkg {
					t.Errorf("%s: i18n.%s: the key must be a string literal", pos, fn)
				}
				return true
			}
			k, _ := strconv.Unquote(lit.Value)
			used[k] = pos.String()
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for k, pos := range used {
		if _, ok := Template(EN, k); !ok {
			t.Errorf("%s: key %q is not in the catalog", pos, k)
		}
	}
	for _, k := range Keys(EN) {
		if _, ok := used[k]; !ok {
			t.Errorf("catalog key %q is not used in code", k)
		}
	}
}

// ruOnly — files that are Russian by design. Everything else in the
// repository (code, comments, tests, scripts, CI, English docs) must not
// contain Cyrillic: human-facing Russian text lives only in the catalog.
func ruOnly(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch {
	case rel == "internal/i18n/messages_ru.go":
		return true
	case strings.HasSuffix(rel, ".ru.md"), strings.HasSuffix(rel, ".ru.yaml"):
		return true
	case strings.Contains(rel, "/testdata/"):
		return true // samples of real server files (people name clients in any language)
	}
	return false
}

func TestNoCyrillicOutsideCatalog(t *testing.T) {
	root := repoRoot(t)
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(root, path, d) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if ruOnly(rel) || !textFile(rel) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if hasCyrillic(line) {
				bad = append(bad, rel+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		max := len(bad)
		if max > 40 {
			max = 40
		}
		t.Fatalf("Cyrillic outside the Russian catalog and *.ru.* files (%d lines; move the text to internal/i18n/messages_*.go or translate it):\n%s",
			len(bad), strings.Join(bad[:max], "\n"))
	}
}

func textFile(rel string) bool {
	switch filepath.Ext(rel) {
	case ".go", ".md", ".yaml", ".yml", ".sh", ".service", ".json", ".txt", ".mod":
		return true
	}
	base := filepath.Base(rel)
	return base == ".gitlab-ci.yml" || base == ".gitignore" || base == "Makefile"
}

func skipDir(root, path string, d fs.DirEntry) bool {
	if path == root {
		return false
	}
	name := d.Name()
	return name == ".git" || name == ".cache" || name == "dist" || name == "node_modules" || strings.HasPrefix(name, ".tmp")
}

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			// The agent lives in its own directory of the module.
			return filepath.Join(dir, "bannin")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
