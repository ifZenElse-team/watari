package i18n

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// TestCatalogComplete: every key exists in every language, no translation
// is empty, all translations of a key use the same parameters, and each
// catalog is in its own language.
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
			if a, b := areas[k+"/"+string(l)], areas[k+"/en"]; a != b {
				t.Errorf("%s: %s: registered by area %q, English by %q", l, k, a, b)
			}
		}
	}
	// The English catalog is English (catches a text pasted into the wrong
	// file); a Russian text that contains no Cyrillic at all is suspicious
	// unless it is only parameters, punctuation or technical tokens.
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

// directiveRe: "i18n:keys a.b c.d" in a comment (Go, HTML, JS) declares keys
// that code builds at run time (for example "scaling.mode." + mode); such a
// call must carry "i18n:dynamic" in a comment on its line or the line above.
var directiveRe = regexp.MustCompile(`i18n:keys((?:\s+[a-z0-9_.]+)+)`)

// Keys referenced from web UI templates ({{t "ui.x" …}}) and scripts
// (t("ui.js.x", …)).
var (
	tplKeyRe = regexp.MustCompile(`\bt\s+"([a-z0-9_.]+)"`)
	jsKeyRe  = regexp.MustCompile(`\bt\(\s*["']([a-z0-9_.]+)["']`)
)

// TestKeysUsed: every catalog key referenced in code exists, every catalog
// key is referenced (no dead entries), and keys are string literals (so this
// test can see them) or declared with an i18n:keys directive.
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
		rel, _ := filepath.Rel(root, path)
		switch ext := filepath.Ext(path); {
		case ext == ".html" || ext == ".js" || ext == ".tmpl":
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			re := tplKeyRe
			if ext == ".js" {
				re = jsKeyRe
			}
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				used[m[1]] = rel
			}
			for _, m := range directiveRe.FindAllStringSubmatch(string(b), -1) {
				for _, k := range strings.Fields(m[1]) {
					used[k] = rel
				}
			}
			return nil
		case ext != ".go" || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		inPkg := f.Name.Name == "i18n"
		dynamicLines := map[int]bool{}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				for _, m := range directiveRe.FindAllStringSubmatch(c.Text, -1) {
					for _, k := range strings.Fields(m[1]) {
						used[k] = fset.Position(c.Pos()).String()
					}
				}
				if strings.Contains(c.Text, "i18n:dynamic") {
					line := fset.Position(c.Pos()).Line
					dynamicLines[line], dynamicLines[line+1] = true, true
				}
			}
		}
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
				}
			case *ast.Ident:
				if inPkg {
					fn = x.Name
					idx, ok = keyArg[fn]
				}
			}
			if !ok || len(call.Args) <= idx {
				return true
			}
			pos := fset.Position(call.Pos())
			lit, ok := call.Args[idx].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				if !inPkg && !dynamicLines[pos.Line] {
					t.Errorf("%s: i18n.%s: the key must be a string literal (or mark the call i18n:dynamic and list the keys with i18n:keys)", pos, fn)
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
		if strings.HasPrefix(k, "core.") || strings.HasPrefix(k, "dur.") || strings.HasPrefix(k, "test.") {
			continue // used by this package itself
		}
		if _, ok := used[k]; !ok {
			t.Errorf("catalog key %q is not used in code", k)
		}
	}
}

// ruOnly — files that are Russian by design. Everything else in the repository (code, comments,
// tests, scripts, CI, English docs) must not contain Cyrillic: human-facing
// Russian text lives only in the Russian catalog files, *.ru.* documents
// and examples, and docs/internal/ (not published).
func ruOnly(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch {
	case strings.HasPrefix(rel, "internal/i18n/messages_") && strings.HasSuffix(rel, "_ru.go"):
		return true
	case strings.Contains(filepath.Base(rel), ".ru."):
		return true // README.ru.md, docs/*.ru.md, examples/*.ru.yaml, testdata *.ru.json
	case strings.HasPrefix(rel, "docs/internal/"):
		return true
	case strings.HasPrefix(rel, "internal/i18n/") && strings.HasSuffix(rel, "_test.go"):
		// Russian fixtures of the language machinery's own tests.
		return true
	case rel == "docs/glossary.md":
		return true // the bilingual glossary: its Russian column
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
		if ruOnly(rel) || !textFile(rel) || !inScope(rel) {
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
		if max > 60 {
			max = 60
		}
		t.Fatalf("Cyrillic outside the Russian catalog and *.ru.* files (%d lines; move the text to internal/i18n/messages_*_ru.go or translate it):\n%s",
			len(bad), strings.Join(bad[:max], "\n"))
	}
}

// inScope: I18N_SCOPE=dir1,dir2 limits TestNoCyrillicOutsideCatalog to
// these path prefixes (for checking one area while others are still being
// translated). Unset — the whole repository.
func inScope(rel string) bool {
	scope := os.Getenv("I18N_SCOPE")
	if scope == "" {
		return true
	}
	rel = filepath.ToSlash(rel)
	for _, p := range strings.Split(scope, ",") {
		if p = strings.TrimSpace(p); p != "" && strings.HasPrefix(rel, p) {
			return true
		}
	}
	return false
}

func textFile(rel string) bool {
	switch filepath.Ext(rel) {
	case ".go", ".md", ".yaml", ".yml", ".sh", ".json", ".txt", ".mod", ".html", ".js", ".css", ".tpl", ".tmpl", ".mjs", ".example", ".toml":
		return true
	}
	base := filepath.Base(rel)
	return base == ".gitlab-ci.yml" || base == ".gitignore" || base == "Makefile" || base == "Dockerfile" || base == ".dockerignore"
}

func skipDir(root, path string, d fs.DirEntry) bool {
	if path == root {
		return false
	}
	name := d.Name()
	// The agent (bannin/) has its own message catalog and its own test.
	if path == filepath.Join(root, "bannin") {
		return true
	}
	return name == ".git" || name == ".cache" || name == "dist" || name == "node_modules" || strings.HasPrefix(name, ".tmp") || name == ".claude"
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
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
