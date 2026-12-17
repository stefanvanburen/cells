package lsp_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	lspuri "go.lsp.dev/uri"
	"go.vanburen.xyz/cells/internal/lsp"
	"go.vanburen.xyz/ok"
)

// diagMessage extracts the plain-string form of a Diagnostic's Message
// (always set as protocol.String by the server).
func diagMessage(d protocol.Diagnostic) string {
	s, _ := d.Message.(protocol.String)
	return string(s)
}

// diagSource extracts the plain-string form of a Diagnostic's Source.
func diagSource(d protocol.Diagnostic) string {
	s, _ := d.Source.Get()
	return s
}

// setupDiagServer initializes the LSP server, opens testFilePath, and returns
// a client connection and the document URI.
func setupDiagServer(t *testing.T, testFilePath string) (jsonrpc2.Conn, lspuri.URI) {
	t.Helper()
	return setupLSPServer(t, testFilePath)
}

// pullDiagnostics sends a textDocument/diagnostic request and returns the items.
func pullDiagnostics(t *testing.T, conn jsonrpc2.Conn, uri lspuri.URI) []protocol.Diagnostic {
	t.Helper()
	var result protocol.RelatedFullDocumentDiagnosticReport
	_, err := conn.Call(t.Context(), "textDocument/diagnostic", protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	}, &result)
	ok.MustNoError(t, err)
	ok.Equal(t, result.Kind, string(protocol.DocumentDiagnosticReportKindFull))
	return result.Items
}

func diagMessages(diags []protocol.Diagnostic) []string {
	msgs := make([]string, len(diags))
	for i, d := range diags {
		msgs[i] = diagMessage(d)
	}
	return msgs
}

func containsSubstring(strs []string, sub string) bool {
	for _, s := range strs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// openDiagFile resolves a testdata/diagnostics/ path, opens it, and returns
// what's needed for pull-diagnostic assertions.
func openDiagFile(t *testing.T, name string) (jsonrpc2.Conn, lspuri.URI) {
	t.Helper()
	testPath, err := filepath.Abs(filepath.Join("testdata", "diagnostics", name))
	ok.MustNoError(t, err)
	return setupDiagServer(t, testPath)
}

// --- Parse error tests ---

func TestDiagnosticsParseErrors(t *testing.T) {
	t.Parallel()

	// wantStart is where the first diagnostic starts, as a 1-indexed
	// line:col, the form cells check prints.
	tests := []struct {
		name        string
		file        string
		wantContain string
		wantStart   string
	}{
		{"unexpected EOF", "unexpected_eof.cel", "mismatched input", "1:4"},
		{"unclosed paren", "unclosed_paren.cel", "missing ')'", "1:7"},
		{"unclosed bracket", "unclosed_bracket.cel", "mismatched input", "2:1"},
		{"unclosed brace", "unclosed_brace.cel", "mismatched input", "2:1"},
		{"unterminated string", "unterminated_string.cel", "token recognition error", "1:1"},
		{"unexpected token", "unexpected_token.cel", "extraneous input", "1:5"},
		{"trailing dot", "trailing_dot.cel", "no viable alternative", "2:1"},
		{"double dot", "double_dot.cel", "no viable alternative", "1:3"},
		{"unexpected comma", "unexpected_comma.cel", "mismatched input ','", "1:1"},
		{"missing operator", "missing_operator.cel", "extraneous input", "1:3"},
		{"empty function arg", "empty_function_arg.cel", "extraneous input ','", "1:3"},
		{"bad escape in string", "bad_escape.cel", "token recognition error", "1:1"},
		{"bad hex in bytes", "bad_hex_bytes.cel", "token recognition error", "1:2"},
		{"has with non-field", "has_non_field.cel", "invalid argument to has()", "1:5"},
		{"multiline parse error", "multiline_parse_error.cel", "mismatched input", "3:1"},
		{"unclosed paren multiline", "unclosed_paren_multiline.cel", "missing ')'", "4:1"},
		{"comment only", "comment_only.cel", "mismatched input", "2:1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			ok.True(t, len(diags) > 0)
			for _, d := range diags {
				ok.Equal(t, d.Severity, protocol.DiagnosticSeverityError)
				ok.Equal(t, diagSource(d), "cells")
			}
			ok.True(t, containsSubstring(diagMessages(diags), tt.wantContain))
			start := diags[0].Range.Start
			ok.Equal(t, fmt.Sprintf("%d:%d", start.Line+1, start.Character+1), tt.wantStart)
		})
	}
}

