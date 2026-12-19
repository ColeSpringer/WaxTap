package resolver

import "github.com/dop251/goja/ast"

// walk visits n and its descendants depth-first. visit is called for every
// node; returning false skips that node's children. goja's ast package ships no
// walker, so this covers the node types its parser produces.
func walk(n ast.Node, visit func(ast.Node) bool) {
	if n == nil || !visit(n) {
		return
	}
	exprs := func(list []ast.Expression) {
		for _, e := range list {
			if e != nil {
				walk(e, visit)
			}
		}
	}
	expr := func(e ast.Expression) {
		if e != nil {
			walk(e, visit)
		}
	}
	stmt := func(s ast.Statement) {
		if s != nil {
			walk(s, visit)
		}
	}
	stmts := func(list []ast.Statement) {
		for _, s := range list {
			stmt(s)
		}
	}
	block := func(b *ast.BlockStatement) {
		if b != nil {
			walk(b, visit)
		}
	}
	bindings := func(list []*ast.Binding) {
		for _, b := range list {
			if b != nil {
				walk(b, visit)
			}
		}
	}
	params := func(pl *ast.ParameterList) {
		if pl != nil {
			bindings(pl.List)
			expr(pl.Rest)
		}
	}
	props := func(list []ast.Property) {
		for _, p := range list {
			if p != nil {
				walk(p, visit)
			}
		}
	}

	switch v := n.(type) {
	// Expressions.
	case *ast.ArrayLiteral:
		exprs(v.Value)
	case *ast.ArrayPattern:
		exprs(v.Elements)
		expr(v.Rest)
	case *ast.AssignExpression:
		expr(v.Left)
		expr(v.Right)
	case *ast.AwaitExpression:
		expr(v.Argument)
	case *ast.BinaryExpression:
		expr(v.Left)
		expr(v.Right)
	case *ast.Binding:
		if v.Target != nil {
			walk(v.Target, visit)
		}
		expr(v.Initializer)
	case *ast.BracketExpression:
		expr(v.Left)
		expr(v.Member)
	case *ast.CallExpression:
		expr(v.Callee)
		exprs(v.ArgumentList)
	case *ast.ConditionalExpression:
		expr(v.Test)
		expr(v.Consequent)
		expr(v.Alternate)
	case *ast.DotExpression:
		expr(v.Left)
	case *ast.PrivateDotExpression:
		expr(v.Left)
	case *ast.OptionalChain:
		expr(v.Expression)
	case *ast.Optional:
		expr(v.Expression)
	case *ast.FunctionLiteral:
		params(v.ParameterList)
		block(v.Body)
	case *ast.ArrowFunctionLiteral:
		params(v.ParameterList)
		if v.Body != nil {
			walk(v.Body, visit)
		}
	case *ast.ExpressionBody:
		expr(v.Expression)
	case *ast.ClassLiteral:
		expr(v.SuperClass)
		for _, el := range v.Body {
			if el != nil {
				walk(el, visit)
			}
		}
	case *ast.FieldDefinition:
		expr(v.Key)
		expr(v.Initializer)
	case *ast.MethodDefinition:
		expr(v.Key)
		if v.Body != nil {
			walk(v.Body, visit)
		}
	case *ast.ClassStaticBlock:
		block(v.Block)
	case *ast.NewExpression:
		expr(v.Callee)
		exprs(v.ArgumentList)
	case *ast.ObjectLiteral:
		props(v.Value)
	case *ast.ObjectPattern:
		props(v.Properties)
		expr(v.Rest)
	case *ast.PropertyShort:
		walk(&v.Name, visit) // {a} reads the variable a
		expr(v.Initializer)
	case *ast.PropertyKeyed:
		expr(v.Key)
		expr(v.Value)
	case *ast.SpreadElement:
		expr(v.Expression)
	case *ast.SequenceExpression:
		exprs(v.Sequence)
	case *ast.TemplateLiteral:
		expr(v.Tag)
		exprs(v.Expressions)
	case *ast.UnaryExpression:
		expr(v.Operand)
	case *ast.YieldExpression:
		expr(v.Argument)

	// Statements.
	case *ast.BlockStatement:
		stmts(v.List)
	case *ast.CaseStatement:
		expr(v.Test)
		stmts(v.Consequent)
	case *ast.CatchStatement:
		if v.Parameter != nil {
			walk(v.Parameter, visit)
		}
		block(v.Body)
	case *ast.DoWhileStatement:
		expr(v.Test)
		stmt(v.Body)
	case *ast.ExpressionStatement:
		expr(v.Expression)
	case *ast.ForInStatement:
		if v.Into != nil {
			walk(v.Into, visit)
		}
		expr(v.Source)
		stmt(v.Body)
	case *ast.ForOfStatement:
		if v.Into != nil {
			walk(v.Into, visit)
		}
		expr(v.Source)
		stmt(v.Body)
	case *ast.ForStatement:
		if v.Initializer != nil {
			walk(v.Initializer, visit)
		}
		expr(v.Update)
		expr(v.Test)
		stmt(v.Body)
	case *ast.ForLoopInitializerExpression:
		expr(v.Expression)
	case *ast.ForLoopInitializerVarDeclList:
		bindings(v.List)
	case *ast.ForLoopInitializerLexicalDecl:
		bindings(v.LexicalDeclaration.List)
	case *ast.ForIntoVar:
		if v.Binding != nil {
			walk(v.Binding, visit)
		}
	case *ast.ForDeclaration:
		if v.Target != nil {
			walk(v.Target, visit)
		}
	case *ast.ForIntoExpression:
		expr(v.Expression)
	case *ast.IfStatement:
		expr(v.Test)
		stmt(v.Consequent)
		stmt(v.Alternate)
	case *ast.LabelledStatement:
		stmt(v.Statement)
	case *ast.ReturnStatement:
		expr(v.Argument)
	case *ast.SwitchStatement:
		expr(v.Discriminant)
		for _, c := range v.Body {
			if c != nil {
				walk(c, visit)
			}
		}
	case *ast.ThrowStatement:
		expr(v.Argument)
	case *ast.TryStatement:
		block(v.Body)
		if v.Catch != nil {
			walk(v.Catch, visit)
		}
		block(v.Finally)
	case *ast.VariableStatement:
		bindings(v.List)
	case *ast.LexicalDeclaration:
		bindings(v.List)
	case *ast.WhileStatement:
		expr(v.Test)
		stmt(v.Body)
	case *ast.WithStatement:
		expr(v.Object)
		stmt(v.Body)
	case *ast.FunctionDeclaration:
		if v.Function != nil {
			walk(v.Function, visit)
		}
	case *ast.ClassDeclaration:
		if v.Class != nil {
			walk(v.Class, visit)
		}
	}
}
