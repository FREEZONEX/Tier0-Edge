package streamexec

import (
	"reflect"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
)

func isNilASTNode(node any) bool {
	if node == nil {
		return true
	}
	value := reflect.ValueOf(node)
	return value.Kind() == reflect.Ptr && value.IsNil()
}

func StatelessSourceProgram(code string) bool {
	return analyzeSourceProgram(code, false, nil)
}

func StatelessDeferredMQTTProgram(code string, aliases map[string]bool) bool {
	return len(aliases) > 0 && analyzeSourceProgram(code, false, aliases)
}

func PointKeyedSourceProgram(code string) bool {
	return analyzeSourceProgram(code, true, nil)
}

func PointKeyedDeferredMQTTProgram(code string, aliases map[string]bool) bool {
	return len(aliases) > 0 && analyzeSourceProgram(code, true, aliases)
}

func analyzeSourceProgram(code string, pointKeyed bool, deferredAliases map[string]bool) bool {
	if len(code) == 0 || len(code) > MaxCodeBytes {
		return false
	}
	program, err := parser.ParseFile(nil, "stream-program.js", code, 0)
	if err != nil || program == nil || len(program.Body) != 1 {
		return false
	}
	statement, ok := program.Body[0].(*ast.ExpressionStatement)
	if !ok || statement == nil {
		return false
	}
	assignment, ok := statement.Expression.(*ast.AssignExpression)
	if !ok || assignment == nil || assignment.Operator != token.ASSIGN || !statelessPath(assignment.Left, "module", "exports") {
		return false
	}
	params, body, ok := statelessFunction(assignment.Right)
	if !ok || len(params) != 1 {
		return false
	}
	api := params[0]
	sources, outputs, deferred := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var callback ast.Expression
	var routeOutputs bool
	for _, statement := range body.List {
		switch item := statement.(type) {
		case *ast.LexicalDeclaration:
			if item == nil || item.Token != token.CONST || callback != nil {
				return false
			}
			for _, binding := range item.List {
				if binding == nil {
					return false
				}
				name, ok := binding.Target.(*ast.Identifier)
				if !ok || name == nil || name.Name.String() == api || sources[name.Name.String()] || outputs[name.Name.String()] {
					return false
				}
				if array, ok := binding.Initializer.(*ast.ArrayLiteral); ok {
					if array == nil || len(deferredAliases) != 1 || routeOutputs || len(outputs) != 0 || len(item.List) != 1 ||
						name.Name.String() != "outputs" || !statelessOPCUAOutputs(array, api) {
						return false
					}
					routeOutputs = true
					continue
				}
				call, callOK := binding.Initializer.(*ast.CallExpression)
				if !callOK || call == nil || len(call.ArgumentList) != 1 {
					return false
				}
				switch {
				case statelessPath(call.Callee, api, "sources", "use"):
					alias, ok := call.ArgumentList[0].(*ast.StringLiteral)
					if !ok || alias == nil {
						return false
					}
					variable := name.Name.String()
					sources[variable] = true
					if deferredAliases[alias.Value.String()] {
						deferred[variable] = true
					}
				case statelessPath(call.Callee, api, "uns", "use"):
					if routeOutputs || !statelessLiteral(call.ArgumentList[0]) {
						return false
					}
					outputs[name.Name.String()] = true
				default:
					return false
				}
			}
		case *ast.ExpressionStatement:
			if item == nil {
				return false
			}
			call, ok := item.Expression.(*ast.CallExpression)
			if !ok || call == nil || callback != nil || !statelessPath(call.Callee, api, "stream", "onMessage") || len(call.ArgumentList) != 2 || !statelessEntryOptions(call.ArgumentList[0], sources, deferred) {
				return false
			}
			callback = call.ArgumentList[1]
		default:
			return false
		}
	}
	if callback == nil || len(sources) != 1+len(deferred) || !routeOutputs && len(outputs) == 0 || len(deferredAliases) > 0 && len(deferred) == 0 {
		return false
	}
	params, handler, ok := statelessFunction(callback)
	if !ok || len(params) != 1 || params[0] == api || sources[params[0]] || outputs[params[0]] {
		return false
	}
	analysis := statelessHandler{values: map[string]bool{params[0]: true}, outputs: outputs, deferred: deferred, pointKeyed: pointKeyed, contextName: params[0], inputAliases: map[string]bool{}}
	for i := 0; i < len(handler.List); i++ {
		if routeOutputs && statelessOPCUARoute(handler.List[i:], analysis.contextName) {
			if analysis.publishes != 0 || analysis.values["output"] || analysis.values["outputs"] || sources["output"] || sources["outputs"] {
				return false
			}
			analysis.outputs["output"] = true
			routeOutputs = false
			i++ // The missing-route guard is part of this pattern.
			continue
		}
		if !analysis.statement(handler.List[i]) {
			return false
		}
	}
	return !routeOutputs && (!pointKeyed || analysis.writes > 0) && (len(deferredAliases) == 0 || analysis.publishes == 1 && analysis.writes > 0)
}