// --- Type-check error tests ---

func TestDiagnosticsTypeCheckErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		file        string
		wantContain string
		wantNot     string // substring that should NOT appear (for message cleaning)
		wantCount   int    // expected diagnostic count (0 = just check > 0)
	}{
		// Undeclared references
		{"undeclared variable", "undeclared_variable.cel", "undeclared reference to 'x'", "", 1},
		{"multiple undeclared", "multiple_undeclared.cel", "undeclared reference", "", 2},
		{"three undeclared", "three_undeclared.cel", "undeclared reference", "", 3},
		{"undeclared with select", "undeclared_select.cel", "undeclared reference to 'x'", "", 0},

		// Undeclared names an extension provides
		{"strings method", "needs_strings_method.cel", "undeclared reference to 'upperAscii' (enable the `strings` extension)", "", 1},
		{"strings namespace", "needs_strings_namespace.cel", "undeclared reference to 'strings' (enable the `strings` extension)", "did you mean", 0},
		{"math namespace", "needs_math.cel", "undeclared reference to 'math' (enable the `math` extension)", "", 0},
		{"lists method", "needs_lists.cel", "undeclared reference to 'hasAny' (enable the `lists` extension)", "", 1},
		{"optional function", "needs_optional.cel", "undeclared reference to 'optional.of' (enable the `optional` extension)", "cel.OptionalTypes()", 1},
		{"optional macro", "needs_optional_macro.cel", "undeclared reference to 'optMap' (enable the `optional` extension)", "cel.OptionalTypes()", 0},
		{"bindings macro", "needs_bindings.cel", "undeclared reference to 'bind' (enable the `bindings` extension)", "`comprehensions`", 0},
		{"two-variable macro", "needs_comprehensions_macro.cel", "undeclared reference to 'all' (enable the `comprehensions` extension)", "", 0},

		// Arithmetic type mismatches (cleaned operator names)
		{"int + string", "int_plus_string.cel", "found no matching overload for '+' applied to '(int, string)'", "'_+_'", 1},
		{"bool + int", "bool_plus_int.cel", "found no matching overload for '+'", "'_+_'", 0},
		{"string - string", "string_minus_string.cel", "found no matching overload for '-'", "'_-_'", 0},
		{"int / string", "int_divide_string.cel", "found no matching overload for '/'", "'_/_'", 0},
		{"int % string", "int_modulo_string.cel", "found no matching overload for '%'", "'_%_'", 0},
		{"string + int", "string_plus_int.cel", "found no matching overload for '+' applied to '(string, int)'", "'_+_'", 0},

		// Comparison type mismatches
		{"int > string", "int_gt_string.cel", "found no matching overload for '>'", "'_>_'", 0},
		{"int == string", "int_eq_string.cel", "found no matching overload for '=='", "'_==_'", 0},
		{"int != string", "int_neq_string.cel", "found no matching overload for '!='", "'_!=_'", 0},

		// Logical operator type errors
		{"int && bool", "int_and_bool.cel", "expected type 'bool' but found 'int'", "", 0},
		{"int || bool", "int_or_bool.cel", "expected type 'bool' but found 'int'", "", 0},
		{"!int", "negate_int.cel", "found no matching overload for '!' applied to '(int)'", "'!_'", 0},

		// Unary minus
		{"-string", "unary_minus_string.cel", "found no matching overload for '-' applied to '(string)'", "'-_'", 0},

		// Ternary — conditional has no display name in cel-go, so it stays as-is
		{"ternary branch mismatch", "ternary_mismatch.cel", "no matching overload", "", 0},

		// Field selection
		{"field select on string", "field_select_string.cel", "does not support field selection", "", 0},

		// Method wrong arg type
		{"startsWith int arg", "startswith_int_arg.cel", "found no matching overload for 'startsWith'", "", 0},
		{"contains int arg", "contains_int_arg.cel", "found no matching overload for 'contains'", "", 0},

		// Function wrong arg type
		{"size of int", "size_of_int.cel", "found no matching overload for 'size'", "", 0},
		{"int from bool", "int_from_bool.cel", "found no matching overload for 'int'", "", 0},

		// Function wrong number of args
		{"int with two args", "int_two_args.cel", "found no matching overload for 'int'", "", 0},

		// Membership operator
		{"in on non-container", "in_non_container.cel", "found no matching overload for 'in'", "'@in'", 0},

		// Index operator — index has no display name, stays as-is
		{"index on non-indexable", "index_non_indexable.cel", "no matching overload", "", 0},
		{"bool index on list", "bool_index_list.cel", "no matching overload", "", 0},
		{"bool index on map", "bool_index_map.cel", "no matching overload", "", 0},
		{"index on string", "index_string.cel", "no matching overload", "", 0},

		// Macro body type errors
		{"all non-bool body", "all_non_bool.cel", "expected type 'bool' but found 'int'", "", 0},
		{"exists non-bool body", "exists_non_bool.cel", "expected type 'bool' but found 'int'", "", 0},
		{"filter non-bool body", "filter_non_bool.cel", "no matching overload", "", 0},
		{"exists_one non-bool body", "exists_one_non_bool.cel", "no matching overload", "", 0},
		{"map body type error", "map_body_type_error.cel", "found no matching overload for '+'", "'_+_'", 0},

		// Nested errors
		{"nested list type error", "nested_list_type_error.cel", "found no matching overload for '+'", "'_+_'", 0},
		{"nested map type error", "nested_map_type_error.cel", "found no matching overload for '+'", "'_+_'", 0},

		// Chained method error
		{"chained method error", "chained_method_error.cel", "found no matching overload for 'startsWith'", "", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			ok.True(t, len(diags) > 0)
			for _, d := range diags {
				ok.Equal(t, d.Severity, protocol.DiagnosticSeverityWarning)
				ok.Equal(t, diagSource(d), "cells")
			}
			if tt.wantCount > 0 {
				ok.Equal(t, len(diags), tt.wantCount)
			}
			msgs := diagMessages(diags)
			ok.True(t, containsSubstring(msgs, tt.wantContain))
			if tt.wantNot != "" {
				for _, msg := range msgs {
					ok.True(t, !strings.Contains(msg, tt.wantNot))
				}
			}
		})
	}
}

