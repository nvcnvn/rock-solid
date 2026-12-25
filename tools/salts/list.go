package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

const module = "github.com/nvcnvn/rock-solid/"

// salted are the functions through which a run's schedule takes the salt.
var salted = []string{module + "internal/sim.New", module + "internal/sim.Salted"}

// rigs are the packages whose functions make runs for other packages' tests.
var rigs = []string{"./internal/sim/toy", "./internal/loop/looptest", "./internal/loop/nettest", "./internal/chunkstore/storetest"}

type function struct {
	decl *ast.FuncDecl
	info *types.Info
}

// saltedTests lists the tests of package dir that reach one of salted, through any function or method
// they name, called or passed on.
func saltedTests(dir string) ([]string, error) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Tests: true}, append([]string{dir}, rigs...)...)
	if err != nil {
		return nil, err
	}
	funcs := map[string]function{}
	var tests []string
	own := module + strings.TrimPrefix(dir, "./")
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			return nil, fmt.Errorf("%s: %w", dir, e)
		}
		for _, f := range pkg.Syntax {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				name := pkg.TypesInfo.Defs[fd.Name].(*types.Func).FullName()
				funcs[name] = function{fd, pkg.TypesInfo}
				if strings.TrimSuffix(pkg.PkgPath, "_test") == own && fd.Recv == nil && isTest(fd) {
					tests = append(tests, name)
				}
			}
		}
	}
	slices.Sort(tests)
	var out []string
	for _, t := range slices.Compact(tests) {
		if reaches(funcs, t) {
			out = append(out, t[strings.LastIndex(t, ".")+1:])
		}
	}
	return out, nil
}

func isTest(fd *ast.FuncDecl) bool {
	return strings.HasPrefix(fd.Name.Name, "Test") && fd.Name.Name != "TestMain" && fd.Type.Params.NumFields() == 1
}

func reaches(funcs map[string]function, from string) bool {
	seen, queue := map[string]bool{from: true}, []string{from}
	for len(queue) > 0 {
		f := funcs[queue[0]]
		queue = queue[1:]
		found := false
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return !found
			}
			fn, ok := f.info.Uses[id].(*types.Func)
			if !ok {
				return true
			}
			name := fn.Origin().FullName()
			found = found || slices.Contains(salted, name)
			if _, ok := funcs[name]; ok && !seen[name] {
				seen[name] = true
				queue = append(queue, name)
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}