// Only the OPC UA collector's constant array of local, write-only collections
// may be routed. The array itself is never a readable handler value.
func statelessOPCUAOutputs(array *ast.ArrayLiteral, api string) bool {
	if array == nil {
		return false
	}
	for _, element := range array.Value {
		call, ok := element.(*ast.CallExpression)
		if !ok || call == nil || !statelessPath(call.Callee, api, "uns", "use") || len(call.ArgumentList) != 1 {
			return false
		}
		options, ok := call.ArgumentList[0].(*ast.ObjectLiteral)
		if !ok || options == nil || len(options.Value) != 2 {
			return false
		}
		var collection, write bool
		for _, property := range options.Value {
			p, ok := property.(*ast.PropertyKeyed)
			if !ok || p == nil || p.Computed || p.Kind != ast.PropertyKindValue {
				return false
			}
			key, keyOK := p.Key.(*ast.StringLiteral)
			value, valueOK := p.Value.(*ast.StringLiteral)
			if !keyOK || key == nil || !valueOK || value == nil {
				return false
			}
			switch key.Value.String() {
			case "collectionId":
				collection = value.Value.String() != ""
			case "access":
				write = value.Value.String() == "write"
			}
		}
		if !collection || !write {
			return false
		}
	}
	return len(array.Value) > 0
}

// Match only "const output = outputs[context.opcuaPoint?.output]; if (!output) return;".
// In particular, do not admit general computed property access or input-selected handles.
func statelessOPCUARoute(statements []ast.Statement, context string) bool {
	if len(statements) < 2 {
		return false
	}
	declaration, ok := statements[0].(*ast.LexicalDeclaration)
	if !ok || declaration == nil || declaration.Token != token.CONST || len(declaration.List) != 1 || declaration.List[0] == nil || !statelessPath(declaration.List[0].Target, "output") {
		return false
	}
	index, ok := declaration.List[0].Initializer.(*ast.BracketExpression)
	if !ok || index == nil || !statelessPath(index.Left, "outputs") {
		return false
	}
	chain, ok := index.Member.(*ast.OptionalChain)
	if !ok || chain == nil {
		return false
	}
	dot, ok := chain.Expression.(*ast.DotExpression)
	if !ok || dot == nil || dot.Identifier.Name.String() != "output" {
		return false
	}
	optional, ok := dot.Left.(*ast.Optional)
	if !ok || optional == nil || !statelessPath(optional.Expression, context, "opcuaPoint") {
		return false
	}
	guard, ok := statements[1].(*ast.IfStatement)
	if !ok || guard == nil || guard.Alternate != nil {
		return false
	}
	test, ok := guard.Test.(*ast.UnaryExpression)
	earlyReturn, returned := guard.Consequent.(*ast.ReturnStatement)
	return ok && test != nil && test.Operator == token.NOT && statelessPath(test.Operand, "output") && returned && earlyReturn != nil && earlyReturn.Argument == nil
}

func statelessPath(expr ast.Expression, root string, path ...string) bool {
	if isNilASTNode(expr) {
		return false
	}
	for i := len(path) - 1; i >= 0; i-- {
		dot, ok := expr.(*ast.DotExpression)
		if !ok || dot == nil || dot.Identifier.Name.String() != path[i] {
			return false
		}
		expr = dot.Left
	}
	id, ok := expr.(*ast.Identifier)
	return ok && id != nil && id.Name.String() == root
}

func statelessFunction(expr ast.Expression) ([]string, *ast.BlockStatement, bool) {
	if isNilASTNode(expr) {
		return nil, nil, false
	}
	var params *ast.ParameterList
	var body *ast.BlockStatement
	switch fn := expr.(type) {
	case *ast.FunctionLiteral:
		if fn == nil || fn.Generator {
			return nil, nil, false
		}
		params, body = fn.ParameterList, fn.Body
	case *ast.ArrowFunctionLiteral:
		if fn == nil {
			return nil, nil, false
		}
		params = fn.ParameterList
		body, _ = fn.Body.(*ast.BlockStatement)
	}
	if params == nil || body == nil || params.Rest != nil {
		return nil, nil, false
	}
	var names []string
	for _, param := range params.List {
		if param == nil {
			return nil, nil, false
		}
		id, ok := param.Target.(*ast.Identifier)
		if !ok || id == nil || param.Initializer != nil {
			return nil, nil, false
		}
		names = append(names, id.Name.String())
	}
	return names, body, true
}

