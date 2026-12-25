package boundaries

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const root = "../../.."

// notMoney marks a line where a float is a measurement, such as a metric's
// value. The marker is what a reviewer looks for.
const notMoney = "float: not money"

// floats reports each floating-point type, literal, parse or big.Float in a
// file that its line does not mark as not money (Article I).
func floats(fset *token.FileSet, file *ast.File) []string {
	marked := map[int]bool{}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if strings.Contains(c.Text, notMoney) {
				marked[fset.Position(c.Pos()).Line] = true
			}
		}
	}
	var found []string
	report := func(n ast.Node, what string) {
		if at := fset.Position(n.Pos()); !marked[at.Line] {
			found = append(found, fmt.Sprintf("%s: %s", at, what))
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if n.Name == "float32" || n.Name == "float64" {
				report(n, n.Name)
			}
		case *ast.BasicLit:
			if n.Kind == token.FLOAT {
				report(n, "literal "+n.Value)
			}
		case *ast.SelectorExpr:
			switch name := selector(n); name {
			case "strconv.ParseFloat", "big.Float", "big.NewFloat", "big.ParseFloat":
				report(n, name)
			}
		}
		return true
	})
	return found
}

// deadlines reports each mention of a deadline error. Deciding what one means
// belongs to internal/platform/errors, which says outcome_unknown (Article VII).
func deadlines(fset *token.FileSet, file *ast.File) []string {
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			switch name := selector(sel); name {
			case "context.DeadlineExceeded", "os.ErrDeadlineExceeded":
				found = append(found, fmt.Sprintf("%s: %s", fset.Position(sel.Pos()), name))
			}
		}
		return true
	})
	return found
}

func selector(sel *ast.SelectorExpr) string {
	if pkg, ok := sel.X.(*ast.Ident); ok {
		return pkg.Name + "." + sel.Sel.Name
	}
	return ""
}

// eachFile parses every non-test Go file under dir.
func eachFile(t *testing.T, dir string, visit func(path string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	files := 0
	err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		files++
		visit(path, fset, file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Fatalf("no Go files under %s: the rule is checking nothing", dir)
	}
}

func TestMoneyPackagesUseNoFloats(t *testing.T) {
	for _, dir := range []string{"internal/ledger", "internal/wallet"} {
		eachFile(t, dir, func(_ string, fset *token.FileSet, file *ast.File) {
			for _, f := range floats(fset, file) {
				t.Errorf("%s: money is int64 minor units (Article I); a measurement says %q", f, "// "+notMoney)
			}
		})
	}
}

func TestOnlyTheErrorsPackageInterpretsADeadline(t *testing.T) {
	for _, dir := range []string{"internal", "cmd"} {
		eachFile(t, dir, func(path string, fset *token.FileSet, file *ast.File) {
			if strings.Contains(filepath.ToSlash(path), "internal/platform/errors/") {
				return
			}
			for _, f := range deadlines(fset, file) {
				t.Errorf("%s: a timeout is unknown, never failed (Article VII); let internal/platform/errors map it", f)
			}
		})
	}
}

// TestRulesCatchViolations: a rule that passes everything proves nothing.
func TestRulesCatchViolations(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		check      func(*token.FileSet, *ast.File) []string
		want       int
	}{
		{"float type", "var x float64", floats, 1},
		{"float literal", "var x = 1.5", floats, 1},
		{"parsed float", `var x, _ = strconv.ParseFloat("1", 64)`, floats, 1},
		{"big float", "var x big.Float", floats, 1},
		{"marked measurement", "var x float64 // float: not money", floats, 0},
		{"integer", "var x int64 = 150", floats, 0},
		{"context deadline", "var x = context.DeadlineExceeded", deadlines, 1},
		{"i/o deadline", "var x = os.ErrDeadlineExceeded", deadlines, 1},
		{"cancellation", "var x = context.Canceled", deadlines, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "x.go", "package x\n"+tc.body+"\n", parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.check(fset, file); len(got) != tc.want {
				t.Fatalf("found %v, want %d", got, tc.want)
			}
		})
	}
}

// TestEveryAlertHasARunbook: an alert whose runbook does not exist pages
// someone with nothing to do.
func TestEveryAlertHasARunbook(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(root, "deploy/alerts/*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no alert files (%v)", err)
	}
	alert := regexp.MustCompile(`(?m)^\s*- alert:\s*(\S+)`)
	runbook := regexp.MustCompile(`(?m)^\s*runbook:\s*(\S+)`)
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		starts := alert.FindAllSubmatchIndex(raw, -1)
		if len(starts) == 0 {
			t.Errorf("%s has no alerts", path)
		}
		for i, at := range starts {
			end := len(raw)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			name := string(raw[at[2]:at[3]])
			link := runbook.FindSubmatch(raw[at[0]:end])
			if link == nil {
				t.Errorf("%s names no runbook", name)
				continue
			}
			if _, err := os.Stat(filepath.Join(root, string(link[1]))); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

// TestEveryAlertReadsAMetricWeDeclare: a misspelt or removed metric is not an
// error to Prometheus. The alert just never fires.
func TestEveryAlertReadsAMetricWeDeclare(t *testing.T) {
	declared := map[string]bool{}
	name := regexp.MustCompile(`Name:\s*"(echo_[a-z_]+)"`)
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(path)
		for _, m := range name.FindAllSubmatch(raw, -1) {
			declared[string(m[1])] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, "deploy/alerts/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, expr := range regexp.MustCompile(`(?m)^\s*expr:.*$`).FindAll(raw, -1) {
			for _, metric := range regexp.MustCompile(`echo_[a-z_]+`).FindAllString(string(expr), -1) {
				read++
				if !declared[metric] && !declared[strings.TrimSuffix(metric, "_bucket")] {
					t.Errorf("%s reads %s, which nothing declares", path, metric)
				}
			}
		}
	}
	if read == 0 {
		t.Fatal("no alert reads a metric")
	}
}

// TestImageBuildsWithTheDeclaredGo: a fixed go.mod and an old image ship the
// vulnerability the fix was for.
func TestImageBuildsWithTheDeclaredGo(t *testing.T) {
	version := func(path, pattern string) string {
		raw, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("%s names no Go version", path)
		}
		return string(m[1])
	}
	mod := version("go.mod", `(?m)^go (\S+)$`)
	image := version("Dockerfile", `(?m)^FROM golang:(\S+)`)
	if mod != image {
		t.Fatalf("go.mod declares %s, the Dockerfile builds with %s", mod, image)
	}
}
