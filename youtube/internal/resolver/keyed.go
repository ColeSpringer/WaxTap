package resolver

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

// This file finds the descrambler in YouTube's "_tcl" player builds, where the
// alr/yes fingerprint solver.go matches is hidden behind a keyed string table.
//
// A _tcl build moves its strings into one global table and reads them back as
// table[k^C], where k is a per-function key. The descrambler's fingerprint
// becomes url[d[k^C1]](d[k^C2], d[k^C3]) and nothing in it is a string literal.
// The key reaches a function one of two ways:
//
//	var e=g.D[15]%28662;   - a global state slot the caller wrote just before the
//	                         call (the ES6 builds, where the descrambler stands
//	                         alone)
//	var h=b^a;             - two leading arguments (the ES5 builds, where the
//	                         descrambler is one guarded branch of a function that
//	                         merges several unrelated ones; a picks the branch)
//
// Nothing here follows the callers. The three strings are known, so their table
// positions give the key outright (a known-plaintext solve), and the state slot
// or arguments that produce that key are worked out from the function itself:
// solved from the key's initializer, and for the merged shape from the branch
// guards, which are plain integer tests on the selecting argument. The result is
// a call the driver can make directly, as it does for a plain build.
//
// A _tcl build is a different player from the regular build of the same hash
// (its signature timestamp and both transforms differ), so it cannot be swapped
// for the regular build the way stripTCEVariant swaps _tce.

// stringPool is a _tcl player's global string table, reduced to what finding
// the descrambler needs: where the table lives and where its three fingerprint
// strings sit.
type stringPool struct {
	ref           string // JS path of the table, e.g. "g.d"
	set, alr, yes int64  // table positions of "set", "alr" and "yes"
}

// findStringPool returns the first top-level string table holding all three
// fingerprint strings. A table is assigned either a "a{b{c".split("{") call or
// an array literal; both forms ship. A regular build has small tables of this
// shape too, none with all three strings, so it reports false.
func findStringPool(body []ast.Statement) (stringPool, bool) {
	for _, st := range body {
		for _, as := range assignments(st) {
			ref, ok := exprPath(as.target)
			if !ok {
				continue
			}
			elems := poolElements(as.value)
			p := stringPool{
				ref: ref,
				set: int64(slices.Index(elems, "set")),
				alr: int64(slices.Index(elems, "alr")),
				yes: int64(slices.Index(elems, "yes")),
			}
			if p.set >= 0 && p.alr >= 0 && p.yes >= 0 {
				return p, true
			}
		}
	}
	return stringPool{}, false
}

// assignment is one target = value pair a top-level statement introduces.
type assignment struct {
	target ast.Expression
	value  ast.Expression
}

// assignments returns the plain assignments of a statement: var/let/const
// declarators with an initializer, and X = value expression statements.
func assignments(st ast.Statement) []assignment {
	var out []assignment
	fromBindings := func(list []*ast.Binding) {
		for _, b := range list {
			if b.Initializer != nil {
				out = append(out, assignment{b.Target, b.Initializer})
			}
		}
	}
	switch s := st.(type) {
	case *ast.VariableStatement:
		fromBindings(s.List)
	case *ast.LexicalDeclaration:
		fromBindings(s.List)
	case *ast.ExpressionStatement:
		if ae, ok := s.Expression.(*ast.AssignExpression); ok && ae.Operator == token.ASSIGN {
			out = append(out, assignment{ae.Left, ae.Right})
		}
	}
	return out
}

// poolElements returns the strings of a table initializer, or nil when e is
// neither form. A non-string array element keeps its position as "".
func poolElements(e ast.Expression) []string {
	switch v := e.(type) {
	case *ast.ArrayLiteral:
		elems := make([]string, len(v.Value))
		for i, el := range v.Value {
			if sl, ok := el.(*ast.StringLiteral); ok {
				elems[i] = sl.Value.String()
			}
		}
		return elems
	case *ast.CallExpression:
		callee, ok := v.Callee.(*ast.DotExpression)
		if !ok || callee.Identifier.Name.String() != "split" || len(v.ArgumentList) != 1 {
			return nil
		}
		str, ok1 := callee.Left.(*ast.StringLiteral)
		sep, ok2 := v.ArgumentList[0].(*ast.StringLiteral)
		if !ok1 || !ok2 || sep.Value.String() == "" {
			return nil
		}
		return strings.Split(str.Value.String(), sep.Value.String())
	}
	return nil
}

