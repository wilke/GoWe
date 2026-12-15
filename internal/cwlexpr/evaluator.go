// Package cwlexpr provides a CWL expression evaluator using JavaScript (goja).
// It supports CWL parameter references, expressions, and JavaScript code blocks.
package cwlexpr

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/dop251/goja"
	"github.com/me/gowe/internal/loadcontents"
)

// Evaluator evaluates CWL expressions using a JavaScript runtime.
type Evaluator struct {
	vm            *goja.Runtime
	expressionLib []string
}

// NewEvaluator creates a new CWL expression evaluator.
// The expressionLib parameter contains JavaScript code to include before evaluation.
func NewEvaluator(expressionLib []string) *Evaluator {
	return &Evaluator{
		expressionLib: expressionLib,
	}
}

// setupVM initializes a new JavaScript VM with the expression library.
func (e *Evaluator) setupVM(s *script, ctx *Context, g *unavailableGuard) error {
	vm := s.vm
	vm.SetMaxCallStackSize(MaxCallStackSize)

	// Load expression library
	for i, lib := range e.expressionLib {
		if _, err := s.run(lib); err != nil {
			return fmt.Errorf("expressionLib[%d]: %w", i, err)
		}
	}

	// Set up context variables as lazy views that keep script writes in the
	// VM (see jsBridge).
	b := newJSBridge(vm)
	b.guard = g
	inputs := b.value(ctx.Inputs)
	if g != nil {
		g.setInputs(inputs)
	}
	if err := vm.Set("inputs", inputs); err != nil {
		return fmt.Errorf("set inputs: %w", err)
	}
	if err := vm.Set("self", b.value(ctx.Self)); err != nil {
		return fmt.Errorf("set self: %w", err)
	}

	// Convert runtime struct to map for JavaScript access
	runtimeMap := map[string]any{
		"outdir":     ctx.Runtime.OutDir,
		"tmpdir":     ctx.Runtime.TmpDir,
		"cores":      ctx.Runtime.Cores,
		"ram":        ctx.Runtime.Ram,
		"outdirSize": ctx.Runtime.OutdirSize,
		"tmpdirSize": ctx.Runtime.TmpdirSize,
	}
	// Only include exitCode in outputEval context per CWL spec.
	if ctx.InOutputEval {
		runtimeMap["exitCode"] = ctx.Runtime.ExitCode
	}
	if err := vm.Set("runtime", b.value(runtimeMap)); err != nil {
		return fmt.Errorf("set runtime: %w", err)
	}

	return nil
}

// Evaluate evaluates a CWL expression string with the given context.
// Supports three expression forms:
//   - Parameter references: $(inputs.file.basename)
//   - Simple expressions: $(inputs.count * 2)
//   - JavaScript code blocks: ${ return inputs.x + 1; }
//
// Returns the evaluated value. A result that is cyclic, nested deeper than
// MaxResultDepth, larger than MaxResultNodes or holding more than
// MaxResultStringBytes of text is refused with an error, and so is an
// evaluation taking longer than TimeLimit.
// With Context.Unavailable, a read of the contents of a File whose contents
// the server did not load fails the evaluation (ContentsUnavailableError),
// also when the expression caught the exception.
func (e *Evaluator) Evaluate(expr string, ctx *Context) (any, error) {
	if ctx == nil || !ctx.Unavailable {
		return e.evaluate(expr, ctx, nil)
	}
	g := &unavailableGuard{}
	result, err := e.evaluate(expr, ctx, g)
	if gerr := g.err(); gerr != nil {
		return nil, gerr
	}
	return result, err
}

