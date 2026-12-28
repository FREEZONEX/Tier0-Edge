package sourcestream

import (
	"errors"
	"reflect"
	"slices"
	"sort"
	"strconv"

	"backend/internal/streamexec"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
)

// ErrBatchUnsupported marks a window whose program produced writes the batch
// commit cannot group. The caller replays the members through the ordinary
// per-input path. Eligibility analysis guarantees such programs have no host
// side effects, so replaying them is safe.
var ErrBatchUnsupported = errors.New("SourceStream.batchUnsupported")

// IsBatchableSourcePlan reports whether one source-event entry can use the
// windowed batch path without any program-specific template. Besides the frozen
// entry/manifest invariants, the program must only declare its Source and output
// Collections and write through them. Any host call keeps the plan on the
// ordinary per-message path.
func IsBatchableSourcePlan(p ExecutionPlan) bool {
	if p.Candidate || p.StreamID <= 0 || p.VersionID <= 0 || p.Entry == nil || p.Manifest == nil || p.EntryID == "" {
		return false
	}
	m := *p.Manifest
	if len(m.Entries) != 1 || m.Entries[0].Kind != "source-event" || m.Entries[0].Request != nil ||
		len(m.Sources) != 1 || len(m.Topics) == 0 || p.SourceID <= 0 || p.SourceRevision <= 0 ||
		p.Entry.ID != m.Entries[0].ID || p.Entry.Kind != m.Entries[0].Kind || p.Entry.SourceID != m.Entries[0].SourceID ||
		!sameStrings(p.Entry.ResourceRefs, m.Entries[0].ResourceRefs) {
		return false
	}
	for _, topic := range m.Topics {
		if topic.CollectionID == "" || topic.Access != "write" || topic.Location != "" || topic.TopicID != "" {
			return false
		}
	}
	def := p.Definition
	bindings := def.programBindings()
	if !def.IsCompleteProgram() || len(def.Script.Code) == 0 || len(def.Script.Code) > streamexec.MaxCodeBytes ||
		len(bindings) != 1 || def.validateProgramBindings() != nil {
		return false
	}
	b := bindings[0]
	if b.SourceID == "" || strconv.FormatInt(p.SourceID, 10) != b.SourceID || b.ConfigRevision != p.SourceRevision ||
		len(b.Resources) == 0 || m.Sources[0].ID != b.SourceID || !sameStrings(m.Sources[0].Resources, b.Resources) ||
		len(p.Entry.ResourceRefs) == 0 {
		return false
	}
	return programWritesOnly(def.Script.Code)
}

// BatchCollectorInputBudget keeps the verified tags fan-out budget and grants
// every other write-only program one Sample-window worth of inputs.
func BatchCollectorInputBudget(plan ExecutionPlan) int {
	if limit := StandardCollectorMaxInputs(plan); limit > 0 {
		return limit
	}
	if IsBatchableSourcePlan(plan) || isDeferredMQTTPotentialPlan(plan) {
		return MaxRawSampleWindowSize
	}
	return 0
}

// programWritesOnly accepts a program whose only external effects are writes to
// the Collections it declared. Method calls on ordinary values stay allowed
// (string/array/JSON helpers); calls rooted at the Source or the Stream host API
// do not.
func programWritesOnly(code string) bool {
	program, err := parser.ParseFile(nil, "program.js", code, 0)
	if err != nil {
		return false
	}
	analysis := &programAnalysis{sources: map[string]bool{}, outputs: map[string]bool{}}
	body, ok := analysis.exportFunction(program)
	if !ok {
		return false
	}
	analysis.collectHandles(program)
	for _, statement := range program.Body {
		if isExportAssignment(statement) {
			continue
		}
		if !analysis.statement(statement) {
			return false
		}
	}
	for _, statement := range body.List {
		if !analysis.statement(statement) {
			return false
		}
	}
	return true
}

type programAnalysis struct {
	api     string
	sources map[string]bool
	outputs map[string]bool
}