// --- Literal validation tests ---

// The CEL environment enables cel-go's duration, timestamp, and regex literal
// validators, which run during the check phase. These catch arguments that
// type-check fine but can never evaluate.
func TestDiagnosticsLiteralValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		file        string
		wantContain string
	}{
		{"invalid duration", "invalid_duration.cel", "invalid duration argument"},
		{"invalid timestamp", "invalid_timestamp.cel", "invalid timestamp argument"},
		{"invalid regex", "invalid_regex.cel", "invalid matches argument"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			if !ok.Equal(t, len(diags), 1) {
				return
			}
			ok.Equal(t, diags[0].Severity, protocol.DiagnosticSeverityWarning)
			ok.Equal(t, diagSource(diags[0]), "cells")
			ok.True(t, containsSubstring(diagMessages(diags), tt.wantContain))
		})
	}
}

func TestDiagnosticsConstantErrors(t *testing.T) {
	t.Parallel()

	// declaresTwice declares a function, which a configuration gives no
	// implementation, alongside a variable.
	const declaresTwice = `
name: test
variables:
  - name: x
    type_name: int
functions:
  - name: twice
    overloads:
      - id: twice_int
        args: [{type_name: int}]
        return: {type_name: int}
`
	tests := []struct {
		name    string
		config  string
		content string
		// want is the one diagnostic expected, or nil for none.
		want *lsp.CheckDiagnostic
	}{
		{
			name:    "division by zero",
			content: "1 + 1 / 0",
			want:    &lsp.CheckDiagnostic{Line: 1, Col: 5, EndLine: 1, EndCol: 10, Severity: "error", Message: "always fails: division by zero"},
		},
		{
			name:    "missing map key",
			content: "{'a': 1}['b']",
			want:    &lsp.CheckDiagnostic{Line: 1, Col: 1, EndLine: 1, EndCol: 14, Severity: "error", Message: "always fails: no such key: b"},
		},
		{
			name:    "inside a comprehension",
			content: "[1, 2].map(i, i / 0)",
			want:    &lsp.CheckDiagnostic{Line: 1, Col: 15, EndLine: 1, EndCol: 20, Severity: "error", Message: "always fails: division by zero"},
		},
		{name: "valid", content: "1 + 2"},
		{name: "error absorbed by a logical operator", content: "1 / 0 > 0 || true"},
		{name: "depends on a variable", config: declaresTwice, content: "x / 0 > 1"},
		{name: "calls a function without an implementation", config: declaresTwice, content: "twice(1) > 1"},
		{
			name:    "costs too much to evaluate",
			content: "[0,0,0,0,0,0,0,0,0,0].map(a, [0,0,0,0,0,0,0,0,0,0].map(b, [0,0,0,0,0,0,0,0,0,0].map(c, [0,0,0,0,0,0,0,0,0,0].map(d, [0,0,0,0,0,0,0,0,0,0].map(e, [0,0,0,0,0,0,0,0,0,0].map(f, 1)))))).size() == 1 / 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := lsp.Options{}
			if tt.config != "" {
				opts.ConfigPath = writeConfig(t, tt.config)
			}
			diags, err := lsp.Check(tt.content, opts)
			ok.MustNoError(t, err)
			if tt.want == nil {
				ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
				return
			}
			ok.Equal(t, diags, []lsp.CheckDiagnostic{*tt.want})
		})
	}
}