func (e *Evaluator) evaluate(expr string, ctx *Context, g *unavailableGuard) (result any, err error) {
	limit := TimeLimit()
	// goja reports a JavaScript exception raised outside RunString (a getter
	// called while the result is exported) as a Go panic.
	defer func() {
		if r := recover(); r != nil {
			result = nil
			if rErr, ok := r.(error); ok {
				err = fmt.Errorf("expression evaluation failed: %w", rErr)
			} else {
				err = fmt.Errorf("expression evaluation failed: %v", r)
			}
		}
		// goja's overflow error has no message of its own.
		var so *goja.StackOverflowError
		if errors.As(err, &so) {
			err = fmt.Errorf("expression exceeded the JavaScript call depth limit of %d", MaxCallStackSize)
		}
		// Only the time limit interrupts the VM (InterruptedError unwraps to
		// errTimeLimit).
		if errors.Is(err, errTimeLimit) {
			err = fmt.Errorf("expression exceeded the time limit of %s", limit)
		}
		if err != nil {
			err = cutErrorText(err)
		}
	}()
	if expr == "" {
		return "", nil
	}

	// Check if this is a pure literal (no unescaped expressions)
	if !containsExpression(expr) {
		// Unescape per CWL spec: \\ → \, \$( → $(, \${ → ${
		return unescapeString(expr), nil
	}

	// A new VM for every evaluation: an interrupted one is never reused.
	vm := goja.New()
	s := &script{vm: vm}
	if limit > 0 {
		s.w = startWatch(vm, limit)
		defer s.w.stop()
	}
	if err := e.setupVM(s, ctx, g); err != nil {
		return nil, err
	}

	// Check for JavaScript code block: ${ ... }
	// Trim only LEADING whitespace to handle YAML literal blocks.
	// Trailing content (including newlines from YAML | blocks) must be preserved.
	trimmedLeft := strings.TrimLeft(expr, " \t\n\r")
	if strings.HasPrefix(trimmedLeft, "${") {
		// Find the matching closing brace for the code block.
		if idx := findMatchingBrace(trimmedLeft); idx >= 0 {
			// Calculate how much leading whitespace was removed.
			leadingLen := len(expr) - len(trimmedLeft)
			// Get the remaining content after the code block from original expression.
			originalIdx := leadingLen + idx
			remaining := ""
			if originalIdx+1 < len(expr) {
				remaining = expr[originalIdx+1:]
			}

			// Check if there's non-whitespace content after the code block.
			remainingTrimmed := strings.TrimSpace(remaining)
			if remainingTrimmed == "" {
				// Sole code block — return typed result.
				result, err := e.evaluateCodeBlock(s, trimmedLeft[:idx+1])
				if err != nil {
					return nil, err
				}
				// For string results, preserve trailing whitespace (from YAML | blocks).
				// Non-string results (objects, arrays) should be returned as-is.
				if str, ok := result.(string); ok && remaining != "" {
					return checkText(str + remaining)
				}
				return result, nil
			}
			// Code block followed by literal text (e.g., ${...}suffix).
			// Evaluate the code block, convert result to string, append rest.
			codeBlock := trimmedLeft[:idx+1]
			result, err := e.evaluateCodeBlock(s, codeBlock)
			if err != nil {
				return nil, err
			}
			text, err := textOf(result)
			if err != nil {
				return nil, err
			}
			return checkText(text + remaining)
		}
	}

	// Handle string with embedded expressions: "prefix_$(inputs.id)_suffix"
	return e.evaluateInterpolated(s, expr)
}

// evaluateCodeBlock evaluates a JavaScript code block: ${ ... }
func (e *Evaluator) evaluateCodeBlock(s *script, expr string) (any, error) {
	// Extract the code between ${ and }
	code := strings.TrimPrefix(expr, "${")
	code = strings.TrimSuffix(code, "}")
	code = strings.TrimSpace(code)

	// Wrap in a function and execute
	wrapped := fmt.Sprintf("(function() { %s })()", code)
	val, err := s.run(wrapped)
	if err != nil {
		return nil, fmt.Errorf("JavaScript error: %w", err)
	}

	return exportResult(val)
}