// exprPath renders a bare identifier or a dotted member chain (g.d) as the JS
// that reads it. Anything else has no stable path.
func exprPath(e ast.Expression) (string, bool) {
	switch v := e.(type) {
	case *ast.Identifier:
		return v.Name.String(), true
	case *ast.DotExpression:
		left, ok := exprPath(v.Left)
		if !ok {
			return "", false
		}
		return left + "." + v.Identifier.Name.String(), true
	}
	return "", false
}

// intLiteral returns the value of an integer number literal.
func intLiteral(e ast.Expression) (int64, bool) {
	nl, ok := e.(*ast.NumberLiteral)
	if !ok {
		return 0, false
	}
	switch v := nl.Value.(type) {
	case int64:
		return v, true
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
			return int64(v), true
		}
	}
	return 0, false
}

// poolIndex is one table read: d[123] (keyVar empty) or d[k^123].
type poolIndex struct {
	val    int64
	keyVar string
}

// read parses e as a read of this table.
func (p stringPool) read(e ast.Expression) (poolIndex, bool) {
	be, ok := e.(*ast.BracketExpression)
	if !ok {
		return poolIndex{}, false
	}
	if base, ok := exprPath(be.Left); !ok || base != p.ref {
		return poolIndex{}, false
	}
	if v, ok := intLiteral(be.Member); ok {
		return poolIndex{val: v}, true
	}
	bin, ok := be.Member.(*ast.BinaryExpression)
	if !ok || bin.Operator != token.EXCLUSIVE_OR {
		return poolIndex{}, false
	}
	id, isID := bin.Left.(*ast.Identifier)
	v, isLit := intLiteral(bin.Right)
	if !isID || !isLit {
		return poolIndex{}, false
	}
	return poolIndex{val: v, keyVar: id.Name.String()}, true
}

// keyedCall is a fingerprint call found in a function: x[d[..]](d[..], d[..])
// reading "set", "alr" and "yes", with the key that makes its masked reads land
// on them.
type keyedCall struct {
	call   *ast.CallExpression
	keyVar string
	key    int64
}

// fingerprint reports whether c is the set("alr","yes") call written against
// this table. Each of the three reads is matched on its own, because a build
// leaves some reads unmasked: an unmasked one must sit exactly on its string,
// and the masked ones must agree on one key variable and one key. A call with
// no masked read carries no key and is not matched.
func (p stringPool) fingerprint(c *ast.CallExpression) (keyedCall, bool) {
	callee, ok := c.Callee.(*ast.BracketExpression)
	if !ok || len(c.ArgumentList) != 2 {
		return keyedCall{}, false
	}
	reads := [3]ast.Expression{callee.Member, c.ArgumentList[0], c.ArgumentList[1]}
	want := [3]int64{p.set, p.alr, p.yes}
	kc := keyedCall{call: c}
	for i, e := range reads {
		idx, ok := p.read(e)
		switch {
		case !ok:
			return keyedCall{}, false
		case idx.keyVar == "":
			if idx.val != want[i] {
				return keyedCall{}, false
			}
		case kc.keyVar == "":
			kc.keyVar, kc.key = idx.keyVar, idx.val^want[i]
		case kc.keyVar != idx.keyVar || kc.key != idx.val^want[i]:
			return keyedCall{}, false
		}
	}
	return kc, kc.keyVar != ""
}

// keyedCalls returns the fingerprint calls in fl's own body (nested functions
// are another scope with another key). It returns none unless the body also
// builds an object with !0 as the second argument, as the descrambler does for
// its URL object (new g.Lj(a,!0)); that keeps out the player's other
// set("alr","yes") callers, which build theirs differently.
func (p stringPool) keyedCalls(fl *ast.FunctionLiteral) []keyedCall {
	if fl.Body == nil {
		return nil
	}
	var calls []keyedCall
	builds := false
	walk(fl.Body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.FunctionLiteral, *ast.ArrowFunctionLiteral, *ast.ClassLiteral:
			return false
		case *ast.NewExpression:
			if len(v.ArgumentList) >= 2 && isNotZero(v.ArgumentList[1]) {
				builds = true
			}
		case *ast.CallExpression:
			if kc, ok := p.fingerprint(v); ok {
				calls = append(calls, kc)
			}
		}
		return true
	})
	if !builds {
		return nil
	}
	return calls
}

// isNotZero matches !0, which is how a minified player writes true.
func isNotZero(e ast.Expression) bool {
	u, ok := e.(*ast.UnaryExpression)
	if !ok || u.Operator != token.NOT || u.Postfix {
		return false
	}
	n, ok := intLiteral(u.Operand)
	return ok && n == 0
}

// callPlan is how the driver must call a keyed descrambler: statements to run
// first (the state slot write) and the argument list, with the descrambler's
// own three arguments placed after any key arguments.
type callPlan struct {
	prelude string
	args    []string
}

