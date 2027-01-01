// Package errorcodes checks that every numeric API error code has one meaning.
// Codes come from Go and from SQL functions, so no compiler sees them all;
// registry.txt does. See contributing/coding-standards.md#api-error-codes.
package errorcodes

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const repoRoot = "../.."

var (
	codeRE       = regexp.MustCompile(`^10\d{3}$`)
	sqlCodeRE    = regexp.MustCompile(`['"](10\d{3})['"]`)
	sqlCommentRE = regexp.MustCompile(`(?m)--.*$`)
	sqlFuncRE    = regexp.MustCompile(`(?i)\b(CREATE(?:\s+OR\s+REPLACE)?|DROP)\s+FUNCTION\s+(?:IF\s+EXISTS\s+)?([\w.]+)`)
	dollarTagRE  = regexp.MustCompile(`\$\w*\$`)
)

// owners maps a code to the sorted functions, constants and SQL functions that
// hold it.
type owners map[string][]string

func (o owners) add(code, owner string) {
	if !slices.Contains(o[code], owner) {
		o[code] = append(o[code], owner)
		sort.Strings(o[code])
	}
}

type entry struct {
	meaning string
	owners  []string
}

func TestEveryErrorCodeIsRegistered(t *testing.T) {
	raw, err := os.ReadFile("registry.txt")
	require.NoError(t, err)

	registry, problems := parseRegistry(string(raw))

	used := owners{}

	for _, dir := range []string{"api", "cmd", "controllers", "internal", "pkg"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}

			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			return addGoCodes(used, filepath.Base(filepath.Dir(path)), string(src))
		}))
	}

	// Glob sorts by name, which is the order migrations run in while every
	// version has three digits.
	migrations, err := filepath.Glob(filepath.Join(repoRoot, "db/migrations/*.up.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, migrations)

	sources := make([]string, 0, len(migrations))

	for _, path := range migrations {
		src, err := os.ReadFile(path)
		require.NoError(t, err)

		sources = append(sources, string(src))
	}

	addSQLCodes(used, sources)

	for _, problem := range append(problems, compare(registry, used)...) {
		t.Error(problem)
	}
}

// parseRegistry reads "code | meaning | owner, owner" lines in ascending order.
func parseRegistry(raw string) (map[string]entry, []string) {
	registry := map[string]entry{}

	var problems []string

	last := ""

	for i, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Split(line, " | ")
		if len(fields) != 3 || !codeRE.MatchString(fields[0]) {
			problems = append(problems, fmt.Sprintf("registry.txt:%d: want \"code | meaning | owners\", got %q", i+1, line))
			continue
		}

		if fields[0] <= last {
			problems = append(problems, fmt.Sprintf("registry.txt:%d: %s is a duplicate or out of order", i+1, fields[0]))
			continue
		}

		last = fields[0]

		e := entry{meaning: fields[1]}
		if fields[2] != "retired" {
			e.owners = strings.Split(fields[2], ", ")
			sort.Strings(e.owners)
		}

		registry[fields[0]] = e
	}

	return registry, problems
}

func compare(registry map[string]entry, used owners) []string {
	next := 10000
	for code := range registry {
		if n, _ := strconv.Atoi(code); n >= next {
			next = n + 1
		}
	}

	var problems []string

	for code, got := range used {
		e, ok := registry[code]
		if !ok {
			problems = append(problems, fmt.Sprintf(
				"%s (%s) is not in registry.txt. New codes start at %d; add its line at the end of the file",
				code, strings.Join(got, ", "), next))

			continue
		}

		for _, owner := range got {
			if !slices.Contains(e.owners, owner) {
				problems = append(problems, fmt.Sprintf(
					"%s already means %q (owners: %s), but %s also uses it. For a different error take a new code, %d; "+
						"for the same error add the owner to its line in registry.txt",
					code, e.meaning, strings.Join(e.owners, ", "), owner, next))
			}
		}
	}

	for code, e := range registry {
		for _, owner := range e.owners {
			if !slices.Contains(used[code], owner) {
				problems = append(problems, fmt.Sprintf(
					"%s is no longer used by %s. Update its line in registry.txt; when no owner is left write \"retired\", so that the code is not reused",
					code, owner))
			}
		}
	}

	sort.Strings(problems)

	return problems
}