// evaluateInterpolated evaluates a string with embedded $(expr) expressions.
// CWL escape rules:
//   - \\ → \ (double backslash collapses to single)
//   - \$( or \${ → $( or ${ literal (escapes parameter reference)
//
// For backslashes before $( or ${:
//   - Count consecutive backslashes
//   - Output floor(N/2) backslashes (each \\ collapses to \)
//   - If N is odd: last \ escapes the expression, output literal $(...)
//   - If N is even: evaluate the expression
func (e *Evaluator) evaluateInterpolated(s *script, expr string) (any, error) {
	var result strings.Builder
	i := 0

	// Track if the entire string is a sole expression for type preservation
	isSole := false
	var soleValue any

	for i < len(expr) {
		// Count consecutive backslashes
		backslashStart := i
		backslashCount := 0
		for i < len(expr) && expr[i] == '\\' {
			backslashCount++
			i++
		}

		// Check what follows the backslashes
		if i < len(expr)-1 && expr[i] == '$' && (expr[i+1] == '(' || expr[i+1] == '{') {
			// Output floor(N/2) backslashes (each \\ collapses to \)
			for j := 0; j < backslashCount/2; j++ {
				result.WriteByte('\\')
			}

			if backslashCount%2 == 1 {
				// Odd backslashes - expression is escaped, output literal
				result.WriteByte('$')
				openBracket := expr[i+1]
				closeBracket := byte(')')
				if openBracket == '{' {
					closeBracket = '}'
				}
				result.WriteByte(openBracket)
				i += 2

				// Copy until matching close bracket
				depth := 1
				for i < len(expr) && depth > 0 {
					if expr[i] == openBracket {
						depth++
					} else if expr[i] == closeBracket {
						depth--
					}
					result.WriteByte(expr[i])
					i++
				}
			} else {
				// Even backslashes - evaluate expression
				if expr[i+1] == '(' {
					// Find matching ) and evaluate
					start := i
					depth := 1
					j := i + 2
					for j < len(expr) && depth > 0 {
						if expr[j] == '(' {
							depth++
						} else if expr[j] == ')' {
							depth--
						}
						j++
					}
					if depth != 0 {
						// Unbalanced parens - treat as literal
						result.WriteByte('$')
						result.WriteByte('(')
						i += 2
						continue
					}

					exprCode := expr[start+2 : j-1]

					// If the expression starts with {, it's an object literal.
					if strings.HasPrefix(strings.TrimSpace(exprCode), "{") {
						exprCode = "(" + exprCode + ")"
					}

					// CWL validation: Check .length access.
					if err := validateLengthAccess(s, exprCode); err != nil {
						return nil, err
					}

					val, err := s.run(exprCode)
					if err != nil {
						return nil, fmt.Errorf("expression error in $(%s): %w", expr[start+2:j-1], err)
					}
					if val == goja.Undefined() {
						return nil, fmt.Errorf("expression $(%s) returned undefined (invalid property access)", expr[start+2:j-1])
					}

					exported, err := exportResult(val)
					if err != nil {
						return nil, err
					}

					// Check if this is a sole expression (entire string)
					if backslashStart == 0 && j == len(expr) && result.Len() == 0 {
						isSole = true
						soleValue = exported
						i = j
						continue
					}

					text, err := textOf(exported)
					if err != nil {
						return nil, err
					}
					if result.Len()+len(text) > MaxResultStringBytes {
						return nil, errTextTooLarge()
					}
					result.WriteString(text)
					i = j
				} else {
					// Code block ${...} - handled by Evaluate() before this
					// This shouldn't happen, but handle it gracefully
					result.WriteByte('$')
					result.WriteByte('{')
					i += 2
				}
			}
		} else {
			// Backslashes NOT followed by $( or ${
			// Also collapse \\ to \, but \ alone stays as \
			// Note: \$ where $ is not followed by ( or { is literal \$
			for j := 0; j < backslashCount/2; j++ {
				result.WriteByte('\\')
			}
			if backslashCount%2 == 1 {
				result.WriteByte('\\')
			}

			if i < len(expr) {
				result.WriteByte(expr[i])
				i++
			}
		}
	}

	// Return typed value for sole expressions
	if isSole {
		return soleValue, nil
	}

	return result.String(), nil
}

