package resolver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
)

// The fixtures below are authored stand-ins for a _tcl build: a string table,
// a state array, and a descrambler that reads "set", "alr" and "yes" from the
// table through a key. They reuse urlMachinery's YUrl, whose transform
// reverses, so a wrong key or a wrong branch shows up as a failed solve: a
// masked read under the wrong key is not a method, and every other branch of
// the merged fixture throws.

// tclStrings is the fixtures' string table.
var tclStrings = []string{"clone", "get", "set", "descramble", "alr", "params", "yes", "s"}

const (
	tclSplitPool = `g.d="clone{get{set{descramble{alr{params{yes{s".split("{");`
	tclArrayPool = `g.d=["clone","get","set","descramble","alr","params","yes","s"];`

	slotKey   = 3301 // key of the slot-keyed fixture
	mergedKey = 2750 // key of the merged fixture's descrambler branch
)

// tclPool is the table as findStringPool reports it.
var tclPool = stringPool{ref: "g.d", set: 2, alr: 4, yes: 6}

// masked renders the table read that lands on s under key: g.d[k^C].
func masked(keyVar string, key int, s string) string {
	return fmt.Sprintf("g.d[%s^%d]", keyVar, key^slices.Index(tclStrings, s))
}

// slotDescrambler is the ES6 shape: the key comes from a state slot, and the
// descrambler writes another slot before building the URL object. setRead is
// the table read of "set" in the fingerprint call, so a test can leave it
// unmasked.
func slotDescrambler(setRead string) string {
	k := func(s string) string { return masked("e", slotKey, s) }
	return `var kd=function(a,b,c){var e=g.D[7]%9973;g.D[2]=e^55;a=new YUrl(a,!0);` +
		`a[` + setRead + `](` + k("alr") + `,` + k("yes") + `);` +
		`c&&a[` + k("set") + `](b,c);return a};`
}

// mergedDescrambler is the ES5 shape: the descrambler is the (a|16)==a branch
// of a function whose key is b^a. The other branches call ext, which throws.
// The values of a that run only the descrambler branch are 17 and 18: 16 also
// runs the || branch, 19 the first if, and anything above 20 may run the last.
func mergedDescrambler() string {
	k := func(s string) string { return masked("h", mergedKey, s) }
	return `function ext(){throw new Error("another branch ran")}` +
		`var md=function(a,b,c,e,f){var h=b^a,t;` +
		`if((a&7)==3){ext()}` +
		`if((a|16)==a){var r=new YUrl(c,!0);r[` + k("set") + `](` + k("alr") + `,` + k("yes") + `);` +
		`f&&r[` + k("set") + `](e,f);t=r}` +
		`(a&3)!=0||ext();` +
		`if(a>20&&ext()){t=null}` +
		`return t};`
}

// tclPlayer wraps a table and descramblers in the player IIFE.
func tclPlayer(pool string, defs ...string) string {
	return "var T={};(function(g){" + urlMachinery + pool + "g.D=[];" + strings.Join(defs, "\n") + "\n})(T);"
}

// defNamed returns the top-level function named name in a player.
func defNamed(t *testing.T, js, name string) *ast.FunctionLiteral {
	t.Helper()
	iife, _, err := parsePlayer(js)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range iife.Body.List {
		for _, d := range funcDefs(st) {
			if d.name == name {
				return d.fl
			}
		}
	}
	t.Fatalf("no top-level function %q", name)
	return nil
}

// parseExpr parses src as one expression statement.
func parseExpr(t *testing.T, src string) ast.Expression {
	t.Helper()
	prog, err := parser.ParseFile(nil, "", src, 0)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	return prog.Body[0].(*ast.ExpressionStatement).Expression
}

// TestKeyedSolve runs both transforms end to end on each shape a _tcl build
// ships, in one session as Resolve does, and n again after the signature: a
// solve writes player state of its own and must leave the session usable.
func TestKeyedSolve(t *testing.T) {
	cases := []struct {
		name string
		js   string
	}{
		{"slot key, split table", tclPlayer(tclSplitPool, slotDescrambler(masked("e", slotKey, "set")))},
		{"slot key, array table", tclPlayer(tclArrayPool, slotDescrambler(masked("e", slotKey, "set")))},
		{"slot key, one read unmasked", tclPlayer(tclSplitPool, slotDescrambler("g.d[2]"))},
		{"argument key in a merged function", tclPlayer(tclSplitPool, mergedDescrambler())},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := compilePlayerProgram("u", tc.js)
			if p.compileErr != nil {
				t.Fatal(p.compileErr)
			}
			sess, err := p.openSession(context.Background(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.close()
			steps := []struct {
				kind     transformKind
				in, want string
			}{
				{kindN, "12345", "54321"},
				{kindSig, "ABCDEFGH", "HGFEDCBA"},
				{kindN, "12345", "54321"},
			}
			for _, st := range steps {
				got, err := sess.solve(st.kind, st.in)
				if err != nil {
					t.Fatalf("%v solve: %v", st.kind, err)
				}
				if got != st.want {
					t.Errorf("%v solve = %q, want %q", st.kind, got, st.want)
				}
			}
		})
	}
}