func isExportAssignment(statement ast.Statement) bool {
	if isNilASTNode(statement) {
		return false
	}
	expression, ok := statement.(*ast.ExpressionStatement)
	if !ok || expression == nil {
		return false
	}
	assignment, ok := expression.Expression.(*ast.AssignExpression)
	if !ok || assignment == nil || assignment.Operator != token.ASSIGN {
		return false
	}
	exports, ok := assignment.Left.(*ast.DotExpression)
	if !ok || exports == nil || exports.Identifier.Name.String() != "exports" {
		return false
	}
	module, ok := exports.Left.(*ast.Identifier)
	return ok && module != nil && module.Name.String() == "module"
}

// exportFunction verifies module.exports = function (api) {...} and records the
// API parameter name. Anything else is not a complete program.
func (a *programAnalysis) exportFunction(program *ast.Program) (*ast.BlockStatement, bool) {
	if program == nil {
		return nil, false
	}
	for _, statement := range program.Body {
		if isNilASTNode(statement) {
			continue
		}
		expression, ok := statement.(*ast.ExpressionStatement)
		if !ok || expression == nil {
			continue
		}
		assignment, ok := expression.Expression.(*ast.AssignExpression)
		if !ok || assignment == nil || assignment.Operator != token.ASSIGN {
			continue
		}
		exports, ok := assignment.Left.(*ast.DotExpression)
		if !ok || exports == nil || exports.Identifier.Name.String() != "exports" {
			continue
		}
		module, ok := exports.Left.(*ast.Identifier)
		if !ok || module == nil || module.Name.String() != "module" {
			continue
		}
		params, body, ok := blockFunction(assignment.Right)
		if !ok || len(params) != 1 || hostDeniedIdentifier(params[0]) {
			return nil, false
		}
		a.api = params[0]
		return body, true
	}
	return nil, false
}

// collectHandles finds the binding names for api.sources.use and api.uns.use.
// A handle bound to anything else stays unknown and fails later checks.
func (a *programAnalysis) collectHandles(program *ast.Program) {
	walkProgram(program, func(node ast.Node) {
		switch item := node.(type) {
		case *ast.LexicalDeclaration:
			a.bind(item.List)
		case *ast.VariableStatement:
			a.bind(item.List)
		}
	})
}

func (a *programAnalysis) bind(list []*ast.Binding) {
	for _, binding := range list {
		if binding == nil || isNilASTNode(binding.Target) || binding.Initializer == nil {
			continue
		}
		name, ok := binding.Target.(*ast.Identifier)
		if !ok || name == nil {
			continue
		}
		call, ok := binding.Initializer.(*ast.CallExpression)
		if !ok || call == nil {
			continue
		}
		switch {
		case a.apiCall(call, "sources", "use"):
			a.sources[name.Name.String()] = true
		case a.apiCall(call, "uns", "use"):
			a.outputs[name.Name.String()] = true
		}
	}
}

func (a *programAnalysis) apiCall(call *ast.CallExpression, namespace, method string) bool {
	if call == nil {
		return false
	}
	root, path, ok := calleePath(call.Callee)
	return ok && root == a.api && len(path) == 2 && path[0] == namespace && path[1] == method
}

