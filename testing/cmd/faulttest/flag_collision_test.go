package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// loadConfig registers the shared flags (--gateway, --operator, --judge-model, --audit-url, …)
// and parses the command line in one call. A command that registers a flag of the same name
// before calling it makes the flag package panic ("flag redefined") the moment the command is
// run, and a test of anything beneath the flag parsing never sees it. `vault learning` was
// broken this way from the day --hypothesize added its own --judge-model.
//
// This reads the source: no command that calls loadConfig may register a flag loadConfig
// registers.

// flagRegistrars are the FlagSet methods that register a flag, and where the name is among the
// arguments (index 1 for the *Var forms and Var, which take a destination first, else 0).
var flagRegistrars = map[string]int{
	"String": 0, "Int": 0, "Int64": 0, "Uint": 0, "Bool": 0, "Duration": 0, "Float64": 0,
	"StringVar": 1, "IntVar": 1, "Int64Var": 1, "UintVar": 1, "BoolVar": 1, "DurationVar": 1, "Float64Var": 1, "Var": 1, "TextVar": 1, "Func": 0, "BoolFunc": 0,
}

// registeredFlags are the flag names a function registers on a FlagSet called fs.
func registeredFlags(fn *ast.FuncDecl) []string {
	var names []string
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if recv, ok := sel.X.(*ast.Ident); !ok || recv.Name != "fs" {
			return true
		}
		idx, ok := flagRegistrars[sel.Sel.Name]
		if !ok || idx >= len(call.Args) {
			return true
		}
		if lit, ok := call.Args[idx].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if name, err := strconv.Unquote(lit.Value); err == nil {
				names = append(names, name)
			}
		}
		return true
	})
	return names
}

// callsLoadConfig says whether a function calls loadConfig.
func callsLoadConfig(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "loadConfig" {
				found = true
			}
		}
		return !found
	})
	return found
}

func TestNoCommandRegistersAFlagTheSharedLoaderRegisters(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, ok := files["main"]
	if !ok {
		t.Fatalf("package main not found among %d package(s)", len(files))
	}

	var shared map[string]bool
	type use struct{ fn, file string }
	extras := map[string][]use{} // flag name → commands that register it before calling loadConfig
	for path, f := range pkg.Files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Name.Name == "loadConfig" {
				shared = map[string]bool{}
				for _, n := range registeredFlags(fn) {
					shared[n] = true
				}
				continue
			}
			if !callsLoadConfig(fn) {
				continue
			}
			for _, n := range registeredFlags(fn) {
				extras[n] = append(extras[n], use{fn.Name.Name, path})
			}
		}
	}
	if len(shared) < 20 {
		t.Fatalf("found only %d flags registered by loadConfig: the test is not reading it", len(shared))
	}
	if !shared["judge-model"] || !shared["gateway"] || !shared["operator"] {
		t.Fatalf("expected --gateway, --operator and --judge-model among the shared flags, got %d flags", len(shared))
	}

	var collisions []string
	for name, uses := range extras {
		if !shared[name] {
			continue
		}
		for _, u := range uses {
			collisions = append(collisions, "--"+name+" in "+u.fn+" ("+u.file+")")
		}
	}
	sort.Strings(collisions)
	for _, c := range collisions {
		t.Errorf("registered here and by loadConfig, so the command panics with \"flag redefined\" when it runs: %s", c)
	}
}
