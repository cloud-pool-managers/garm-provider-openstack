package hcl2eval

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// meter counts what evaluation has produced.
type meter struct {
	lim  Limits
	used int64
	work int64 // regular expression work, see Limits.MaxRegexWork
}

func newMeter(l Limits) *meter { return &meter{lim: l.Resolved()} }

// regex charges one regular expression call: pattern against subject.
func (m *meter) regex(pattern, subject, what string) error {
	if len(pattern) > m.lim.MaxPattern || len(subject) > m.lim.MaxSubject {
		return fmt.Errorf("%s: pattern longer than %d bytes or subject longer than %d bytes", what, m.lim.MaxPattern, m.lim.MaxSubject)
	}
	m.work += int64(len(pattern)+1) * int64(len(subject)+1)
	if m.work > m.lim.MaxRegexWork {
		return m.errBudget(what + ": regular expression work")
	}
	return nil
}

// numberSize is the length of the number written out in full (what jsonencode
// and format "%f" print), or past every cap when its exponent is out of range.
func (m *meter) numberSize(v cty.Value) int64 {
	exp := v.AsBigFloat().MantExp(nil)
	if exp > m.lim.MaxNumberExp || exp < -m.lim.MaxNumberExp {
		return m.lim.MaxValueBytes + 1
	}
	return 24 + int64(max(exp, 0))*3/10
}

func (m *meter) errBudget(what string) error {
	return fmt.Errorf("evaluation budget exceeded (%s): the total of all values produced may not exceed %d bytes, one value %d", what, m.lim.MaxEvalBytes, m.lim.MaxValueBytes)
}

// charge adds n bytes to the meter and refuses past the budget.
func (m *meter) charge(n int64, what string) error {
	if n > m.lim.MaxValueBytes {
		return m.errBudget(what + ": value too large")
	}
	m.used += n + valueOverhead
	if m.used > m.lim.MaxEvalBytes {
		return m.errBudget(what)
	}
	return nil
}

// room refuses a value whose size is known BEFORE it is built.
func (m *meter) room(n int64, what string) error {
	if n > m.lim.MaxValueBytes || m.used+n > m.lim.MaxEvalBytes {
		return m.errBudget(what)
	}
	return nil
}

// chargeValue charges the size of v.
func (m *meter) chargeValue(v cty.Value, what string) error {
	return m.charge(m.valueSize(v, m.lim.MaxValueBytes+1), what)
}

// valueSize is the payload size of v, counting collections recursively and
// stopping as soon as it passes max.
func (m *meter) valueSize(v cty.Value, max int64) int64 {
	var n int64
	var walk func(cty.Value)
	walk = func(v cty.Value) {
		n += valueOverhead / 8
		if v.IsNull() || !v.IsKnown() {
			return
		}
		t := v.Type()
		switch {
		case t == cty.String:
			n += int64(len(v.AsString()))
		case t == cty.Number:
			n += m.numberSize(v)
		case t == cty.Bool:
			n += 8
		case t.IsListType() || t.IsSetType() || t.IsTupleType() || t.IsMapType() || t.IsObjectType():
			for it := v.ElementIterator(); it.Next() && n <= max; {
				k, e := it.Element()
				if t.IsMapType() || t.IsObjectType() {
					n += int64(len(k.AsString()))
				}
				walk(e)
			}
		}
	}
	walk(v)
	return n
}

// metered wraps an expression: whatever it evaluates to is charged.
type metered struct {
	hclsyntax.Expression
	m *meter
	// vars are the traversals of the expression as it was parsed: the
	// dependency walk of the locals reads them, and a walk cannot see through
	// a wrapper.
	vars []hcl.Traversal
}

func (e metered) Variables() []hcl.Traversal { return e.vars }

func (e metered) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := e.Expression.Value(ctx)
	// An erroring expression yields an unknown value: charged like any other,
	// the error itself is returned either way.
	if err := e.m.chargeValue(v, "expression"); err != nil {
		// The oversized value is dropped: whoever evaluates next must not
		// build on it.
		return cty.DynamicVal, append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: "Evaluation budget exceeded", Detail: err.Error(),
			Subject: e.Expression.Range().Ptr(),
		})
	}
	return v, diags
}

