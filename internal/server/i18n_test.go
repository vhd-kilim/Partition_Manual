package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The interface is written in Portuguese and i18n.js translates whatever appears on the screen,
// including what comes from the rest of the program. This test finds the texts it does not know.

var (
	portuguese = regexp.MustCompile(`(?i)[áàâãéêíóôõúç]|(^|[ (])(de|do|da|dos|das|o|a|os|as|em|no|na|para|com|que|por|um|uma|se|ao|sem|este|foi)[ ,.]`)
	screenText = regexp.MustCompile(`^[^a-z./#\[]*[A-ZÁÉÍÓÚÇ+][a-zà-ú]{2,}`)
	verb       = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z]`)
	jsLiteral  = regexp.MustCompile("(?m)//.*$|'((?:[^'\\\\\\n]|\\\\.)*)'|`((?:[^`\\\\]|\\\\.)*)`")
	jsJoin     = regexp.MustCompile(`'\s*\+\s*'`)
	spaces     = regexp.MustCompile(`\s+`)
)

func numbered(s string, mark *regexp.Regexp) string {
	n := -1
	return mark.ReplaceAllStringFunc(s, func(string) string { n++; return "{" + strconv.Itoa(n) + "}" })
}

// jsTemplate replaces each ${...}, which may hold braces and templates of its own, by {n}, and
// returns the texts inside them too.
func jsTexts(s string) (out []string) {
	var b strings.Builder
	n := 0
	for i := 0; i < len(s); i++ {
		if !strings.HasPrefix(s[i:], "${") {
			b.WriteByte(s[i])
			continue
		}
		depth, j := 0, i+1
		for ; j < len(s); j++ {
			if s[j] == '{' {
				depth++
			} else if s[j] == '}' {
				if depth--; depth == 0 {
					break
				}
			}
		}
		for _, m := range jsLiteral.FindAllStringSubmatch(s[i:j], -1) {
			out = append(out, m[1])
		}
		b.WriteString("{" + strconv.Itoa(n) + "}")
		n++
		i = j
	}
	return append(out, b.String())
}

func screenTexts(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	add := func(s string, wanted bool) {
		if s = strings.TrimSpace(spaces.ReplaceAllString(s, " ")); wanted && len(s) > 2 {
			seen[s] = true
		}
	}

	page, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(page)[strings.Index(string(page), "<body>"):]
	for _, m := range regexp.MustCompile(`>([^<>]+)<|(?:title|aria-label)="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		s := html.UnescapeString(m[1] + m[2])
		add(s, regexp.MustCompile(`[A-Za-z]{3}`).MatchString(s))
	}
	for _, name := range []string{"ui/app.js", "ui/tools.js"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range jsLiteral.FindAllStringSubmatch(jsJoin.ReplaceAllString(string(b), ""), -1) {
			for _, s := range jsTexts(m[1] + m[2]) {
				s = strings.ReplaceAll(s, `\'`, "'")
				add(s, screenText.MatchString(s) || portuguese.MatchString(s))
			}
		}
	}

	files, err := filepath.Glob("../*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || strings.Contains(f, "appwindow") || strings.Contains(f, "scenarios") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var text func(e ast.Expr) (string, bool)
		text = func(e ast.Expr) (string, bool) {
			switch x := e.(type) {
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					s, err := strconv.Unquote(x.Value)
					return s, err == nil
				}
			case *ast.BinaryExpr:
				l, lok := text(x.X)
				r, rok := text(x.Y)
				return l + r, x.Op == token.ADD && lok && rok
			}
			return "", false
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ImportSpec, *ast.Field:
				return n != nil && !isImport(n)
			case ast.Expr:
				if s, ok := text(x); ok {
					add(numbered(s, verb), portuguese.MatchString(s))
					return false
				}
			}
			return true
		})
	}
	var out []string
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func isImport(n ast.Node) bool { _, ok := n.(*ast.ImportSpec); return ok }

func TestEverythingIsTranslated(t *testing.T) {
	b, err := os.ReadFile("ui/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  ("(?:[^"\\]|\\.)*"):`).FindAllStringSubmatch(string(b), -1) {
		s, err := strconv.Unquote(m[1])
		if err != nil {
			t.Fatal(m[1], err)
		}
		known[s] = true
	}
	missing := 0
	for _, s := range screenTexts(t) {
		if !known[s] {
			missing++
			t.Errorf("not in ui/i18n.js: %q", s)
		}
	}
	if missing > 0 {
		t.Logf("%d missing", missing)
	}
}