// selectorLimit bounds the branch-selecting argument values tried. Players
// pass small integers (under 128 in every build seen) and test them with masks
// of the same size.
const selectorLimit = 256

// planCall works out how to call fl so that kc's key variable holds kc.key and
// the branch holding kc.call runs. descArgs are the descrambler's own arguments
// in order. It reports false for a key delivery other than the two that ship.
func planCall(fl *ast.FunctionLiteral, kc keyedCall, descArgs []string) (callPlan, bool) {
	params := paramNames(fl)
	init := keyInitializer(fl, kc.keyVar)
	if init == nil {
		return callPlan{}, false
	}
	in, ok := initInputs(init, params)
	if !ok {
		return callPlan{}, false
	}

	var plan callPlan
	fixed := map[string]int64{} // key arguments by parameter name
	switch {
	case in.slot != "" && len(in.params) == 0:
		// var e=g.D[15]%28662: the caller leaves the key in a state slot.
		v, ok := solveInput(init, kc.key, in.literals, func(v int64) evalEnv {
			return evalEnv{slot: in.slot, slotVal: v}
		})
		if !ok {
			return callPlan{}, false
		}
		plan.prelude = in.slot + "=" + strconv.FormatInt(v, 10) + ";"
	case in.slot == "" && len(in.params) == 2:
		// var h=b^a: one argument selects the branch, the other completes the key.
		brs := branches(fl)
		sel, other := in.params[0], in.params[1]
		if !guardsUse(brs, sel) {
			sel, other = other, sel
		}
		s, ok := pickSelector(brs, kc.call, sel)
		if !ok {
			return callPlan{}, false
		}
		v, ok := solveInput(init, kc.key, append([]int64{s}, in.literals...), func(v int64) evalEnv {
			return evalEnv{vars: map[string]int64{sel: s, other: v}}
		})
		if !ok {
			return callPlan{}, false
		}
		fixed[sel], fixed[other] = s, v
	default:
		return callPlan{}, false
	}

	rest := descArgs
	for _, name := range params {
		if v, ok := fixed[name]; ok {
			plan.args = append(plan.args, strconv.FormatInt(v, 10))
			continue
		}
		if len(rest) == 0 {
			break
		}
		plan.args = append(plan.args, rest[0])
		rest = rest[1:]
	}
	// Every key argument and every descrambler argument must have found a slot.
	if len(plan.args) != len(fixed)+len(descArgs) {
		return callPlan{}, false
	}
	return plan, true
}

// paramNames returns fl's simple parameter names in order, with "" standing in
// for a destructured one.
func paramNames(fl *ast.FunctionLiteral) []string {
	if fl.ParameterList == nil {
		return nil
	}
	names := make([]string, len(fl.ParameterList.List))
	for i, b := range fl.ParameterList.List {
		if id, ok := b.Target.(*ast.Identifier); ok {
			names[i] = id.Name.String()
		}
	}
	return names
}

// keyInitializer returns the initializer of the key variable's top-level
// declaration in fl, or nil when it has none.
func keyInitializer(fl *ast.FunctionLiteral, keyVar string) ast.Expression {
	for _, st := range fl.Body.List {
		var list []*ast.Binding
		switch s := st.(type) {
		case *ast.VariableStatement:
			list = s.List
		case *ast.LexicalDeclaration:
			list = s.List
		}
		for _, b := range list {
			if id, ok := b.Target.(*ast.Identifier); ok && id.Name.String() == keyVar {
				return b.Initializer
			}
		}
	}
	return nil
}

// keyInputs is what a key initializer reads: at most one state slot, the
// function parameters it names (in first-use order), and its integer literals.
type keyInputs struct {
	slot     string // JS path of the slot read, e.g. "g.D[15]"
	params   []string
	literals []int64
}

// initInputs collects init's inputs. It reports false when init reads anything
// that is not a parameter, a literal-indexed slot, or a number.
func initInputs(init ast.Expression, params []string) (keyInputs, bool) {
	var in keyInputs
	ok := true
	walk(init, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BinaryExpression, *ast.UnaryExpression:
			return true
		case *ast.NumberLiteral:
			if lit, isInt := intLiteral(v); isInt {
				in.literals = append(in.literals, lit)
			}
		case *ast.Identifier:
			name := v.Name.String()
			switch {
			case !slices.Contains(params, name):
				ok = false
			case !slices.Contains(in.params, name):
				in.params = append(in.params, name)
			}
		case *ast.BracketExpression:
			slot, isSlot := slotPath(v)
			if !isSlot || (in.slot != "" && in.slot != slot) {
				ok = false
			}
			in.slot = slot
		default:
			ok = false
		}
		return false
	})
	return in, ok
}