// meterAST makes every expression that builds a value charge the meter: each
// attribute, template part, collection element, for-expression operand. The
// nodes are collected first and rewritten after, because a wrapper hides the
// node under it from the walk.
func meterAST(body *hclsyntax.Body, m *meter) (err error) {
	var nodes []hclsyntax.Node
	hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
		nodes = append(nodes, n)
		return nil
	})
	// The nodes are in pre-order, so an expression is wrapped before anything
	// under it is: its Variables() is still read from the parsed tree.
	wrap := func(e hclsyntax.Expression) hclsyntax.Expression {
		return metered{Expression: e, m: m, vars: e.Variables()}
	}
	for _, n := range nodes {
		switch n := n.(type) {
		case *hclsyntax.Attribute:
			n.Expr = wrap(n.Expr)
		case *hclsyntax.TemplateExpr:
			for i := range n.Parts {
				n.Parts[i] = wrap(n.Parts[i])
			}
		case *hclsyntax.TemplateJoinExpr:
			n.Tuple = wrap(n.Tuple)
		case *hclsyntax.ForExpr:
			n.CollExpr = wrap(n.CollExpr)
			if n.KeyExpr != nil {
				n.KeyExpr = wrap(n.KeyExpr)
			}
			n.ValExpr = wrap(n.ValExpr)
		case *hclsyntax.ObjectConsExpr:
			for i := range n.Items {
				n.Items[i].ValueExpr = wrap(n.Items[i].ValueExpr)
				// A computed key is turned into a string before anything is
				// charged: charge it first. A bare word is left alone, the
				// key node reads it as a keyword.
				if k, ok := n.Items[i].KeyExpr.(*hclsyntax.ObjectConsKeyExpr); ok {
					if _, bare := k.Wrapped.(*hclsyntax.ScopeTraversalExpr); !bare {
						k.Wrapped = wrap(k.Wrapped)
					}
				}
			}
		case *hclsyntax.ConditionalExpr:
			// The branches are unified to one type (a number becomes a string)
			// inside the node: charge them before.
			n.Condition, n.TrueResult, n.FalseResult = wrap(n.Condition), wrap(n.TrueResult), wrap(n.FalseResult)
		case *hclsyntax.IndexExpr:
			// Only the key is charged: it is written out for the error of a
			// failed lookup. The collection is not, or a loop indexing one
			// large local would charge all of it at every step.
			n.Key = wrap(n.Key)
		case *hclsyntax.RelativeTraversalExpr:
			if err == nil {
				err = m.checkSteps(n.Traversal)
			}
		case *hclsyntax.ScopeTraversalExpr:
			if err == nil {
				err = m.checkSteps(n.Traversal)
			}
		case *hclsyntax.TupleConsExpr:
			for i := range n.Exprs {
				n.Exprs[i] = wrap(n.Exprs[i])
			}
		case *hclsyntax.FunctionCallExpr:
			// What a function is given is charged BEFORE the call: its result
			// is charged after it was built, too late for the work it did.
			for i := range n.Args {
				n.Args[i] = wrap(n.Args[i])
			}
		case *hclsyntax.BinaryOpExpr:
			n.LHS, n.RHS = wrap(n.LHS), wrap(n.RHS)
		case *hclsyntax.UnaryOpExpr:
			n.Val = wrap(n.Val)
		}
	}
	return err
}

// checkSteps refuses a traversal whose literal number index is too large to
// be written out: the key is turned into a string for the error message of a
// failed lookup, before any expression is there to charge it.
func (m *meter) checkSteps(t hcl.Traversal) error {
	for _, s := range t {
		if ix, ok := s.(hcl.TraverseIndex); ok && !ix.Key.IsNull() && ix.Key.IsKnown() && ix.Key.Type() == cty.Number {
			if m.numberSize(ix.Key) > m.lim.MaxValueBytes {
				return m.errBudget("index key: value too large")
			}
		}
	}
	return nil
}

// guarded returns the function table t with every function refused its
// pathological arguments before it allocates, and its result charged. The
// guards are keyed on the function NAME: a function of another name is not
// guarded beyond the charge of its result.
func guarded(m *meter, t map[string]function.Function) map[string]function.Function {
	out := make(map[string]function.Function, len(t))
	for name, f := range t {
		out[name] = guard(name, f, m)
	}
	return out
}

