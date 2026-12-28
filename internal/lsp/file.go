package lsp

import (
	"path/filepath"
	"slices"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/containers"
	"cel.dev/cel-go/common/decls"
	"cel.dev/cel-go/common/types/ref"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// fileURI returns the URI of the file at path. A relative path is resolved
// against the working directory: [uri.File] would root it at "/" instead.
func fileURI(path string) uri.URI {
	// Abs fails only without a working directory, where a relative path names
	// no file.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return uri.File(path)
}

// file tracks a single open document.
//
// A file's content is immutable: DidChange installs a replacement rather than
// writing to the value already in the map, so a handler that took a *file out
// of the map holds a consistent snapshot, and the parse below stays valid for
// as long as the value does.
type file struct {
	uri     uri.URI
	version int32
	content string

	// The parse and type-check of content, computed on first use. Every
	// feature needs the same AST, and there is no point in redoing that work
	// once per request against an unchanged document.
	//
	// Both are keyed by the environment they were produced under, since an
	// extension can add macros the parser recognizes as well as declarations
	// the checker needs. Reloading a configuration builds a new environment,
	// which is what makes these caches fall away with it.
	parsedEnv   *cel.Env
	parsed      *cel.Ast
	parseIssues *cel.Issues
	checkedEnv  *cel.Env
	checked     *cel.Ast
	checkIssues *cel.Issues

	// The expression's value without input, keyed the same way; see
	// constantValue.
	evaluatedEnv *cel.Env
	constant     ref.Val
	isConstant   bool
}

// parse parses the file's content, returning the AST — nil if the content does
// not parse — and the issues the parser reported.
func (f *file) parse(celEnv *cel.Env) (*cel.Ast, *cel.Issues) {
	if f.parsedEnv != celEnv {
		f.parsedEnv = celEnv
		f.parsed = nil
		parsed, issues := celEnv.Parse(f.content)
		f.parseIssues = issues
		if issues.Err() == nil {
			f.parsed = parsed
		}
	}
	return f.parsed, f.parseIssues
}

// check type-checks the file, returning the checked AST — nil if the content
// does not parse or does not type-check — and the issues the checker reported,
// which are nil when the content never got as far as being checked.
func (f *file) check(celEnv *cel.Env) (*cel.Ast, *cel.Issues) {
	if f.checkedEnv != celEnv {
		f.checkedEnv = celEnv
		f.checked, f.checkIssues = nil, nil
		if parsed, _ := f.parse(celEnv); parsed != nil {
			// Checking rewrites the AST it is given in place, folding a
			// qualified name like google.protobuf.Duration into one
			// identifier. Check a parse of its own, so that the AST every
			// feature walks keeps the shape the source was written in;
			// parsing is deterministic, so the IDs of the two agree.
			fresh, _ := celEnv.Parse(f.content)
			checked, issues := celEnv.Check(fresh)
			f.checkIssues = issues
			if issues.Err() == nil {
				f.checked = checked
			}
		}
	}
	return f.checked, f.checkIssues
}

// ast returns the file's parsed AST in cel-go's native representation, or nil
// if the content does not parse.
func (f *file) ast(celEnv *cel.Env) *celast.AST {
	parsed, _ := f.parse(celEnv)
	if parsed == nil {
		return nil
	}
	return parsed.NativeRep()
}

// offsetAt converts an LSP position to a byte offset into the file, reporting
// false if the position does not fall inside the content.
func (f *file) offsetAt(pos protocol.Position) (int, bool) {
	offset := lineColToByteOffset(f.content, pos.Line, pos.Character)
	if offset >= len(f.content) {
		return -1, false
	}
	return offset, true
}

// identifierAt returns the identifier-like element at pos along with the
// file's AST, or nil if the file does not parse or there is no identifier
// there. References, document highlights and renames all start here.
func (f *file) identifierAt(celEnv *cel.Env, pos protocol.Position) (*celast.AST, *identifierInfo) {
	nativeAST := f.ast(celEnv)
	if nativeAST == nil {
		return nil, nil
	}
	offset, ok := f.offsetAt(pos)
	if !ok {
		return nil, nil
	}

	sourceInfo := nativeAST.SourceInfo()
	if info := findIdentifierAtPosition(nativeAST.Expr(), sourceInfo, f.content, offset); info != nil {
		return variableOrNil(celEnv, nativeAST, info)
	}

	// Nothing in the AST covers the offset. A loop variable's declaration is
	// the usual reason: macro expansion can leave it without a source range.
	// Take the word under the cursor and look for it in the AST by name.
	start, end := offset, offset
	for start > 0 && isIdentifierChar(rune(f.content[start-1])) {
		start--
	}
	for end < len(f.content) && isIdentifierChar(rune(f.content[end])) {
		end++
	}
	if start == end {
		return nil, nil
	}
	info := findIdentifierByName(nativeAST.Expr(), sourceInfo, f.content, f.content[start:end], offset)
	if info == nil {
		return nil, nil
	}
	return variableOrNil(celEnv, nativeAST, info)
}

// variableOrNil returns nativeAST and info, unless info is an identifier that
// names something the environment declares rather than a variable: a type
// like int, the start of a qualified type, enum value or variable like
// google.protobuf.NullValue.NULL_VALUE or hmac.HS256, or the namespace of a
// function like math.greatest. None of those is this file's to rename, and
// none has occurrences to find beyond its own spelling.
func variableOrNil(celEnv *cel.Env, nativeAST *celast.AST, info *identifierInfo) (*celast.AST, *identifierInfo) {
	if info.kind != identifierKindTopLevel {
		return nativeAST, info
	}
	root := nativeAST.Expr()
	if _, isLoopVar := determineIdentifierScope(info.exprID, root).(loopVarScope); isLoopVar {
		return nativeAST, info
	}

	provider := celEnv.CELTypeProvider()
	_, declared := provider.FindIdent(info.name)
	celast.PreOrderVisit(root, celast.NewExprVisitor(func(e celast.Expr) {
		switch {
		case declared:
		case e.Kind() == celast.SelectKind && chainRootID(e) == info.exprID:
			if name, ok := containers.ToQualifiedName(e); ok {
				_, declared = provider.FindIdent(name)
				declared = declared || slices.ContainsFunc(celEnv.Variables(), func(v *decls.VariableDecl) bool {
					return v.Name() == name
				})
			}
		case e.Kind() == celast.CallKind && e.AsCall().IsMemberFunction() && chainRootID(e.AsCall().Target()) == info.exprID:
			if namespace, ok := containers.ToQualifiedName(e.AsCall().Target()); ok {
				declared = celEnv.HasFunction(namespace + "." + e.AsCall().FunctionName())
			}
		}
	}))
	if declared {
		return nil, nil
	}
	return nativeAST, info
}

// chainRootID returns the ID of the identifier a chain of field selections
// such as a.b.c starts from, or 0 if expr is not such a chain.
func chainRootID(expr celast.Expr) int64 {
	for expr.Kind() == celast.SelectKind {
		expr = expr.AsSelect().Operand()
	}
	if expr.Kind() != celast.IdentKind {
		return 0
	}
	return expr.ID()
}

// identifierOccurrencesAt returns the ranges of every occurrence of the
// identifier at pos, within the scope that identifier belongs to.
func (f *file) identifierOccurrencesAt(celEnv *cel.Env, pos protocol.Position) (*identifierInfo, []protocol.Range) {
	nativeAST, info := f.identifierAt(celEnv, pos)
	if info == nil {
		return nil, nil
	}
	s := determineIdentifierScope(info.exprID, nativeAST.Expr())
	return info, identifierOccurrences(nativeAST.Expr(), nativeAST.SourceInfo(), f.content, s, info.name)
}