func TestDiagnosticsUnusedVariables(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		// want holds the unused names, with their ranges as line:start-end.
		want []string
	}{
		{name: "loop variable", content: "[1, 2].all(x, true)", want: []string{"x 0:11-12"}},
		{name: "bind variable", content: "cel.bind(v, 1, 2)", want: []string{"v 0:9-10"}},
		{
			name:    "nested, on later lines",
			content: "[1].map(x,\n  [2].filter(y, true))",
			want:    []string{"x 0:8-9", "y 1:13-14"},
		},
		{name: "second of two variables", content: "{'a': 1}.all(k, v, k != '')", want: []string{"v 0:16-17"}},
		{name: "used", content: "[1, 2].map(x, x * 2)"},
		{name: "shadowed by an inner variable", content: "[1].map(x, [2].map(x, x))", want: []string{"x 0:8-9"}},
		{name: "first of two variables", content: "{'a': 1}.all(k, v, v > 0)"},
		{name: "underscore", content: "[1, 2].all(_x, true)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			celPath := filepath.Join(t.TempDir(), "a.cel")
			conn := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{Extensions: []string{"bindings", "comprehensions"}})
			initializeServer(t, conn, "")
			var got []string
			for _, d := range openAndDiagnose(t, conn, celPath, tt.content) {
				ok.Equal(t, d.Severity, protocol.DiagnosticSeverityHint)
				ok.Equal(t, d.Tags.Slice(), []protocol.DiagnosticTag{protocol.DiagnosticTagUnnecessary})
				name := strings.TrimSuffix(strings.TrimPrefix(diagMessage(d), "'"), "' is never used")
				got = append(got, fmt.Sprintf("%s %d:%d-%d", name, d.Range.Start.Line, d.Range.Start.Character, d.Range.End.Character))
			}
			ok.Equal(t, got, tt.want)
		})
	}
}

// --- Clean (no diagnostic) tests ---

