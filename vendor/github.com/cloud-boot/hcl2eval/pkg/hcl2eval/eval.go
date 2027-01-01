// Package hcl2eval is a bounded evaluator of HCL2 documents: the source is parsed
// and decoded as the HCL native syntax says (see the Expressions and Function
// Calls sections of
// https://github.com/hashicorp/hcl/blob/main/hclsyntax/spec.md), and on top of
// that grammar it adds
//
//   - a budget: the total size of every value produced during evaluation, the
//     size of one value, and the work of regular expressions, setproduct,
//     format widths and number exponents are all capped (see Limits), so a few
//     kilobytes of source cannot ask for gigabytes or hours;
//   - a pure function table (see Functions): nothing reads the environment, the
//     file system or the clock, so the same document and the same variables
//     always give the same result;
//   - locals blocks, evaluated in dependency order, with duplicates, unknown
//     references and cycles refused;
//   - strict decoding: an unknown block or attribute is an error.
//
// Process isolation (kernel limits on a child that evaluates) is the layer
// above, in package isolate: the budget bounds what a document asks for, the
// child bounds what a library call does before any value exists to be metered.
//
//	hostname = "web-${instance.name}"
//
//	locals {
//	  motd = "zone ${instance.availability_zone}"
//	}
//
//	file "/etc/motd" {
//	  content = local.motd
//	}
package hcl2eval

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// Diagnostics are the findings of HCL itself.
type Diagnostics = hcl.Diagnostics

// DefaultFilename names the document in diagnostics (file:line:col) when
// Options.Filename is empty.
const DefaultFilename = "document"

// DefaultErrorPrefix starts the text of every error when Options.ErrorPrefix is
// empty.
const DefaultErrorPrefix = "hcl2eval"

// Options configure Load. The zero value is valid.
type Options struct {
	// Filename names the document in diagnostics. Empty = DefaultFilename.
	Filename string
	// ErrorPrefix starts the text of every error, "<prefix>: ...". Empty =
	// DefaultErrorPrefix.
	ErrorPrefix string
	// Variables are the top-level names the document may read (instance, meta,
	// ...). The map is copied. The name "local" is reserved: it is the locals
	// blocks' result and is overwritten.
	Variables map[string]cty.Value
	// Functions is the function table. nil = Functions(). Every function in it
	// is wrapped by the budget guards.
	Functions map[string]function.Function
	// Limits bound the evaluation; zero fields take their Default.
	Limits Limits
}

// Error is a refusal of the document by HCL or by the budget. Diags holds every
// finding; the text is "<prefix>: file:line:col: summary: detail", one line per
// error diagnostic.
type Error struct {
	Prefix string
	Diags  Diagnostics
}

func (e *Error) Error() string {
	var lines []string
	for _, d := range e.Diags {
		if d.Severity != hcl.DiagError {
			continue
		}
		msg := d.Summary
		if d.Detail != "" {
			msg += ": " + d.Detail
		}
		if d.Subject != nil {
			msg = fmt.Sprintf("%s:%d:%d: %s", d.Subject.Filename, d.Subject.Start.Line, d.Subject.Start.Column, msg)
		}
		lines = append(lines, msg)
	}
	return e.Prefix + ": " + strings.Join(lines, "\n")
}

type localsBlock struct {
	Attrs hcl.Body `hcl:",remain"`
}

// rootDoc peels the locals blocks off; they are evaluated first, in
// dependency order, and the rest is decoded with the context they extend.
type rootDoc struct {
	Locals []localsBlock `hcl:"locals,block"`
	Rest   hcl.Body      `hcl:",remain"`
}