func statelessEntryOptions(expr ast.Expression, sources, deferred map[string]bool) bool {
	if isNilASTNode(expr) {
		return false
	}
	object, ok := expr.(*ast.ObjectLiteral)
	if !ok || object == nil {
		return false
	}
	seen, source := map[string]bool{}, false
	for _, property := range object.Value {
		var key string
		var value ast.Expression
		switch p := property.(type) {
		case *ast.PropertyShort:
			if p == nil {
				return false
			}
			key, value = p.Name.Name.String(), &p.Name
		case *ast.PropertyKeyed:
			if p == nil || p.Computed || p.Kind != ast.PropertyKindValue {
				return false
			}
			switch name := p.Key.(type) {
			case *ast.StringLiteral:
				if name == nil {
					return false
				}
				key = name.Value.String()
			case *ast.Identifier:
				if name == nil {
					return false
				}
				key = name.Name.String()
			default:
				return false
			}
			value = p.Value
		default:
			return false
		}
		if seen[key] {
			return false
		}
		seen[key] = true
		if key == "source" {
			id, ok := value.(*ast.Identifier)
			source = ok && id != nil && sources[id.Name.String()] && !deferred[id.Name.String()]
		} else if key != "id" && key != "resourceRefs" && key != "qos" || !statelessLiteral(value) {
			return false
		}
	}
	return source && seen["id"]
}