func (a *programAnalysis) statement(statement ast.Statement) bool {
	if isNilASTNode(statement) {
		return true
	}
	switch item := statement.(type) {
	case *ast.EmptyStatement, *ast.BranchStatement, *ast.DebuggerStatement:
		return true
	case *ast.ExpressionStatement:
		return a.expression(item.Expression)
	case *ast.LexicalDeclaration:
		return a.declarations(item.List)
	case *ast.VariableStatement:
		return a.declarations(item.List)
	case *ast.ReturnStatement:
		return item.Argument == nil || a.expression(item.Argument)
	case *ast.ThrowStatement:
		return a.expression(item.Argument)
	case *ast.BlockStatement:
		for _, nested := range item.List {
			if !a.statement(nested) {
				return false
			}
		}
		return true
	case *ast.IfStatement:
		return a.expression(item.Test) && a.statement(item.Consequent) && a.statement(item.Alternate)
	case *ast.WhileStatement:
		return a.expression(item.Test) && a.statement(item.Body)
	case *ast.DoWhileStatement:
		return a.expression(item.Test) && a.statement(item.Body)
	case *ast.ForStatement:
		if item.Initializer != nil && !a.forInitializer(item.Initializer) {
			return false
		}
		return (item.Test == nil || a.expression(item.Test)) && (item.Update == nil || a.expression(item.Update)) && a.statement(item.Body)
	case *ast.ForInStatement:
		return a.forInto(item.Into) && a.expression(item.Source) && a.statement(item.Body)
	case *ast.ForOfStatement:
		return a.forInto(item.Into) && a.expression(item.Source) && a.statement(item.Body)
	case *ast.SwitchStatement:
		if !a.expression(item.Discriminant) {
			return false
		}
		for _, clause := range item.Body {
			if clause == nil {
				return false
			}
			if clause.Test != nil && !a.expression(clause.Test) {
				return false
			}
			for _, nested := range clause.Consequent {
				if !a.statement(nested) {
					return false
				}
			}
		}
		return true
	case *ast.TryStatement:
		if !a.statement(item.Body) {
			return false
		}
		if item.Catch != nil && !a.statement(item.Catch.Body) {
			return false
		}
		return a.statement(item.Finally)
	case *ast.FunctionDeclaration:
		return a.function(item.Function)
	case *ast.LabelledStatement:
		return a.statement(item.Statement)
	default:
		return false
	}
}

func (a *programAnalysis) declarations(list []*ast.Binding) bool {
	for _, binding := range list {
		if binding == nil {
			return false
		}
		if !a.bindingTarget(binding.Target) {
			return false
		}
		if binding.Initializer != nil && !a.expression(binding.Initializer) {
			return false
		}
	}
	return true
}

func (a *programAnalysis) bindingTarget(target ast.BindingTarget) bool {
	if isNilASTNode(target) {
		return false
	}
	if name, ok := target.(*ast.Identifier); ok {
		return name != nil && name.Name.String() != a.api && !hostDeniedIdentifier(name.Name.String())
	}
	return true
}

func (a *programAnalysis) forInitializer(initializer ast.ForLoopInitializer) bool {
	if isNilASTNode(initializer) {
		return false
	}
	switch item := initializer.(type) {
	case *ast.ForLoopInitializerExpression:
		return item != nil && a.expression(item.Expression)
	case *ast.ForLoopInitializerLexicalDecl:
		return item != nil && a.declarations(item.LexicalDeclaration.List)
	case *ast.ForLoopInitializerVarDeclList:
		return item != nil && a.declarations(item.List)
	default:
		return false
	}
}

func (a *programAnalysis) forInto(into ast.ForInto) bool {
	if isNilASTNode(into) {
		return false
	}
	switch item := into.(type) {
	case *ast.ForIntoExpression:
		return item != nil && a.expression(item.Expression)
	case *ast.ForIntoVar:
		return item != nil && item.Binding != nil && a.bindingTarget(item.Binding.Target) && (item.Binding.Initializer == nil || a.expression(item.Binding.Initializer))
	case *ast.ForDeclaration:
		return item != nil && a.bindingTarget(item.Target)
	default:
		return false
	}
}