// findMatchingBrace finds the index of the closing brace for a ${...} code block.
// Returns -1 if no matching brace is found.
func findMatchingBrace(s string) int {
	if !strings.HasPrefix(s, "${") {
		return -1
	}
	depth := 0
	for i, c := range s {
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// EvaluateBool evaluates an expression that should return a boolean.
func (e *Evaluator) EvaluateBool(expr string, ctx *Context) (bool, error) {
	val, err := e.Evaluate(expr, ctx)
	if err != nil {
		return false, err
	}

	switch v := val.(type) {
	case bool:
		return v, nil
	case nil:
		return false, nil
	default:
		return false, fmt.Errorf("expression did not return boolean: %T", val)
	}
}

// EvaluateString evaluates an expression that should return a string.
func (e *Evaluator) EvaluateString(expr string, ctx *Context) (string, error) {
	val, err := e.Evaluate(expr, ctx)
	if err != nil {
		return "", err
	}
	return textOf(val)
}

// EvaluateInt evaluates an expression that should return an integer.
func (e *Evaluator) EvaluateInt(expr string, ctx *Context) (int64, error) {
	val, err := e.Evaluate(expr, ctx)
	if err != nil {
		return 0, err
	}

	switch v := val.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case float64:
		return int64(v), nil
	default:
		return 0, fmt.Errorf("expression did not return integer: %T", val)
	}
}

// plainReference matches a property path such as inputs.files,
// self[0].listing or inputs["a-b"].
var plainReference = regexp.MustCompile(`^\s*[A-Za-z_$][\w$]*(\s*(\.\s*[A-Za-z_$][\w$]*|\[\s*(\d+|'[^'\\]*'|"[^"\\]*")\s*\]))*\s*$`)

// validateLengthAccess validates that .length is only accessed on arrays, strings,
// or objects with a 'length' property. CWL spec requires accessing .length on
// other types to be an error, unlike JavaScript which silently returns undefined.
func validateLengthAccess(s *script, exprCode string) error {
	// Check if expression ends with .length
	if !strings.HasSuffix(exprCode, ".length") {
		return nil
	}

	// Extract the base expression (everything before .length)
	baseExpr := strings.TrimSuffix(exprCode, ".length")
	if baseExpr == "" {
		return nil
	}

	// The base is evaluated a second time here, so only a plain reference
	// (no calls, no side effects) is checked; any other base whose value has
	// no length still fails, as an expression returning undefined.
	if !plainReference.MatchString(baseExpr) {
		return nil
	}

	// Evaluate the base expression to check its type
	baseVal, err := s.run(baseExpr)
	if errors.Is(err, errTimeLimit) {
		return err
	}
	if err != nil {
		// If base expression fails, let the full expression fail naturally
		return nil
	}

	if goja.IsNull(baseVal) || goja.IsUndefined(baseVal) {
		return fmt.Errorf("cannot access .length on null value in expression: %s", exprCode)
	}

	// A type check only: exporting the base would copy or walk it.
	if obj, ok := baseVal.(*goja.Object); ok {
		var hasLength bool
		if vw := viewOf(obj); vw != nil {
			lo, isObj := vw.(*lazyObject)
			if !isObj {
				return nil
			}
			hasLength = lo.Has("length")
		} else {
			switch obj.ClassName() {
			case "Array", "Arguments":
				return nil
			}
			if obj.ExportType() != reflectTypeMap {
				return fmt.Errorf("cannot access .length on non-array value of type %v in expression: %s", obj.ExportType(), exprCode)
			}
			hasLength = slices.Contains(obj.Keys(), "length")
		}
		if hasLength {
			return nil
		}
		return fmt.Errorf("cannot access .length on record without 'length' field in expression: %s", exprCode)
	}
	exported := baseVal.Export()

	// Check if the value supports .length (array, string, or object with length field)
	switch v := exported.(type) {
	case []any, string:
		// Valid - arrays and strings support .length
		return nil
	case map[string]any:
		// Valid if the map has a 'length' field (e.g., a CWL record with a length property)
		if _, hasLength := v["length"]; hasLength {
			return nil
		}
		return fmt.Errorf("cannot access .length on record without 'length' field in expression: %s", exprCode)
	default:
		return fmt.Errorf("cannot access .length on non-array value of type %T in expression: %s", exported, exprCode)
	}
}

// containsExpression checks if a string contains CWL expression syntax.
// An expression is unescaped if preceded by an even number of backslashes.
func containsExpression(s string) bool {
	// Check for ${ code block (count preceding backslashes)
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '$' && s[i+1] == '{' {
			// Count preceding backslashes
			backslashCount := 0
			for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
				backslashCount++
			}
			// Even count (including 0) means unescaped expression
			if backslashCount%2 == 0 {
				return true
			}
		}
	}
	// Check for $( parameter reference
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '$' && s[i+1] == '(' {
			// Count preceding backslashes
			backslashCount := 0
			for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
				backslashCount++
			}
			// Even count (including 0) means unescaped expression
			if backslashCount%2 == 0 {
				return true
			}
		}
	}
	return false
}

