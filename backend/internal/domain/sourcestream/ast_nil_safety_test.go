package sourcestream

import (
	"fmt"
	"testing"

	"github.com/dop251/goja/ast"
	"github.com/stretchr/testify/require"
)

func TestProgramWritesOnlyLegalSyntaxMatrix(t *testing.T) {
	const template = `module.exports = api => {
  const source = api.sources.use("mqtt")
  const output = api.uns.use({collectionId: "perf", access: "write"})
  api.stream.onMessage({id: "collect", source, resourceRefs: ["mqtt:telemetry/value"]}, async ctx => {
    %s
  })
}`
	for name, body := range map[string]string{
		"if else":               `if (ctx.input.value) { await output.write({recordId:"x",sample:{value:1}}) } else { await output.write({recordId:"y",sample:{value:2}}) }`,
		"for":                   `for (let i=0; i<2; i++) { await output.write({recordId:String(i),sample:{value:i}}) }`,
		"for in":                `for (const key in ctx.input) { await output.write({recordId:key,sample:{value:ctx.input[key]}}) }`,
		"for of":                `for (const value of ctx.input.values) { await output.write({recordId:"x",sample:{value}}) }`,
		"while":                 `while (false) { await output.write({recordId:"x",sample:{value:1}}) }`,
		"do while":              `do { await output.write({recordId:"x",sample:{value:1}}) } while (false)`,
		"switch":                `switch (ctx.input.value) { case 1: await output.write({recordId:"x",sample:{value:1}}); break; default: await output.write({recordId:"y",sample:{value:2}}) }`,
		"try catch finally":     `try { await output.write({recordId:"x",sample:{value:1}}) } catch (err) { await output.write({recordId:"e",sample:{value:String(err)}}) } finally { await output.write({recordId:"f",sample:{value:2}}) }`,
		"function":              `function write(value) { return output.write({recordId:"x",sample:{value}}) } await write(ctx.input.value)`,
		"arrow":                 `const write = value => output.write({recordId:"x",sample:{value}}); await write(ctx.input.value)`,
		"array object template": `const values = [ctx.input.value, 2]; await output.write({recordId:` + "`sample-${values[0]}`" + `,sample:{value:values[1]}})`,
		"constructor":           `const value = new Number(ctx.input.value); await output.write({recordId:"x",sample:{value:value.valueOf()}})`,
		"optional":              `await output.write({recordId:"x",sample:{value:ctx.input?.value}})`,
		"label":                 `outer: for (let i=0; i<2; i++) { if (i === 1) break outer; await output.write({recordId:String(i),sample:{value:i}}) }`,
	} {
		t.Run(name, func(t *testing.T) {
			got := programWritesOnly(fmt.Sprintf(template, body))
			// Number is intentionally outside the constructor allowlist.
			require.Equal(t, name != "constructor", got)
			require.NotPanics(t, func() { programWritesOnly(fmt.Sprintf(template, body)) })
		})
	}
}

func TestASTHelpersRejectTypedNilNodes(t *testing.T) {
	a := &programAnalysis{}
	cases := []struct {
		name string
		call func()
	}{
		{"isExportAssignment", func() { isExportAssignment((*ast.ExpressionStatement)(nil)) }},
		{"exportFunction", func() { a.exportFunction(&ast.Program{Body: []ast.Statement{(*ast.ExpressionStatement)(nil)}}) }},
		{"bind", func() { a.bind([]*ast.Binding{nil}) }},
		{"declarations", func() { a.declarations([]*ast.Binding{nil}) }},
		{"bindingTarget", func() { a.bindingTarget((*ast.Identifier)(nil)) }},
		{"blockFunction", func() { blockFunction((*ast.FunctionLiteral)(nil)) }},
		{"calleePath", func() { calleePath((*ast.DotExpression)(nil)) }},
		{"constructor", func() { a.constructor((*ast.Identifier)(nil)) }},
		{"callee", func() { a.callee((*ast.Identifier)(nil)) }},
		{"forInitializer", func() { a.forInitializer((*ast.ForLoopInitializerExpression)(nil)) }},
		{"forInto", func() { a.forInto((*ast.ForIntoExpression)(nil)) }},
		{"apiCall", func() { a.apiCall((*ast.CallExpression)(nil), "sources", "use") }},
		{"call", func() { a.call((*ast.CallExpression)(nil)) }},
		{"arrow", func() {
			a.arrow(&ast.ArrowFunctionLiteral{ParameterList: &ast.ParameterList{}, Body: (*ast.BlockStatement)(nil)})
		}},
		{"statement", func() { a.statement((*ast.BlockStatement)(nil)) }},
		{"statement switch clause", func() {
			a.statement(&ast.SwitchStatement{Discriminant: &ast.Identifier{}, Body: []*ast.CaseStatement{nil}})
		}},
		{"expression", func() { a.expression((*ast.Identifier)(nil)) }},
		{"expression property", func() { a.expression(&ast.ObjectLiteral{Value: []ast.Property{(*ast.PropertyKeyed)(nil)}}) }},
		{"walkProgram", func() { walkProgram((*ast.BlockStatement)(nil), func(ast.Node) {}) }},
		{"walkProgram binding", func() { walkProgram(&ast.LexicalDeclaration{List: []*ast.Binding{nil}}, func(ast.Node) {}) }},
		{"walkProgram property", func() {
			walkProgram(&ast.ObjectLiteral{Value: []ast.Property{(*ast.PropertyKeyed)(nil)}}, func(ast.Node) {})
		}},
		{"walkProgram switch clause", func() { walkProgram(&ast.SwitchStatement{Body: []*ast.CaseStatement{nil}}, func(ast.Node) {}) }},
		{"walkProgram arrow body", func() { walkProgram(&ast.ArrowFunctionLiteral{Body: (*ast.ExpressionBody)(nil)}, func(ast.Node) {}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, tc.call)
		})
	}
}