func (a *programAnalysis) expression(expression ast.Expression) bool {
	if isNilASTNode(expression) {
		return false
	}
	switch item := expression.(type) {
	case *ast.Identifier:
		name := item.Name.String()
		return name != a.api && !hostDeniedIdentifier(name)
	case *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral, *ast.RegExpLiteral, *ast.ThisExpression:
		return true
	case *ast.ArrayLiteral:
		for _, value := range item.Value {
			if !a.expression(value) {
				return false
			}
		}
		return true
	case *ast.ObjectLiteral:
		for _, property := range item.Value {
			switch entry := property.(type) {
			case *ast.PropertyShort:
				if entry == nil {
					return false
				}
				if entry.Name.Name.String() == a.api || hostDeniedIdentifier(entry.Name.Name.String()) {
					return false
				}
				if entry.Initializer != nil && !a.expression(entry.Initializer) {
					return false
				}
			case *ast.PropertyKeyed:
				if entry == nil {
					return false
				}
				if entry.Computed && !a.expression(entry.Key) {
					return false
				}
				if !a.expression(entry.Value) {
					return false
				}
			default:
				return false
			}
		}
		return true
	case *ast.OptionalChain:
		return a.expression(item.Expression)
	case *ast.Optional:
		return a.expression(item.Expression)
	case *ast.DotExpression:
		return a.expression(item.Left)
	case *ast.BracketExpression:
		return a.expression(item.Left) && a.expression(item.Member)
	case *ast.BinaryExpression:
		return a.expression(item.Left) && a.expression(item.Right)
	case *ast.AssignExpression:
		return a.expression(item.Left) && a.expression(item.Right)
	case *ast.AwaitExpression:
		return a.expression(item.Argument)
	case *ast.UnaryExpression:
		return item.Operator != token.DELETE && a.expression(item.Operand)
	case *ast.ConditionalExpression:
		return a.expression(item.Test) && a.expression(item.Consequent) && a.expression(item.Alternate)
	case *ast.CallExpression:
		return a.call(item)
	case *ast.NewExpression:
		return a.constructor(item.Callee) && a.arguments(item.ArgumentList)
	case *ast.FunctionLiteral:
		return a.function(item)
	case *ast.ArrowFunctionLiteral:
		return a.arrow(item)
	case *ast.TemplateLiteral:
		return (item.Tag == nil || a.expression(item.Tag)) && a.arguments(item.Expressions)
	case *ast.ArrayPattern, *ast.ObjectPattern:
		return true
	default:
		return false
	}
}

var allowedConstructors = map[string]bool{
	"Array": true, "Object": true, "Map": true, "Set": true, "Error": true, "TypeError": true, "RangeError": true,
	"ArrayBuffer": true, "DataView": true, "Uint8Array": true, "Int8Array": true, "Uint16Array": true,
	"Int16Array": true, "Uint32Array": true, "Int32Array": true, "Float32Array": true, "Float64Array": true,
}

func (a *programAnalysis) constructor(callee ast.Expression) bool {
	if isNilASTNode(callee) {
		return false
	}
	name, ok := callee.(*ast.Identifier)
	return ok && name != nil && allowedConstructors[name.Name.String()]
}

func (a *programAnalysis) arguments(list []ast.Expression) bool {
	for _, argument := range list {
		if !a.expression(argument) {
			return false
		}
	}
	return true
}

func (a *programAnalysis) function(fn *ast.FunctionLiteral) bool {
	if fn == nil || fn.Body == nil || fn.ParameterList == nil || fn.ParameterList.Rest != nil {
		return false
	}
	for _, binding := range fn.ParameterList.List {
		if binding == nil || !a.bindingTarget(binding.Target) || (binding.Initializer != nil && !a.expression(binding.Initializer)) {
			return false
		}
	}
	for _, statement := range fn.Body.List {
		if !a.statement(statement) {
			return false
		}
	}
	return true
}

func (a *programAnalysis) arrow(fn *ast.ArrowFunctionLiteral) bool {
	if fn == nil || fn.ParameterList == nil || fn.ParameterList.Rest != nil {
		return false
	}
	for _, binding := range fn.ParameterList.List {
		if binding == nil || !a.bindingTarget(binding.Target) || (binding.Initializer != nil && !a.expression(binding.Initializer)) {
			return false
		}
	}
	switch body := fn.Body.(type) {
	case *ast.BlockStatement:
		if body == nil {
			return false
		}
		for _, statement := range body.List {
			if !a.statement(statement) {
				return false
			}
		}
		return true
	case *ast.ExpressionBody:
		return body != nil && a.expression(body.Expression)
	default:
		return false
	}
}