// addGoCodes records the string literals that are codes, under the top-level
// function, constant or variable that holds them.
func addGoCodes(used owners, pkg, src string) error {
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return err
	}

	record := func(name string, node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if value, err := strconv.Unquote(lit.Value); err == nil && codeRE.MatchString(value) {
					used.add(value, pkg+"."+name)
				}
			}

			return true
		})
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			record(d.Name.Name, d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					record(v.Names[0].Name, v)
				}
			}
		}
	}

	return nil
}

// addSQLCodes records the codes in the function bodies that are left after all
// migrations ran; a later definition or a DROP replaces an earlier one.
func addSQLCodes(used owners, migrations []string) {
	bodies := map[string]string{}

	for _, src := range migrations {
		src = sqlCommentRE.ReplaceAllString(src, "")

		for pos := 0; ; {
			m := sqlFuncRE.FindStringSubmatchIndex(src[pos:])
			if m == nil {
				break
			}

			verb, name := src[pos+m[2]:pos+m[3]], src[pos+m[4]:pos+m[5]]
			pos += m[1]

			if strings.EqualFold(verb, "DROP") {
				delete(bodies, name)
				continue
			}

			open := dollarTagRE.FindStringIndex(src[pos:])
			if open == nil {
				continue
			}

			tag := src[pos+open[0] : pos+open[1]]
			start := pos + open[1]

			length := strings.Index(src[start:], tag)
			if length < 0 {
				continue
			}

			bodies[name] = src[start : start+length]
			pos = start + length + len(tag)
		}
	}

	for name, body := range bodies {
		for _, m := range sqlCodeRE.FindAllStringSubmatch(body, -1) {
			used.add(m[1], name)
		}
	}
}

func TestCompare(t *testing.T) {
	registry, problems := parseRegistry("# comment\n10001 | name is required | api.a, proxies.b\n10002 | old | retired\n")
	require.Empty(t, problems)

	for name, tc := range map[string]struct {
		used owners
		want string
	}{
		"match":        {owners{"10001": {"api.a", "proxies.b"}}, ""},
		"unregistered": {owners{"10001": {"api.a", "proxies.b"}, "10009": {"api.c"}}, "New codes start at 10003"},
		"taken":        {owners{"10001": {"api.a", "api.c", "proxies.b"}}, `10001 already means "name is required"`},
		"retired":      {owners{"10001": {"api.a", "proxies.b"}, "10002": {"api.c"}}, `10002 already means "old"`},
		"removed":      {owners{"10001": {"api.a"}}, "no longer used by proxies.b"},
	} {
		t.Run(name, func(t *testing.T) {
			got := compare(registry, tc.used)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}

			require.Len(t, got, 1)
			assert.Contains(t, got[0], tc.want)
		})
	}

	_, problems = parseRegistry("10002 | a | x\n10002 | b | y\n10001 | c | z\n")
	assert.Len(t, problems, 2, "duplicate and unordered lines")
}

func TestExtract(t *testing.T) {
	used := owners{}
	require.NoError(t, addGoCodes(used, "p", "package p\nconst c = \"10001\"\nfunc (t T) f() string { return \"10002\" }\nvar n = 10003\n"))
	assert.Equal(t, owners{"10001": {"p.c"}, "10002": {"p.f"}}, used)

	used = owners{}
	addSQLCodes(used, []string{
		"CREATE FUNCTION api.a() AS $$ '{\"code\": \"10001\"}' $$;\nCREATE FUNCTION api.b() AS $x$ raise('10002') $x$;",
		"CREATE OR REPLACE FUNCTION api.a() AS $$ '{\"code\": \"10003\"}' -- '10004'\n $$;\nDROP FUNCTION IF EXISTS api.b();",
	})
	assert.Equal(t, owners{"10003": {"api.a"}}, used)
}