// Load parses src, evaluates it under the budget and decodes it into target,
// which must be a pointer to a struct with `hcl:"..."` tags (see gohcl). The
// "locals" block is handled here and must not appear in target. Whatever the
// document does, the work done is bounded by opts.Limits; a refusal is an
// *Error, or a plain error for the input cap.
func Load(src []byte, target any, opts Options) error {
	prefix := opts.ErrorPrefix
	if prefix == "" {
		prefix = DefaultErrorPrefix
	}
	filename := opts.Filename
	if filename == "" {
		filename = DefaultFilename
	}
	lim := opts.Limits.Resolved()
	if len(src) > lim.MaxInput {
		return fmt.Errorf("%s: %d bytes exceeds the %d cap", prefix, len(src), lim.MaxInput)
	}
	f, diags := hclsyntax.ParseConfig(src, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return &Error{prefix, diags}
	}
	// Evaluation is bounded, not only its result (see budget.go).
	m := newMeter(lim)
	if err := meterAST(f.Body.(*hclsyntax.Body), m); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	funcs := opts.Functions
	if funcs == nil {
		funcs = Functions()
	}
	vars := make(map[string]cty.Value, len(opts.Variables)+1)
	for k, v := range opts.Variables {
		vars[k] = v
	}
	vars["local"] = cty.EmptyObjectVal
	ctx := &hcl.EvalContext{Variables: vars, Functions: guarded(m, funcs)}

	var root rootDoc
	if diags := gohcl.DecodeBody(f.Body, nil, &root); diags.HasErrors() {
		return &Error{prefix, diags}
	}
	if err := evalLocals(prefix, root.Locals, ctx); err != nil {
		return err
	}
	if diags := gohcl.DecodeBody(root.Rest, ctx, target); diags.HasErrors() {
		return &Error{prefix, diags}
	}
	return nil
}

// evalLocals evaluates the locals blocks in dependency order, extending
// ctx.Variables["local"], and refuses duplicates, unknown references and cycles.
func evalLocals(prefix string, blocks []localsBlock, ctx *hcl.EvalContext) error {
	fail := func(d ...*hcl.Diagnostic) error { return &Error{prefix, hcl.Diagnostics(d)} }
	attrs := map[string]*hcl.Attribute{}
	for _, lb := range blocks {
		as, diags := lb.Attrs.JustAttributes()
		if diags.HasErrors() {
			return &Error{prefix, diags}
		}
		for name, a := range as {
			if prev, dup := attrs[name]; dup {
				return fail(&hcl.Diagnostic{
					Severity: hcl.DiagError, Summary: "Duplicate local",
					Detail:  fmt.Sprintf("local.%s is already defined at line %d", name, prev.NameRange.Start.Line),
					Subject: &a.NameRange,
				})
			}
			attrs[name] = a
		}
	}
	names := make([]string, 0, len(attrs))
	for n := range attrs {
		names = append(names, n)
	}
	sort.Strings(names)

	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	values := map[string]cty.Value{}
	var path []string
	var visit func(string) error
	visit = func(name string) error {
		switch color[name] {
		case black:
			return nil
		case grey:
			i := 0
			for path[i] != name {
				i++
			}
			cycle := append(append([]string{}, path[i:]...), name)
			return fail(&hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Cycle in locals",
				Detail:  strings.Join(cycle, " -> "),
				Subject: &attrs[name].NameRange,
			})
		}
		color[name] = grey
		path = append(path, name)
		a := attrs[name]
		for _, tr := range a.Expr.Variables() {
			if tr.RootName() != "local" {
				continue
			}
			dep, rng, err := localName(tr)
			if err != nil {
				return fail(&hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Bad local reference", Detail: err.Error(), Subject: &rng})
			}
			if _, ok := attrs[dep]; !ok {
				return fail(&hcl.Diagnostic{
					Severity: hcl.DiagError, Summary: "Unknown local",
					Detail: fmt.Sprintf("local.%s is not defined", dep), Subject: &rng,
				})
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		local := make(map[string]cty.Value, len(values))
		for k, v := range values {
			local[k] = v
		}
		ctx.Variables["local"] = cty.ObjectVal(local)
		v, diags := a.Expr.Value(ctx)
		if diags.HasErrors() {
			return &Error{prefix, diags}
		}
		values[name] = v
		path = path[:len(path)-1]
		color[name] = black
		return nil
	}
	for _, n := range names {
		if err := visit(n); err != nil {
			return err
		}
	}
	ctx.Variables["local"] = cty.ObjectVal(values)
	if len(values) == 0 {
		ctx.Variables["local"] = cty.EmptyObjectVal
	}
	return nil
}

// localName extracts X from local.X or local["X"].
func localName(tr hcl.Traversal) (string, hcl.Range, error) {
	rng := tr.SourceRange()
	if len(tr) < 2 {
		return "", rng, errors.New("write local.NAME")
	}
	switch s := tr[1].(type) {
	case hcl.TraverseAttr:
		return s.Name, rng, nil
	case hcl.TraverseIndex:
		if s.Key.Type() == cty.String && s.Key.IsKnown() && !s.Key.IsNull() {
			return s.Key.AsString(), rng, nil
		}
	}
	return "", rng, errors.New("write local.NAME")
}