func TestDiagnosticsClean(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		file string
	}{
		{"empty", "empty.cel"},
		{"whitespace", "whitespace.cel"},
		{"integer arithmetic", "int_arithmetic.cel"},
		{"integer comparison", "int_comparison.cel"},
		{"bool logic", "bool_logic.cel"},
		{"bool negation", "bool_negation.cel"},
		{"string concatenation", "string_concat.cel"},
		{"string size", "string_size.cel"},
		{"string startsWith", "string_startswith.cel"},
		{"string endsWith", "string_endswith.cel"},
		{"string contains", "string_contains.cel"},
		{"string matches", "string_matches.cel"},
		{"function size", "function_size.cel"},
		{"list literal", "list_literal.cel"},
		{"map literal", "map_literal.cel"},
		{"list index", "list_index.cel"},
		{"map index", "map_index.cel"},
		{"list membership", "list_membership.cel"},
		{"map membership", "map_membership.cel"},
		{"ternary", "ternary.cel"},
		{"int conversion", "int_conversion.cel"},
		{"uint conversion", "uint_conversion.cel"},
		{"double conversion", "double_conversion.cel"},
		{"string conversion", "string_conversion.cel"},
		{"bool conversion", "bool_conversion.cel"},
		{"bytes conversion", "bytes_conversion.cel"},
		{"type function", "type_function.cel"},
		{"duration", "duration.cel"},
		{"duration arithmetic", "duration_arithmetic.cel"},
		{"timestamp", "timestamp.cel"},
		{"timestamp accessor", "timestamp_accessor.cel"},
		{"nested arithmetic", "nested_arithmetic.cel"},
		{"unary minus", "unary_minus.cel"},
		{"all macro", "all_macro.cel"},
		{"exists macro", "exists_macro.cel"},
		{"exists_one macro", "exists_one_macro.cel"},
		{"map macro", "map_macro.cel"},
		{"filter macro", "filter_macro.cel"},
		{"has macro", "has_macro.cel"},
		{"nested macros", "nested_macros.cel"},
		{"empty list", "empty_list.cel"},
		{"empty map", "empty_map.cel"},
		{"null literal", "null_literal.cel"},
		{"bytes literal", "bytes_literal.cel"},
		{"multiline valid", "multiline_valid.cel"},
		{"double literal", "double_literal.cel"},
		{"uint literal", "uint_literal.cel"},
		{"mixed list types", "mixed_list.cel"},
		{"mixed map values", "mixed_map_values.cel"},
		{"clean", "clean.cel"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			ok.True(t, len(diags) == 0)
		})
	}
}

// --- Position tests ---

func TestDiagnosticsParseErrorPositions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		file     string
		wantLine uint32
		wantCol  uint32
	}{
		{"error at end of line", "unexpected_eof.cel", 0, 3},
		{"error at start", "unexpected_comma.cel", 0, 0},
		{"error on third line", "multiline_parse_error.cel", 2, 0},
		{"unclosed paren at end", "unclosed_paren.cel", 0, 6},
		{"unclosed paren multiline", "unclosed_paren_multiline.cel", 3, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			ok.True(t, len(diags) > 0)
			first := diags[0]
			ok.Equal(t, first.Range.Start.Line, tt.wantLine)
			ok.Equal(t, first.Range.Start.Character, tt.wantCol)
			ok.Equal(t, first.Severity, protocol.DiagnosticSeverityError)
		})
	}
}

func TestDiagnosticsTypeCheckPositions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		file     string
		wantLine uint32
		wantCol  uint32
	}{
		{"undeclared at start", "undeclared_variable.cel", 0, 0},
		{"operator mismatch", "int_plus_string.cel", 0, 2},
		{"multiple undeclared first", "multiple_undeclared.cel", 0, 0},
		{"method arg error", "contains_int_arg.cel", 0, 16},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.file)
			diags := pullDiagnostics(t, conn, uri)

			ok.True(t, len(diags) > 0)
			first := diags[0]
			ok.Equal(t, first.Range.Start.Line, tt.wantLine)
			ok.Equal(t, first.Range.Start.Character, tt.wantCol)
			ok.Equal(t, first.Severity, protocol.DiagnosticSeverityWarning)
		})
	}
}

// --- Range tests ---

func TestDiagnosticsUnicodeRangeUsesUTF16Columns(t *testing.T) {
	t.Parallel()

	// The ')' is the 11th rune and the 14th byte, but begins at the 12th
	// UTF-16 code unit, since the emoji takes two.
	diags, err := lsp.Check(`"🎉" + 1 + )`, lsp.Options{})
	if err != nil {
		t.Fatal(err)
	}

	ok.True(t, len(diags) > 0)
	ok.Equal(t, diags[0].Col, 12)
	ok.Equal(t, diags[0].EndCol, 13)
}