func (a *programAnalysis) call(call *ast.CallExpression) bool {
	return call != nil && a.callee(call.Callee) && a.arguments(call.ArgumentList)
}

func (a *programAnalysis) callee(callee ast.Expression) bool {
	if isNilASTNode(callee) {
		return false
	}
	switch item := callee.(type) {
	case *ast.Identifier:
		if item == nil {
			return false
		}
		name := item.Name.String()
		return name != a.api && !hostDeniedIdentifier(name)
	case *ast.DotExpression:
		if item == nil {
			return false
		}
		root, path, ok := calleePath(item)
		if !ok {
			return false
		}
		switch {
		case root == a.api:
			return len(path) == 2 && ((path[0] == "sources" && path[1] == "use") ||
				(path[0] == "uns" && path[1] == "use") || (path[0] == "stream" && path[1] == "onMessage"))
		case a.sources[root]:
			return false
		case a.outputs[root]:
			return len(path) == 1 && path[0] == "write"
		default:
			return !hostDeniedIdentifier(root)
		}
	case *ast.BracketExpression:
		if item == nil {
			return false
		}
		root, _, ok := calleePath(item.Left)
		return ok && root != a.api && !a.sources[root] && !a.outputs[root] && !hostDeniedIdentifier(root)
	case *ast.FunctionLiteral:
		return a.function(item)
	case *ast.ArrowFunctionLiteral:
		return a.arrow(item)
	default:
		return false
	}
}

func calleePath(expression ast.Expression) (string, []string, bool) {
	if isNilASTNode(expression) {
		return "", nil, false
	}
	path := []string{}
	current := expression
	for {
		dot, ok := current.(*ast.DotExpression)
		if !ok {
			break
		}
		if dot == nil {
			return "", nil, false
		}
		path = append([]string{dot.Identifier.Name.String()}, path...)
		current = dot.Left
	}
	root, ok := current.(*ast.Identifier)
	if !ok || root == nil {
		return "", nil, false
	}
	return root.Name.String(), path, true
}

// hostDenied names globals that reach I/O, timers, evaluation or the process.
// JSON, Date, console and Math stay available: each member still runs once, so
// they change no observable effect relative to the per-message path.
var hostDenied = map[string]bool{
	"require": true, "eval": true, "Function": true, "process": true, "globalThis": true,
	"setTimeout": true, "setInterval": true, "setImmediate": true, "queueMicrotask": true,
	"fetch": true, "XMLHttpRequest": true, "WebSocket": true, "WebAssembly": true,
	"module": true, "exports": true, "arguments": true,
}

func hostDeniedIdentifier(name string) bool { return hostDenied[name] }