func statelessLiteral(expr ast.Expression) bool {
	if isNilASTNode(expr) {
		return false
	}
	switch item := expr.(type) {
	case *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return true
	case *ast.ArrayLiteral:
		if item == nil {
			return false
		}
		for _, value := range item.Value {
			if !statelessLiteral(value) {
				return false
			}
		}
		return true
	case *ast.ObjectLiteral:
		if item == nil {
			return false
		}
		for _, property := range item.Value {
			p, ok := property.(*ast.PropertyKeyed)
			if !ok || p == nil || p.Computed || p.Kind != ast.PropertyKindValue || !statelessKey(p.Key) || !statelessLiteral(p.Value) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func statelessKey(expr ast.Expression) bool {
	if isNilASTNode(expr) {
		return false
	}
	var key string
	switch v := expr.(type) {
	case *ast.Identifier:
		if v == nil {
			return false
		}
		key = v.Name.String()
	case *ast.StringLiteral:
		if v == nil {
			return false
		}
		key = v.Value.String()
	default:
		return false
	}
	return key != "__proto__" && key != "prototype" && key != "constructor"
}

type statelessHandler struct {
	values       map[string]bool
	outputs      map[string]bool
	deferred     map[string]bool
	pointKeyed   bool
	contextName  string
	inputAliases map[string]bool
	writes       int
	publishes    int
	blockDepth   int
}

func (a *statelessHandler) statement(statement ast.Statement) bool {
	if isNilASTNode(statement) {
		return false
	}
	switch item := statement.(type) {
	case *ast.BlockStatement:
		if item == nil {
			return false
		}
		a.blockDepth++
		defer func() { a.blockDepth-- }()
		for _, child := range item.List {
			if !a.statement(child) {
				return false
			}
		}
		return true
	case *ast.LexicalDeclaration:
		if item == nil || item.Token != token.CONST || a.pointKeyed && a.blockDepth > 0 {
			return false
		}
		for _, binding := range item.List {
			if binding == nil {
				return false
			}
			id, ok := binding.Target.(*ast.Identifier)
			if !ok || id == nil || binding.Initializer == nil || a.values[id.Name.String()] || a.outputs[id.Name.String()] || !a.expression(binding.Initializer) {
				return false
			}
			if a.pointKeyed && statelessPath(binding.Initializer, a.contextName, "input") {
				a.inputAliases[id.Name.String()] = true
			}
			a.values[id.Name.String()] = true
		}
		return true
	case *ast.IfStatement:
		return item != nil && a.expression(item.Test) && a.statement(item.Consequent) && (item.Alternate == nil || a.statement(item.Alternate))
	case *ast.ReturnStatement:
		return item != nil && (item.Argument == nil || a.expression(item.Argument))
	case *ast.ExpressionStatement:
		return item != nil && a.write(item.Expression)
	case *ast.EmptyStatement:
		return true
	default:
		return false
	}
}

func (a *statelessHandler) write(expr ast.Expression) bool {
	if isNilASTNode(expr) {
		return false
	}
	awaited := false
	if await, ok := expr.(*ast.AwaitExpression); ok {
		if await == nil {
			return false
		}
		awaited = true
		expr = await.Argument
	}
	call, ok := expr.(*ast.CallExpression)
	if !ok || call == nil {
		return false
	}
	dot, ok := call.Callee.(*ast.DotExpression)
	if !ok || dot == nil {
		return false
	}
	id, ok := dot.Left.(*ast.Identifier)
	if !ok || id == nil {
		return false
	}
	if dot.Identifier.Name.String() == "publish" && a.deferred[id.Name.String()] {
		if !awaited || len(call.ArgumentList) != 2 || !a.expression(call.ArgumentList[1]) {
			return false
		}
		topic, ok := call.ArgumentList[0].(*ast.StringLiteral)
		if !ok || topic == nil || !strings.HasPrefix(topic.Value.String(), "mqtt:") || len(topic.Value.String()) <= len("mqtt:") || strings.ContainsAny(topic.Value.String(), "+#\x00") {
			return false
		}
		a.publishes++
		return a.publishes == 1
	}
	if dot.Identifier.Name.String() != "write" || len(call.ArgumentList) != 1 || !a.outputs[id.Name.String()] || !a.expression(call.ArgumentList[0]) {
		return false
	}
	if a.pointKeyed && !a.inputRecordKey(call.ArgumentList[0]) {
		return false
	}
	a.writes++
	return true
}

func (a *statelessHandler) inputRecordKey(expr ast.Expression) bool {
	if isNilASTNode(expr) {
		return false
	}
	object, ok := expr.(*ast.ObjectLiteral)
	if !ok || object == nil {
		return false
	}
	found := false
	for _, property := range object.Value {
		if short, ok := property.(*ast.PropertyShort); ok {
			if short == nil {
				return false
			}
			if strings.EqualFold(short.Name.Name.String(), "recordId") {
				return false
			}
			continue
		}
		keyed, ok := property.(*ast.PropertyKeyed)
		if !ok || keyed == nil || keyed.Computed {
			return false
		}
		var name string
		switch key := keyed.Key.(type) {
		case *ast.Identifier:
			if key == nil {
				return false
			}
			name = key.Name.String()
		case *ast.StringLiteral:
			if key == nil {
				return false
			}
			name = key.Value.String()
		}
		if name != "recordId" {
			if strings.EqualFold(name, "recordId") {
				return false
			}
			continue
		}
		if found {
			return false
		}
		found = true
		if statelessPath(keyed.Value, a.contextName, "input", "recordId") {
			continue
		}
		dot, ok := keyed.Value.(*ast.DotExpression)
		if !ok || dot == nil || dot.Identifier.Name.String() != "recordId" {
			return false
		}
		root, ok := dot.Left.(*ast.Identifier)
		if !ok || root == nil || !a.inputAliases[root.Name.String()] {
			return false
		}
	}
	return found
}

func (a *statelessHandler) expression(expr ast.Expression) bool {
	if isNilASTNode(expr) {
		return false
	}
	switch item := expr.(type) {
	case *ast.Identifier:
		return item != nil && (a.values[item.Name.String()] || item.Name.String() == "undefined")
	case *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return true
	case *ast.OptionalChain:
		return item != nil && a.expression(item.Expression)
	case *ast.Optional:
		return item != nil && a.expression(item.Expression)
	case *ast.DotExpression:
		return item != nil && statelessKey(&item.Identifier) && a.expression(item.Left)
	case *ast.UnaryExpression:
		return item != nil && item.Operator != token.DELETE && item.Operator != token.INCREMENT && item.Operator != token.DECREMENT && a.expression(item.Operand)
	case *ast.BinaryExpression:
		return item != nil && a.expression(item.Left) && a.expression(item.Right)
	case *ast.ConditionalExpression:
		return item != nil && a.expression(item.Test) && a.expression(item.Consequent) && a.expression(item.Alternate)
	case *ast.ArrayLiteral:
		if item == nil {
			return false
		}
		for _, value := range item.Value {
			if !a.expression(value) {
				return false
			}
		}
		return true
	case *ast.ObjectLiteral:
		if item == nil {
			return false
		}
		for _, property := range item.Value {
			switch p := property.(type) {
			case *ast.PropertyShort:
				if p == nil || p.Initializer != nil || !a.values[p.Name.Name.String()] || !statelessKey(&p.Name) {
					return false
				}
			case *ast.PropertyKeyed:
				if p == nil || p.Computed || p.Kind != ast.PropertyKindValue || !statelessKey(p.Key) || !a.expression(p.Value) {
					return false
				}
			default:
				return false
			}
		}
		return true
	default:
		return false
	}
}