func TestDiagnosticsRangeEndsAtEndOfLine(t *testing.T) {
	t.Parallel()

	conn, uri := openDiagFile(t, "int_plus_string.cel")
	diags := pullDiagnostics(t, conn, uri)

	ok.True(t, len(diags) > 0)
	d := diags[0]
	ok.Equal(t, d.Range.Start.Line, uint32(0))
	ok.Equal(t, d.Range.End.Line, uint32(0))
	ok.Equal(t, d.Range.End.Character, uint32(11))
}

func TestDiagnosticsRangeSameLine(t *testing.T) {
	t.Parallel()

	conn, uri := openDiagFile(t, "multiline_parse_error.cel")
	diags := pullDiagnostics(t, conn, uri)

	ok.True(t, len(diags) > 0)
	d := diags[0]
	ok.Equal(t, d.Range.Start.Line, d.Range.End.Line)
}

// --- Multiple diagnostics tests ---

func TestDiagnosticsMultipleUndeclared(t *testing.T) {
	t.Parallel()

	conn, uri := openDiagFile(t, "three_undeclared.cel")
	diags := pullDiagnostics(t, conn, uri)

	ok.Equal(t, len(diags), 3)

	messages := diagMessages(diags)
	ok.True(t, containsSubstring(messages, "'x'"))
	ok.True(t, containsSubstring(messages, "'y'"))
	ok.True(t, containsSubstring(messages, "'z'"))

	ok.Equal(t, diags[0].Range.Start.Character, uint32(0)) // x
	ok.Equal(t, diags[1].Range.Start.Character, uint32(4)) // y
	ok.Equal(t, diags[2].Range.Start.Character, uint32(8)) // z
}

func TestDiagnosticsMultipleParseErrors(t *testing.T) {
	t.Parallel()

	conn, uri := openDiagFile(t, "unterminated_string.cel")
	diags := pullDiagnostics(t, conn, uri)

	ok.True(t, len(diags) >= 2)
	for _, d := range diags {
		ok.Equal(t, d.Severity, protocol.DiagnosticSeverityError)
	}
}

// --- On-change lifecycle tests ---

func TestDiagnosticsOnChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		startFile  string
		startSev   protocol.DiagnosticSeverity // 0 means expect no diagnostics
		changeText string
		changeSev  protocol.DiagnosticSeverity // 0 means expect no diagnostics
		changeMsg  string                      // substring to check in changed diagnostics (if any)
	}{
		{
			name:       "clean to parse error to clean",
			startFile:  "clean.cel",
			startSev:   0,
			changeText: "1 +",
			changeSev:  protocol.DiagnosticSeverityError,
		},
		{
			name:       "clean to type error",
			startFile:  "clean.cel",
			startSev:   0,
			changeText: `1 + "hello"`,
			changeSev:  protocol.DiagnosticSeverityWarning,
			changeMsg:  "'+'",
		},
		{
			name:       "parse error to type error",
			startFile:  "unexpected_eof.cel",
			startSev:   protocol.DiagnosticSeverityError,
			changeText: `1 + "hello"`,
			changeSev:  protocol.DiagnosticSeverityWarning,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, uri := openDiagFile(t, tt.startFile)
			diags := pullDiagnostics(t, conn, uri)

			if tt.startSev == 0 {
				ok.Equal(t, len(diags), 0)
			} else {
				if !ok.True(t, len(diags) > 0) {
					return
				}
				ok.Equal(t, diags[0].Severity, tt.startSev)
			}

			err := conn.Notify(t.Context(), "textDocument/didChange", protocol.DidChangeTextDocumentParams{
				TextDocument: protocol.VersionedTextDocumentIdentifier{
					TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri},
					Version:                2,
				},
				ContentChanges: []protocol.TextDocumentContentChangeEvent{
					&protocol.TextDocumentContentChangeWholeDocument{Text: tt.changeText},
				},
			})
			ok.MustNoError(t, err)

			diags = pullDiagnostics(t, conn, uri)
			if tt.changeSev == 0 {
				ok.Equal(t, len(diags), 0)
			} else {
				if !ok.True(t, len(diags) > 0) {
					return
				}
				ok.Equal(t, diags[0].Severity, tt.changeSev)
				if tt.changeMsg != "" {
					ok.True(t, strings.Contains(diagMessage(diags[0]), tt.changeMsg))
				}
			}
		})
	}
}