func sameStrings(left, right []string) bool {
	a, b := slices.Clone(left), slices.Clone(right)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func blockFunction(expression ast.Expression) ([]string, *ast.BlockStatement, bool) {
	if isNilASTNode(expression) {
		return nil, nil, false
	}
	var params *ast.ParameterList
	var body *ast.BlockStatement
	switch item := expression.(type) {
	case *ast.FunctionLiteral:
		if item == nil {
			return nil, nil, false
		}
		params, body = item.ParameterList, item.Body
	case *ast.ArrowFunctionLiteral:
		if item == nil {
			return nil, nil, false
		}
		params = item.ParameterList
		if block, ok := item.Body.(*ast.BlockStatement); ok {
			body = block
		}
	}
	if params == nil || body == nil || params.Rest != nil {
		return nil, nil, false
	}
	names := make([]string, 0, len(params.List))
	for _, binding := range params.List {
		if binding == nil {
			return nil, nil, false
		}
		name, ok := binding.Target.(*ast.Identifier)
		if !ok || name == nil || binding.Initializer != nil {
			return nil, nil, false
		}
		names = append(names, name.Name.String())
	}
	return names, body, true
}

func isNilASTNode(node any) bool {
	if node == nil {
		return true
	}
	value := reflect.ValueOf(node)
	return value.Kind() == reflect.Ptr && value.IsNil()
}

// walkProgram visits the declaration nodes that can bind a handle. Only the
// statement forms that carry declarations or nested bodies are traversed.
func walkProgram(node ast.Node, visit func(ast.Node)) {
	if isNilASTNode(node) {
		return
	}
	switch item := node.(type) {
	case *ast.Program:
		for _, statement := range item.Body {
			walkProgram(statement, visit)
		}
	case *ast.BlockStatement:
		for _, statement := range item.List {
			walkProgram(statement, visit)
		}
	case *ast.ExpressionStatement:
		walkProgram(item.Expression, visit)
	case *ast.AssignExpression:
		walkProgram(item.Left, visit)
		walkProgram(item.Right, visit)
	case *ast.LexicalDeclaration:
		visit(item)
		for _, binding := range item.List {
			if binding != nil {
				walkProgram(binding.Initializer, visit)
			}
		}
	case *ast.VariableStatement:
		visit(item)
		for _, binding := range item.List {
			if binding != nil {
				walkProgram(binding.Initializer, visit)
			}
		}
	case *ast.CallExpression:
		walkProgram(item.Callee, visit)
		for _, argument := range item.ArgumentList {
			walkProgram(argument, visit)
		}
	case *ast.DotExpression:
		walkProgram(item.Left, visit)
	case *ast.BinaryExpression:
		walkProgram(item.Left, visit)
		walkProgram(item.Right, visit)
	case *ast.UnaryExpression:
		walkProgram(item.Operand, visit)
	case *ast.ConditionalExpression:
		walkProgram(item.Test, visit)
		walkProgram(item.Consequent, visit)
		walkProgram(item.Alternate, visit)
	case *ast.IfStatement:
		walkProgram(item.Test, visit)
		walkProgram(item.Consequent, visit)
		walkProgram(item.Alternate, visit)
	case *ast.ForStatement:
		walkProgram(item.Body, visit)
	case *ast.ForInStatement:
		walkProgram(item.Body, visit)
		walkProgram(item.Source, visit)
	case *ast.ForOfStatement:
		walkProgram(item.Body, visit)
		walkProgram(item.Source, visit)
	case *ast.WhileStatement:
		walkProgram(item.Test, visit)
		walkProgram(item.Body, visit)
	case *ast.DoWhileStatement:
		walkProgram(item.Test, visit)
		walkProgram(item.Body, visit)
	case *ast.ReturnStatement:
		walkProgram(item.Argument, visit)
	case *ast.ThrowStatement:
		walkProgram(item.Argument, visit)
	case *ast.FunctionLiteral:
		walkProgram(item.Body, visit)
	case *ast.ArrowFunctionLiteral:
		switch body := item.Body.(type) {
		case *ast.BlockStatement:
			walkProgram(body, visit)
		case *ast.ExpressionBody:
			if body != nil {
				walkProgram(body.Expression, visit)
			}
		}
	case *ast.ArrayLiteral:
		for _, value := range item.Value {
			walkProgram(value, visit)
		}
	case *ast.ObjectLiteral:
		for _, property := range item.Value {
			switch entry := property.(type) {
			case *ast.PropertyKeyed:
				if entry != nil {
					walkProgram(entry.Value, visit)
				}
			case *ast.PropertyShort:
				if entry != nil {
					walkProgram(entry.Initializer, visit)
				}
			}
		}
	case *ast.NewExpression:
		walkProgram(item.Callee, visit)
		for _, argument := range item.ArgumentList {
			walkProgram(argument, visit)
		}
	case *ast.TemplateLiteral:
		for _, value := range item.Expressions {
			walkProgram(value, visit)
		}
	case *ast.TryStatement:
		walkProgram(item.Body, visit)
		if item.Catch != nil {
			walkProgram(item.Catch.Body, visit)
		}
		walkProgram(item.Finally, visit)
	case *ast.SwitchStatement:
		walkProgram(item.Discriminant, visit)
		for _, clause := range item.Body {
			if clause == nil {
				continue
			}
			for _, nested := range clause.Consequent {
				walkProgram(nested, visit)
			}
		}
	}
}