// unescapeString handles CWL backslash escape sequences:
//   - \\ → \ (double backslash collapses to single)
//   - \$( → $( (escaped parameter reference)
//   - \${ → ${ (escaped code block)
//
// This function is for strings that contain no actual expressions.
func unescapeString(s string) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		// Count consecutive backslashes
		backslashCount := 0
		for i < len(s) && s[i] == '\\' {
			backslashCount++
			i++
		}

		if backslashCount > 0 {
			// Check what follows the backslashes
			if i < len(s)-1 && s[i] == '$' && (s[i+1] == '(' || s[i+1] == '{') {
				// Backslashes before $( or ${
				// Output floor(N/2) backslashes
				for j := 0; j < backslashCount/2; j++ {
					result.WriteByte('\\')
				}
				// If odd, the last \ escapes the $(/${, so output literal $
				if backslashCount%2 == 1 {
					result.WriteByte('$')
					result.WriteByte(s[i+1])
					i += 2
				}
				// If even, the $( or ${ should have been parsed as expression
				// but we're in unescapeString for non-expression strings
			} else {
				// Backslashes not before $( or ${
				// Output floor(N/2) backslashes (each \\ → \)
				for j := 0; j < backslashCount/2; j++ {
					result.WriteByte('\\')
				}
				// If odd, output the remaining single backslash
				if backslashCount%2 == 1 {
					result.WriteByte('\\')
				}
			}
		}

		if i < len(s) && s[i] != '\\' {
			result.WriteByte(s[i])
			i++
		}
	}
	return result.String()
}

// IsExpression returns true if the string is a CWL expression.
func IsExpression(s string) bool {
	return containsExpression(s)
}

// IsSoleExpression returns true if the string is a single CWL expression
// with no surrounding literal text. For example:
//   - "$(inputs.x)" → true
//   - "${return inputs.x}" → true
//   - "hello $(inputs.x)" → false (has prefix text)
//   - "$(inputs.x)\n" → false (has trailing text)
func IsSoleExpression(s string) bool {
	if strings.HasPrefix(s, "${") {
		// JS block expression — sole if it ends with } and is balanced.
		depth := 0
		for i, c := range s {
			if c == '{' {
				depth++
			} else if c == '}' {
				depth--
				if depth == 0 {
					return i == len(s)-1
				}
			}
		}
		return false
	}
	if strings.HasPrefix(s, "$(") {
		// Parameter reference — sole if balanced parens close at end.
		depth := 0
		for i, c := range s {
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
				if depth == 0 {
					return i == len(s)-1
				}
			}
		}
		return false
	}
	return false
}

// textOf is toString for a value an expression turns into text: a File
// whose contents the server did not load cannot be, as JSON.stringify of it
// fails in the expression.
func textOf(v any) (string, error) {
	if loadcontents.HasUnavailable(v) {
		return "", &ContentsUnavailableError{}
	}
	s := toString(v)
	if len(s) > MaxResultStringBytes {
		return "", errTextTooLarge()
	}
	return s, nil
}

// checkText refuses a result text longer than MaxResultStringBytes.
func checkText(s string) (any, error) {
	if len(s) > MaxResultStringBytes {
		return nil, errTextTooLarge()
	}
	return s, nil
}

func errTextTooLarge() error {
	return fmt.Errorf("expression result text is longer than %d bytes", MaxResultStringBytes)
}

// toString converts any value to a string representation.
// Maps and arrays are converted to JSON format matching Python's json.dumps()
// default separators (", " and ": ").
// nil values become "null" (JSON representation).
// Floats are formatted without scientific notation.
func toString(v any) string {
	if v == nil {
		return "null"
	}
	switch val := v.(type) {
	case string:
		return val
	case bool:
		if val {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		// Format without scientific notation.
		return strconv.FormatFloat(val, 'f', -1, 64)
	case map[string]any, []any:
		return JsonDumps(val)
	default:
		return fmt.Sprintf("%v", val)
	}
}

// JsonDumps serializes a value to JSON matching Python's json.dumps() default
// format: separators are ", " (comma-space) and ": " (colon-space).
func JsonDumps(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case bool:
		if val {
			return "true"
		}
		return "false"
	case string:
		data, _ := json.Marshal(val)
		return string(data)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	case json.Number:
		return string(val)
	case []any:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = JsonDumps(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		// Sort keys for deterministic output.
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			keyJSON, _ := json.Marshal(k)
			parts = append(parts, string(keyJSON)+": "+JsonDumps(val[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}

// convertFloatsForJSON recursively converts float64 values to json.Number
// to avoid scientific notation in JSON output.
func convertFloatsForJSON(v any) any {
	switch val := v.(type) {
	case map[string]any:
		result := make(map[string]any)
		for k, v := range val {
			result[k] = convertFloatsForJSON(v)
		}
		return result
	case []any:
		result := make([]any, len(val))
		for i, v := range val {
			result[i] = convertFloatsForJSON(v)
		}
		return result
	case float64:
		// Format without scientific notation.
		return json.Number(strconv.FormatFloat(val, 'f', -1, 64))
	default:
		return v
	}
}