// slotPath renders a state slot read (g.D[15]) as JS.
func slotPath(be *ast.BracketExpression) (string, bool) {
	base, ok := exprPath(be.Left)
	if !ok {
		return "", false
	}
	idx, ok := intLiteral(be.Member)
	if !ok {
		return "", false
	}
	return base + "[" + strconv.FormatInt(idx, 10) + "]", true
}

// solveInput finds the value of the one unknown input that makes init evaluate
// to key: the key itself (a slot read through a modulus) or the key xored with a
// known operand (b^a). Nothing is assumed about init's operator: a candidate is
// used only if init, evaluated with it, yields the key.
func solveInput(init ast.Expression, key int64, operands []int64, env func(int64) evalEnv) (int64, bool) {
	candidates := []int64{key}
	for _, o := range operands {
		candidates = append(candidates, key^o)
	}
	for _, c := range candidates {
		if got, ok := evalNum(init, env(c)); ok && got == float64(key) {
			return c, true
		}
	}
	return 0, false
}

// branch is one top-level statement of a merged function, with the test that
// decides whether its body runs.
type branch struct {
	guard  ast.Expression // nil when the body always runs
	negate bool           // the body runs when guard is falsy (test||body)
	body   ast.Node
}

// branches splits fl's body into its guarded parts. A merged function guards
// each original body with a test on the selecting argument, written as
// if(test){...}, test&&(...) or test||(...).
func branches(fl *ast.FunctionLiteral) []branch {
	out := make([]branch, len(fl.Body.List))
	for i, st := range fl.Body.List {
		out[i] = branch{body: st}
		switch s := st.(type) {
		case *ast.IfStatement:
			out[i] = branch{guard: s.Test, body: s.Consequent}
		case *ast.ExpressionStatement:
			bin, ok := s.Expression.(*ast.BinaryExpression)
			switch {
			case ok && bin.Operator == token.LOGICAL_AND:
				out[i] = branch{guard: bin.Left, body: bin.Right}
			case ok && bin.Operator == token.LOGICAL_OR:
				out[i] = branch{guard: bin.Left, negate: true, body: bin.Right}
			}
		}
	}
	return out
}

// guardsUse reports whether any branch guard reads the named variable.
func guardsUse(brs []branch, name string) bool {
	used := false
	for _, br := range brs {
		if br.guard == nil {
			continue
		}
		walk(br.guard, func(n ast.Node) bool {
			if id, ok := n.(*ast.Identifier); ok && id.Name.String() == name {
				used = true
			}
			return !used
		})
	}
	return used
}

// pickSelector returns the value of the selecting argument sel that runs the
// branch holding call and as few other branches as possible, taking the smallest
// value among equals. A real call selects exactly one branch (the others would
// run under the wrong key), so the pick runs no other branch at all.
func pickSelector(brs []branch, call *ast.CallExpression, sel string) (int64, bool) {
	target := slices.IndexFunc(brs, func(br branch) bool { return holds(br.body, call) })
	if target < 0 {
		return 0, false
	}

	best, bestCost := int64(-1), math.MaxInt
	for s := range int64(selectorLimit) {
		env := evalEnv{vars: map[string]int64{sel: s}}
		if brs[target].taken(env) != triTrue {
			continue
		}
		// A branch that certainly runs costs more than one that only might.
		cost := 0
		for i, br := range brs {
			if i == target || br.guard == nil {
				continue
			}
			switch br.taken(env) {
			case triTrue:
				cost += len(brs) + 1
			case triUnknown:
				cost++
			}
		}
		if cost < bestCost {
			best, bestCost = s, cost
		}
	}
	return best, best >= 0
}

// taken reports whether the branch body runs under env.
func (b branch) taken(env evalEnv) tri {
	if b.guard == nil {
		return triTrue
	}
	t := evalTruth(b.guard, env)
	if b.negate {
		return t.not()
	}
	return t
}

// holds reports whether target is root or one of its descendants.
func holds(root ast.Node, target ast.Node) bool {
	found := false
	walk(root, func(n ast.Node) bool {
		if n == target {
			found = true
		}
		return !found
	})
	return found
}

// tri is a truth value that may be undecided: a guard that calls into the
// player cannot be evaluated here.
type tri int8

const (
	triUnknown tri = iota
	triFalse
	triTrue
)

func (t tri) not() tri {
	switch t {
	case triTrue:
		return triFalse
	case triFalse:
		return triTrue
	}
	return triUnknown
}