// TestSolve_ConstructorCandidate covers a candidate that is really a
// constructor, as the ES5 builds' SABR request class is: it carries the alr/yes
// statement and assigns its fields to this. Called bare it would assign them to
// the global object and take the player's own YUrl with it.
func TestSolve_ConstructorCandidate(t *testing.T) {
	const ctor = `function ctorDecoy(raw,key,val){this.YUrl=void 0;helper.conf("alr","yes")}`
	p := compilePlayerProgram("u", wrapPlayer(ctor, descReal))
	if p.compileErr != nil {
		t.Fatal(p.compileErr)
	}
	sess, err := p.openSession(context.Background(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.close()
	for range 2 {
		got, err := sess.solve(kindN, "12345")
		if err != nil {
			t.Fatalf("solve after the constructor candidate ran: %v", err)
		}
		if got != "54321" {
			t.Errorf("solve = %q, want 54321", got)
		}
	}
}

func TestFindStringPool(t *testing.T) {
	cases := []struct {
		name string
		body string
		want stringPool
		ok   bool
	}{
		{"split form on a member", tclSplitPool, tclPool, true},
		{"array form on a variable", `var d=["yes","x","alr","set"];`, stringPool{ref: "d", set: 3, alr: 2, yes: 0}, true},
		{"a table missing one string", `g.d="set{alr{no".split("{");`, stringPool{}, false},
		{"a short table ahead of the real one", `var y="set;get".split(";");` + tclSplitPool, tclPool, true},
		{"no table", `var x=1;`, stringPool{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iife, _, err := parsePlayer("var T={};(function(g){" + tc.body + "})(T);")
			if err != nil {
				t.Fatal(err)
			}
			got, ok := findStringPool(iife.Body.List)
			if ok != tc.ok || got != tc.want {
				t.Errorf("findStringPool = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestFingerprint pins the known-plaintext match: every read must be of the
// table, an unmasked read must sit on its string, and the masked reads must
// share one key variable and one key.
func TestFingerprint(t *testing.T) {
	set, alr, yes := masked("e", slotKey, "set"), masked("e", slotKey, "alr"), masked("e", slotKey, "yes")
	call := func(m, a, b string) string { return "u[" + m + "](" + a + "," + b + ")" }
	cases := []struct {
		name string
		src  string
		ok   bool
	}{
		{"all three masked", call(set, alr, yes), true},
		{"set unmasked", call("g.d[2]", alr, yes), true},
		{"nothing masked, so no key", call("g.d[2]", "g.d[4]", "g.d[6]"), false},
		{"an unmasked read off its string", call("g.d[3]", alr, yes), false},
		{"masked reads that disagree on the key", call(set, alr, masked("e", slotKey+1, "yes")), false},
		{"two key variables", call(set, alr, masked("f", slotKey, "yes")), false},
		{"a read of another table", call(strings.Replace(set, "g.d", "g.x", 1), alr, yes), false},
		{"three arguments", "u[" + set + "](" + alr + "," + yes + ",1)", false},
		{"a plain method call", "u.set(" + alr + "," + yes + ")", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kc, ok := tclPool.fingerprint(parseExpr(t, tc.src).(*ast.CallExpression))
			if ok != tc.ok {
				t.Fatalf("fingerprint(%s) matched = %v, want %v", tc.src, ok, tc.ok)
			}
			if ok && (kc.keyVar != "e" || kc.key != slotKey) {
				t.Errorf("fingerprint(%s) = key %s=%d, want e=%d", tc.src, kc.keyVar, kc.key, slotKey)
			}
		})
	}
}

// TestKeyedCalls_NeedsURLObject checks a function is only searched for the
// fingerprint when it builds an object with !0 as the second argument, and that
// a nested function's call is not credited to the function around it.
func TestKeyedCalls_NeedsURLObject(t *testing.T) {
	fp := "u[" + masked("e", slotKey, "set") + "](" + masked("e", slotKey, "alr") + "," + masked("e", slotKey, "yes") + ")"
	cases := []struct {
		name string
		def  string
		want int
	}{
		{"builds with !0", `var f=function(a){var u=new YUrl(a,!0);` + fp + `};`, 1},
		{"builds with one argument", `var f=function(a){var u=new YUrl(a);` + fp + `};`, 0},
		{"call inside a nested function", `var f=function(a){var u=new YUrl(a,!0);return function(){` + fp + `}};`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fl := defNamed(t, tclPlayer(tclSplitPool, tc.def), "f")
			if got := len(tclPool.keyedCalls(fl)); got != tc.want {
				t.Errorf("keyedCalls found %d, want %d", got, tc.want)
			}
		})
	}
}

// TestPlanCall checks the call worked out for each key delivery: the state
// write for a slot key, and for a merged function the smallest selector that
// runs the descrambler branch alone plus the argument that completes the key.
func TestPlanCall(t *testing.T) {
	desc := []string{"URL", "SP", "SIG"}
	fp := func(keyVar string) string {
		return "u[" + masked(keyVar, slotKey, "set") + "](" + masked(keyVar, slotKey, "alr") + "," + masked(keyVar, slotKey, "yes") + ")"
	}
	cases := []struct {
		name string
		def  string
		want callPlan
		ok   bool
	}{
		{"slot key", slotDescrambler(masked("e", slotKey, "set")), callPlan{prelude: "g.D[7]=3301;", args: desc}, true},
		{"merged function", mergedDescrambler(), callPlan{args: []string{"17", fmt.Sprint(mergedKey ^ 17), "URL", "SP", "SIG"}}, true},
		{"key from a call", `var kd=function(a,b,c){var e=q();var u=new YUrl(a,!0);` + fp("e") + `;return u};`, callPlan{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "kd"
			if strings.Contains(tc.def, "var md=") {
				name = "md"
			}
			fl := defNamed(t, tclPlayer(tclSplitPool, tc.def), name)
			calls := tclPool.keyedCalls(fl)
			if len(calls) != 1 {
				t.Fatalf("keyedCalls found %d, want 1", len(calls))
			}
			got, ok := planCall(fl, calls[0], desc)
			if ok != tc.ok || got.prelude != tc.want.prelude || !slices.Equal(got.args, tc.want.args) {
				t.Errorf("planCall = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestEvalMatchesEngine holds the guard evaluator to goja's own answer for the
// integer tests a merged function selects its branch with, over every selector
// value tried.
func TestEvalMatchesEngine(t *testing.T) {
	exprs := []string{
		"(a|16)==a", "(a&46)===a", "!((a|2)>>3)", "a-6<<1<a", "(a>>2&7)==2", "a+9&13",
		"(a-9|43)>=a&&(a+6^21)<a", "(a^72)>>3||a>200", "a!=5&&a!==7", "~a>>>28", "-a%7",
		"a*3-200>a", "a<=40&&+a>=4", "(a<<28)>>30", "!(a-4<41&&a-8>=28)",
	}
	vm := goja.New()
	for _, src := range exprs {
		e := parseExpr(t, src)
		for a := range int64(selectorLimit) {
			vm.Set("a", a)
			v, err := vm.RunString("!!(" + src + ")")
			if err != nil {
				t.Fatal(err)
			}
			want := triFalse
			if v.ToBoolean() {
				want = triTrue
			}
			if got := evalTruth(e, evalEnv{vars: map[string]int64{"a": a}}); got != want {
				t.Fatalf("evalTruth(%s) with a=%d = %v, want %v", src, a, got, want)
			}
		}
	}
}

// TestEvalTruth_Undecided checks a guard that calls into the player is false
// when its integer part already is, and undecided otherwise.
func TestEvalTruth_Undecided(t *testing.T) {
	cases := []struct {
		src  string
		a    int64
		want tri
	}{
		{"a>20&&f(a)", 5, triFalse},
		{"a>20&&f(a)", 25, triUnknown},
		{"a>20||f(a)", 25, triTrue},
		{"a>20||f(a)", 5, triUnknown},
		{"!(a>20&&f(a))", 5, triTrue},
		{"f(a)", 5, triUnknown},
		{"b>1", 5, triUnknown},
	}
	for _, tc := range cases {
		if got := evalTruth(parseExpr(t, tc.src), evalEnv{vars: map[string]int64{"a": tc.a}}); got != tc.want {
			t.Errorf("evalTruth(%s) with a=%d = %v, want %v", tc.src, tc.a, got, tc.want)
		}
	}
}

// TestWalk checks the walker descends into the syntax players are written in:
// every snippet holds the identifier mark exactly once.
func TestWalk(t *testing.T) {
	snippets := []string{
		"x=[1,mark]", "x={k:mark}", "x={mark}", "x={...mark}", "x={[mark]:1}", "x=a?b:mark",
		"x=a?.[mark]", "x=a?.b(mark)", "x=new A(1,mark)", "x=(1,mark)", "x=`a${mark}b`", "x=-mark",
		"x=a[mark]", "x=function(a=mark){}", "x=function(){return mark}", "x=(a)=>mark", "x=(a)=>{mark}",
		"x=class{m(){mark}}", "x=class extends mark{}",
		"x=async function(){await mark}", "x=function*(){yield mark}",
		"if(a){}else{mark}", "for(var i=0;i<mark;i++){}", "for(var k in mark){}", "for(const v of a){mark}",
		"do{mark}while(a)", "switch(a){case 1:mark}", "l:{mark}", "throw mark",
		"try{}catch(e){mark}", "try{}finally{mark}", "var a=mark", "let [a=mark]=b", "let {a=mark}=b",
		"function f(){mark}", "class C{m(){mark}}",
	}
	for _, src := range snippets {
		prog, err := parser.ParseFile(nil, "", src, 0)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		found := 0
		for _, st := range prog.Body {
			walk(st, func(n ast.Node) bool {
				if id, ok := n.(*ast.Identifier); ok && id.Name.String() == "mark" {
					found++
				}
				return true
			})
		}
		if found != 1 {
			t.Errorf("walk found mark %d times in %q, want 1", found, src)
		}
	}
}
