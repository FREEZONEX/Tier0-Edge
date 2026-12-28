package streamexec

import (
	"testing"

	"github.com/dop251/goja/ast"
	"github.com/stretchr/testify/require"
)

func TestStatelessASTHelpersRejectTypedNilNodes(t *testing.T) {
	h := &statelessHandler{values: map[string]bool{}, outputs: map[string]bool{}, deferred: map[string]bool{}, inputAliases: map[string]bool{}}
	cases := []struct {
		name string
		call func()
	}{
		{"statelessPath", func() { statelessPath((*ast.DotExpression)(nil), "root") }},
		{"statelessFunction", func() { statelessFunction((*ast.FunctionLiteral)(nil)) }},
		{"statelessEntryOptions", func() { statelessEntryOptions((*ast.ObjectLiteral)(nil), nil, nil) }},
		{"statelessLiteral", func() { statelessLiteral((*ast.ArrayLiteral)(nil)) }},
		{"statelessKey", func() { statelessKey((*ast.Identifier)(nil)) }},
		{"statement", func() { h.statement((*ast.BlockStatement)(nil)) }},
		{"write", func() { h.write((*ast.CallExpression)(nil)) }},
		{"inputRecordKey", func() { h.inputRecordKey((*ast.ObjectLiteral)(nil)) }},
		{"expression", func() { h.expression((*ast.Identifier)(nil)) }},
		{"statelessOPCUAOutputs", func() { statelessOPCUAOutputs((*ast.ArrayLiteral)(nil), "api") }},
		{"statelessOPCUARoute", func() { statelessOPCUARoute(nil, "ctx") }},
		{"statelessOPCUARoute typed nil", func() {
			require.False(t, statelessOPCUARoute([]ast.Statement{(*ast.LexicalDeclaration)(nil), (*ast.IfStatement)(nil)}, "ctx"))
		}},
		{"bracket typed nil literal", func() {
			h.contextName = "ctx"
			call := &ast.CallExpression{
				Callee: &ast.DotExpression{
					Left:       &ast.DotExpression{Left: &ast.Identifier{Name: "ctx"}, Identifier: ast.Identifier{Name: "resourceRef"}},
					Identifier: ast.Identifier{Name: "split"},
				},
				ArgumentList: []ast.Expression{(*ast.StringLiteral)(nil)},
			}
			require.False(t, h.expression(&ast.BracketExpression{Left: call, Member: (*ast.NumberLiteral)(nil)}))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, tc.call)
		})
	}
}