// evalEnv supplies the inputs of an evaluated expression: integer variables by
// name, and the value of one state slot by its JS path.
type evalEnv struct {
	vars    map[string]int64
	slot    string
	slotVal int64
}

// evalTruth evaluates e's truthiness. && and || short-circuit over undecided
// operands, so a test such as a>5&&f(x) is false whenever a>5 is.
func evalTruth(e ast.Expression, env evalEnv) tri {
	switch v := e.(type) {
	case *ast.BinaryExpression:
		switch v.Operator {
		case token.LOGICAL_AND:
			l, r := evalTruth(v.Left, env), evalTruth(v.Right, env)
			switch {
			case l == triFalse || r == triFalse:
				return triFalse
			case l == triTrue && r == triTrue:
				return triTrue
			}
			return triUnknown
		case token.LOGICAL_OR:
			l, r := evalTruth(v.Left, env), evalTruth(v.Right, env)
			switch {
			case l == triTrue || r == triTrue:
				return triTrue
			case l == triFalse && r == triFalse:
				return triFalse
			}
			return triUnknown
		}
	case *ast.UnaryExpression:
		if v.Operator == token.NOT && !v.Postfix {
			return evalTruth(v.Operand, env).not()
		}
	}
	n, ok := evalNum(e, env)
	switch {
	case !ok:
		return triUnknown
	case n != 0 && !math.IsNaN(n):
		return triTrue
	}
	return triFalse
}

// evalNum evaluates the integer arithmetic a player writes in key initializers
// and branch guards, with JavaScript's number semantics: bitwise operators work
// on 32-bit integers, comparisons yield 1 or 0. It reports false for anything
// else (calls, strings, member reads other than env's slot).
func evalNum(e ast.Expression, env evalEnv) (float64, bool) {
	switch v := e.(type) {
	case *ast.NumberLiteral:
		switch n := v.Value.(type) {
		case int64:
			return float64(n), true
		case float64:
			return n, true
		}
	case *ast.BooleanLiteral:
		return boolNum(v.Value), true
	case *ast.Identifier:
		n, ok := env.vars[v.Name.String()]
		return float64(n), ok
	case *ast.BracketExpression:
		if slot, ok := slotPath(v); ok && slot == env.slot {
			return float64(env.slotVal), true
		}
	case *ast.UnaryExpression:
		if v.Postfix {
			return 0, false
		}
		if v.Operator == token.NOT {
			t := evalTruth(v.Operand, env)
			return boolNum(t == triFalse), t != triUnknown
		}
		x, ok := evalNum(v.Operand, env)
		if !ok {
			return 0, false
		}
		switch v.Operator {
		case token.MINUS:
			return -x, true
		case token.PLUS:
			return x, true
		case token.BITWISE_NOT:
			return float64(^toInt32(x)), true
		}
	case *ast.BinaryExpression:
		l, ok := evalNum(v.Left, env)
		if !ok {
			return 0, false
		}
		r, ok := evalNum(v.Right, env)
		if !ok {
			return 0, false
		}
		switch v.Operator {
		case token.PLUS:
			return l + r, true
		case token.MINUS:
			return l - r, true
		case token.MULTIPLY:
			return l * r, true
		case token.REMAINDER:
			return math.Mod(l, r), true
		case token.AND:
			return float64(toInt32(l) & toInt32(r)), true
		case token.OR:
			return float64(toInt32(l) | toInt32(r)), true
		case token.EXCLUSIVE_OR:
			return float64(toInt32(l) ^ toInt32(r)), true
		case token.SHIFT_LEFT:
			return float64(toInt32(l) << (uint32(toInt32(r)) & 31)), true
		case token.SHIFT_RIGHT:
			return float64(toInt32(l) >> (uint32(toInt32(r)) & 31)), true
		case token.UNSIGNED_SHIFT_RIGHT:
			return float64(uint32(toInt32(l)) >> (uint32(toInt32(r)) & 31)), true
		case token.LESS:
			return boolNum(l < r), true
		case token.LESS_OR_EQUAL:
			return boolNum(l <= r), true
		case token.GREATER:
			return boolNum(l > r), true
		case token.GREATER_OR_EQUAL:
			return boolNum(l >= r), true
		case token.EQUAL, token.STRICT_EQUAL:
			return boolNum(l == r), true
		case token.NOT_EQUAL, token.STRICT_NOT_EQUAL:
			return boolNum(l != r), true
		}
	}
	return 0, false
}

func boolNum(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// toInt32 is JavaScript's ToInt32: truncate, then wrap modulo 2^32.
func toInt32(f float64) int32 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int32(uint32(int64(math.Mod(math.Trunc(f), 1<<32))))
}
