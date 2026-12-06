package guard_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// The repo's comments are English and name no other mail server, its files or
// its code, in Go comments and in the tree's Markdown, YAML and shell. These
// rules were kept by review alone and slipped again and again (#1900): the
// reference's behaviour is described in our own words, never by its product
// name, a source file name (with a line or without) or a C expression.
func TestCommentsAreEnglishAndNameNoProduct(t *testing.T) {
	files := goFiles(t, "../..")
	if len(files) < 200 {
		t.Fatalf("walked %d go files, which cannot be right", len(files))
	}
	fset := token.NewFileSet()
	checked := 0
	for _, path := range files {
		// The parser tells a comment from a string literal, block comments
		// included; reading the lines ourselves does not.
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", rel(path), err)
		}
		for _, group := range f.Comments {
			for _, c := range group.List {
				checked++
				where := fset.Position(c.Pos())
				if hasCyrillicOutsideQuotes(c.Text) {
					t.Errorf("%s:%d: the comment itself is not English: %s", rel(path), where.Line, firstLine(c.Text))
				}
				for i, line := range strings.Split(c.Text, "\n") {
					if why := namesTheReference(rel(path), line); why != "" {
						t.Errorf("%s:%d: the comment %s: %s", rel(path), where.Line+i, why, strings.TrimSpace(line))
					}
				}
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("read %d comments, which cannot be right", checked)
	}
	texts := textFiles(t, "../..")
	if len(texts) < 50 {
		t.Fatalf("walked %d text files, which cannot be right", len(texts))
	}
	for _, path := range texts {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if why := namesTheReference(rel(path), line); why != "" {
				t.Errorf("%s:%d: the text %s: %s", rel(path), i+1, why, strings.TrimSpace(line))
			}
		}
	}
}

var (
	product = regexp.MustCompile(`(?i)\b(dovecot|doveadm|dsync|doveconf)\b`)
	// A C source or header file, with a line or a range or without.
	cFile = regexp.MustCompile(`\b[A-Za-z0-9_][A-Za-z0-9_-]*\.[ch](:[0-9]+(-[0-9]+)?)?\b`)
	// A C expression in backticks: a member through a pointer, or a
	// condition in parentheses, which Go does not write.
	cExpr = regexp.MustCompile("`[^`]*(->|\\b(if|while|for|switch) \\()[^`]*`")
	// A field through a pointer, anywhere in the line: Go has no ->, and
	// prose writes "from A to B".
	cArrow = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*->[A-Za-z_]`)
)

// The names that stay, each for its reason.
var allowed = []*regexp.Regexp{
	// On-disk names are what they are: a file called dovecot-uidlist is a
	// file name, not a mention of the product that writes it.
	regexp.MustCompile(`dovecot(-uidlist|-keywords|-acl|\.(index|map|list|mailbox|conf|sieve)[a-z0-9.]*)`),
	// The MTA's own setting value: Postfix names the protocol so.
	regexp.MustCompile(`smtpd_sasl_type\s*=\s*dovecot`),
	// The IMAP load tester's image.
	regexp.MustCompile(`dovecot/imaptest`),
}

// allowedIn names whole files where the reference is named by necessity.
var allowedIn = map[string]*regexp.Regexp{
	// The stand runs the reference server in a namespace of that name.
	"hack/stand/": regexp.MustCompile(`(?i)(-n|namespace|ns)[ =:]+dovecot\b|REF_NS:-dovecot|deploy dovecot|lmtpc - dovecot`),
}

// namesTheReference says how line names the reference, "" when it does not.
func namesTheReference(path, line string) string {
	s := line
	for _, a := range allowed {
		s = a.ReplaceAllString(s, "")
	}
	for prefix, a := range allowedIn {
		if strings.HasPrefix(path, prefix) {
			s = a.ReplaceAllString(s, "")
		}
	}
	switch {
	case product.MatchString(s):
		return "names another product"
	case cFile.MatchString(s):
		return "names a C source file"
	case cExpr.MatchString(s), cArrow.MatchString(s):
		return "quotes C code"
	}
	return ""
}

func textFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".md", ".yaml", ".yml", ".sh":
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// hasCyrillicOutsideQuotes ignores quoted data: an English sentence about the
// folder "Вхідні" is a comment about a fixture, not a comment in Ukrainian.
func hasCyrillicOutsideQuotes(comment string) bool {
	quoted := false
	for _, r := range comment {
		switch {
		case r == '"' || r == '`':
			quoted = !quoted
		case !quoted && unicode.Is(unicode.Cyrillic, r):
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func goFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			if info.Name() == ".git" || info.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rel(path string) string { return strings.TrimPrefix(path, "../../") }