func guard(name string, f function.Function, m *meter) function.Function {
	return function.New(&function.Spec{
		Params:   f.Params(),
		VarParam: f.VarParam(),
		Type: func(args []cty.Value) (cty.Type, error) {
			return f.ReturnTypeForValues(args)
		},
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if err := m.precheck(name, args); err != nil {
				return cty.NilVal, err
			}
			// A failed call yields NilVal, which is null: charged as nothing.
			v, err := f.Call(args)
			return v, errors.Join(err, m.chargeValue(v, name+"()"))
		},
	})
}

// precheck bounds the output of the functions whose result is far larger than
// their arguments, from the arguments alone.
func (m *meter) precheck(name string, args []cty.Value) error {
	size := func(v cty.Value) int64 { return m.valueSize(v, m.lim.MaxValueBytes+1) }
	// A missing, unknown or non-string argument reads as "" (and a non-number
	// as 0): the function then fails on its own type check, or is cheap.
	str := func(i int) string {
		if i < len(args) && args[i].IsKnown() && !args[i].IsNull() && args[i].Type() == cty.String {
			return args[i].AsString()
		}
		return ""
	}
	switch name {
	case "format", "formatlist":
		spec := str(0)
		width, err := formatWidths(spec, m.lim.MaxFormatWidth)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		est := int64(len(spec)) + width
		for _, a := range args[1:] {
			est += size(a)
		}
		if name == "formatlist" {
			var longest int64 = 1
			for _, a := range args[1:] {
				if a.IsKnown() && !a.IsNull() && a.CanIterateElements() {
					if l := int64(a.LengthInt()); l > longest {
						longest = l
					}
				}
			}
			est *= longest
		}
		return m.room(est, name+"()")
	case "setproduct":
		prod := int64(1)
		for _, a := range args {
			if !a.IsKnown() || a.IsNull() || !a.CanIterateElements() {
				continue
			}
			prod *= int64(a.LengthInt())
			if prod > m.lim.MaxProduct {
				return fmt.Errorf("setproduct: the product has more than %d elements", m.lim.MaxProduct)
			}
		}
		return m.room(prod*valueOverhead, "setproduct()")
	case "regex", "regexall":
		return m.regex(str(0), str(1), name+"()")
	case "regex_replace":
		if err := m.regex(str(1), str(0), "regex_replace()"); err != nil {
			return err
		}
		fallthrough
	case "replace":
		s, old, nw := str(0), str(1), str(2)
		n := int64(len(s))/int64(max(len(old), 1)) + 1
		return m.room(n*int64(len(nw))+int64(len(s)), name+"()")
	case "indent":
		var n int64
		if args[0].IsKnown() && !args[0].IsNull() && args[0].Type() == cty.Number {
			n, _ = args[0].AsBigFloat().Int64()
		}
		// Clamped first: the product of two unbounded numbers can wrap.
		n = min(max(n, 0), m.lim.MaxValueBytes+1)
		s := str(1)
		return m.room(n*int64(strings.Count(s, "\n")+1)+int64(len(s)), "indent()")
	case "join":
		sep := str(0)
		est := int64(0)
		for _, a := range args[1:] {
			if a.IsKnown() && !a.IsNull() && a.CanIterateElements() {
				est += int64(len(sep))*int64(a.LengthInt()) + size(a)
			}
		}
		return m.room(est, "join()")
	}
	return nil
}

// formatWidths returns the sum of every width and precision written in a
// format specification, and refuses one above maxWidth. It reads digit runs
// after a '%' up to the verb, which over-counts harmlessly.
func formatWidths(spec string, maxWidth int64) (int64, error) {
	var total int64
	for i := 0; i < len(spec); i++ {
		if spec[i] != '%' {
			continue
		}
		var run int64
		inRun := false
		for i++; i < len(spec); i++ {
			c := spec[i]
			if c >= '0' && c <= '9' {
				run = run*10 + int64(c-'0')
				inRun = true
				if run > maxWidth {
					return 0, fmt.Errorf("a width or precision above %d", maxWidth)
				}
				continue
			}
			if inRun {
				total += run
				run, inRun = 0, false
			}
			if c == '.' || c == '-' || c == '+' || c == '#' || c == ' ' || c == '[' || c == ']' || c == '*' {
				continue
			}
			break
		}
	}
	return total, nil
}