// --- Pull for unknown file ---

func TestDiagnosticsPullUnknownFile(t *testing.T) {
	t.Parallel()

	conn, _ := openDiagFile(t, "clean.cel")
	ok.Equal(t, len(pullDiagnostics(t, conn, "file:///nonexistent.cel")), 0)
}

// --- Push diagnostics tests ---

// diagnosticCollector captures publishDiagnostics notifications from the server.
type diagnosticCollector struct {
	protocol.UnimplementedClient

	mu          sync.Mutex
	diagnostics []protocol.PublishDiagnosticsParams
	ch          chan struct{}
}

func newDiagnosticCollector() *diagnosticCollector {
	return &diagnosticCollector{ch: make(chan struct{}, 100)}
}

func (dc *diagnosticCollector) PublishDiagnostics(_ context.Context, params *protocol.PublishDiagnosticsParams) error {
	dc.mu.Lock()
	dc.diagnostics = append(dc.diagnostics, *params)
	dc.mu.Unlock()
	select {
	case dc.ch <- struct{}{}:
	default:
	}
	return nil
}

func (dc *diagnosticCollector) waitForDiagnostics(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		dc.mu.Lock()
		got := len(dc.diagnostics)
		dc.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-dc.ch:
		case <-deadline:
			ok.Equal(t, got, n)
			return
		}
	}
}

func (dc *diagnosticCollector) count() int {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return len(dc.diagnostics)
}

func (dc *diagnosticCollector) latest() protocol.PublishDiagnosticsParams {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.diagnostics[len(dc.diagnostics)-1]
}

func TestDiagnosticsPushOnOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dc := newDiagnosticCollector()
	clientRPC := newLSPClient(t, dc, lsp.Options{})

	var initResult protocol.InitializeResult
	_, err := clientRPC.Call(ctx, "initialize", protocol.InitializeParams{}, &initResult)
	ok.MustNoError(t, err)
	err = clientRPC.Notify(ctx, "initialized", protocol.InitializedParams{})
	ok.MustNoError(t, err)

	testURI := lspuri.URI("file:///test.cel")

	err = clientRPC.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        testURI,
			LanguageID: "cel",
			Version:    1,
			Text:       "1 +",
		},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 1)
	params := dc.latest()
	ok.Equal(t, string(params.URI), string(testURI))
	ok.True(t, len(params.Diagnostics) > 0)
	ok.Equal(t, params.Diagnostics[0].Severity, protocol.DiagnosticSeverityError)
}

func TestDiagnosticsPushOnChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dc := newDiagnosticCollector()
	clientRPC := newLSPClient(t, dc, lsp.Options{})

	var initResult protocol.InitializeResult
	_, err := clientRPC.Call(ctx, "initialize", protocol.InitializeParams{}, &initResult)
	ok.MustNoError(t, err)
	err = clientRPC.Notify(ctx, "initialized", protocol.InitializedParams{})
	ok.MustNoError(t, err)

	testURI := lspuri.URI("file:///test.cel")

	// Open with valid content.
	err = clientRPC.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        testURI,
			LanguageID: "cel",
			Version:    1,
			Text:       "1 + 2",
		},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 1)
	ok.Equal(t, len(dc.latest().Diagnostics), 0)

	// Change to invalid content.
	err = clientRPC.Notify(ctx, "textDocument/didChange", protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: testURI},
			Version:                2,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: "1 +"},
		},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 2)
	params := dc.latest()
	ok.True(t, len(params.Diagnostics) > 0)
	ok.Equal(t, params.Diagnostics[0].Severity, protocol.DiagnosticSeverityError)

	// Change back to valid.
	err = clientRPC.Notify(ctx, "textDocument/didChange", protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: testURI},
			Version:                3,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: "1 + 2"},
		},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 3)
	ok.Equal(t, len(dc.latest().Diagnostics), 0)
}

func TestDiagnosticsClearedOnClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dc := newDiagnosticCollector()
	clientRPC := newLSPClient(t, dc, lsp.Options{})

	var initResult protocol.InitializeResult
	_, err := clientRPC.Call(ctx, "initialize", protocol.InitializeParams{}, &initResult)
	ok.MustNoError(t, err)
	err = clientRPC.Notify(ctx, "initialized", protocol.InitializedParams{})
	ok.MustNoError(t, err)

	testURI := lspuri.URI("file:///test.cel")

	err = clientRPC.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        testURI,
			LanguageID: "cel",
			Version:    1,
			Text:       "1 +",
		},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 1)
	ok.True(t, len(dc.latest().Diagnostics) > 0)

	// Closing the document has to retract what was published for it: the
	// client keeps showing the last set it was sent until the server replaces
	// it.
	err = clientRPC.Notify(ctx, "textDocument/didClose", protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
	})
	ok.MustNoError(t, err)

	dc.waitForDiagnostics(t, 2)
	params := dc.latest()
	ok.Equal(t, string(params.URI), string(testURI))
	ok.Equal(t, len(params.Diagnostics), 0)
}

// --- Comprehensive file test ---

func TestDiagnosticsComprehensive(t *testing.T) {
	t.Parallel()

	testPath, err := filepath.Abs("testdata/hover/comprehensive.cel")
	ok.MustNoError(t, err)

	conn, uri := setupDiagServer(t, testPath)
	diags := pullDiagnostics(t, conn, uri)

	ok.True(t, len(diags) > 0)
	for _, d := range diags {
		ok.Equal(t, d.Severity, protocol.DiagnosticSeverityWarning)
		ok.Equal(t, diagSource(d), "cells")
	}
}

// --- Server capabilities test ---

func TestDiagnosticsCapabilities(t *testing.T) {
	t.Parallel()

	clientRPC := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})

	var result protocol.InitializeResult
	_, err := clientRPC.Call(t.Context(), "initialize", protocol.InitializeParams{}, &result)
	ok.MustNoError(t, err)

	// Push diagnostics by default — DiagnosticProvider is not advertised to
	// avoid clients using both push and pull simultaneously.
	ok.True(t, result.Capabilities.DiagnosticProvider == nil)
}

// A client that asks for pull diagnostics gets the capability advertised and
// nothing pushed, since a client doing both shows every diagnostic twice.
func TestDiagnosticsPullOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dc := newDiagnosticCollector()
	clientRPC := newLSPClient(t, dc, lsp.Options{})

	var initResult protocol.InitializeResult
	_, err := clientRPC.Call(ctx, "initialize", protocol.InitializeParams{
		InitializationOptions: protocol.LSPAny(`{"pullDiagnostics": true}`),
	}, &initResult)
	ok.MustNoError(t, err)
	ok.True(t, initResult.Capabilities.DiagnosticProvider != nil)
	ok.MustNoError(t, clientRPC.Notify(ctx, "initialized", protocol.InitializedParams{}))

	testURI := lspuri.URI("file:///test.cel")
	ok.MustNoError(t, clientRPC.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: testURI, LanguageID: "cel", Version: 1, Text: "1 +",
		},
	}))

	// Pulling round-trips, and dispatch is in wire order, so the didOpen that
	// would have pushed has certainly been handled by the time this returns.
	var report protocol.RelatedFullDocumentDiagnosticReport
	_, err = clientRPC.Call(ctx, "textDocument/diagnostic", protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
	}, &report)
	ok.MustNoError(t, err)
	ok.True(t, len(report.Items) > 0)

	ok.Equal(t, dc.count(), 0)

	// Closing publishes nothing either: there is no push to retract.
	ok.MustNoError(t, clientRPC.Notify(ctx, "textDocument/didClose", protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
	}))
	_, err = clientRPC.Call(ctx, "textDocument/diagnostic", protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: testURI},
	}, &report)
	ok.MustNoError(t, err)
	ok.Equal(t, dc.count(), 0)
}
