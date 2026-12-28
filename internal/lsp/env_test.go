package lsp_test

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"go.vanburen.xyz/cells/internal/lsp"
	"go.vanburen.xyz/ok"
	"google.golang.org/protobuf/types/descriptorpb"
)

// writeConfig writes a CEL environment configuration to a temporary file and
// returns its path.
func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cel.yaml")
	ok.MustNoError(t, os.WriteFile(path, []byte(yaml), 0o600))
	return path
}

// relativePath returns path relative to the working directory.
func relativePath(t *testing.T, path string) string {
	t.Helper()
	wd, err := os.Getwd()
	ok.MustNoError(t, err)
	rel, err := filepath.Rel(wd, path)
	ok.MustNoError(t, err)
	return rel
}

// loadOptions writes a configuration and returns Options naming it.
func loadOptions(t *testing.T, yaml string) lsp.Options {
	t.Helper()
	return lsp.Options{ConfigPath: writeConfig(t, yaml)}
}

func TestConfigDeclaresVariables(t *testing.T) {
	t.Parallel()

	opts := loadOptions(t, `
name: test
container: acme.v1
variables:
  - name: count
    type: "int"
  - name: request
    type: "map<string, dyn>"
`)

	tests := []struct {
		name string
		expr string
		want string // "" means the expression checks cleanly
	}{
		{"declared_variable", "count > 1", ""},
		{"declared_map_access", `request.method == "GET"`, ""},
		{"type_error", `count + "x"`, "no matching overload"},
		{"undeclared_variable", "nosuchvar > 1", "undeclared reference to 'nosuchvar' (in container 'acme.v1')"},
		{"misspelled_function", "sise([1])", "undeclared reference to 'sise' (in container 'acme.v1') (did you mean 'size'?)"},
		{"misspelled_extension_function", "optional.off(1)", "undeclared reference to 'optional.off' (did you mean 'optional.of'?, enable the `optional` extension)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			diags, err := lsp.Check(tt.expr, opts)
			ok.MustNoError(t, err)
			if tt.want == "" {
				ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
				return
			}
			if !ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags)) {
				return
			}
			ok.True(t, strings.Contains(diags[0].Message, tt.want), ok.Sprintf("message: %q", diags[0].Message))
		})
	}
}

// A configuration says what the expressions are allowed to name, so a failure
// to type-check against it is an error rather than the warning cells reports
// when it has been told nothing.
func TestConfigMakesCheckDiagnosticsErrors(t *testing.T) {
	t.Parallel()

	const expr = `count + "x"`

	withConfig := loadOptions(t, `
name: test
variables:
  - name: count
    type: "int"
`)
	diags, err := lsp.Check(expr, withConfig)
	ok.MustNoError(t, err)
	if ok.Equal(t, len(diags), 1) {
		ok.Equal(t, diags[0].Severity, "error")
	}

	// Without declarations "count" is undeclared, which is not something cells
	// can distinguish from a name it was never told about, so the same
	// expression is only a warning.
	diags, err = lsp.Check(expr, lsp.Options{})
	ok.MustNoError(t, err)
	if ok.Equal(t, len(diags), 1) {
		ok.Equal(t, diags[0].Severity, "warning")
		ok.True(t, strings.Contains(diags[0].Message, "undeclared reference"), ok.Sprintf("message: %q", diags[0].Message))
	}
}

// cells reads SourceInfo.MacroCalls() for hover and rename, so macro call
// tracking has to survive a configuration that disables it. Nothing errors
// when it does not — a macro simply stops being recognized — so the option
// order in newCELEnv is pinned here.
func TestConfigCannotDisableMacroCallTracking(t *testing.T) {
	t.Parallel()

	const expr = "[1, 2].map(x, x * 2)"
	opts := loadOptions(t, `
name: test
features:
  - name: cel.feature.macro_call_tracking
    enabled: false
`)

	// The loop variable is only renameable while the macro is still in call
	// form, which is what the tracking preserves.
	renamed, err := lsp.Rename(expr, 1, 12, "y", opts)
	ok.MustNoError(t, err)
	ok.Equal(t, renamed, "[1, 2].map(y, y * 2)")

	hover, err := lsp.Hover(expr, 1, 8, opts)
	ok.MustNoError(t, err)
	ok.True(t, strings.Contains(hover, "`map`"), ok.Sprintf("hover: %q", hover))
}

// Extensions named in a configuration resolve by the same names the --ext flag
// takes, including the ones cel-go's own factory does not know.
func TestConfigExtensions(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		expr string
	}{
		// cel-go's factory knows this one.
		{"strings", `"a,b".split(",")[0] == "a"`},
		// These four it does not; cells answers for them.
		{"network", `isIP("1.2.3.4")`},
		{"comprehensions", `[1, 2].transformList(i, v, v * 2) == [2, 4]`},
		{"jwt", `jwt.Token{issuer: "a"}.issuer == "a"`},
		// regex needs optional types installed first, which cells arranges.
		{"regex", `regex.extract("hello", "h(.*)o").hasValue()`},
		// cel-go resolves this one itself; optFlatMap is in its newest
		// version but not its first.
		{"optional", `optional.of(1).optFlatMap(v, optional.of(v)).hasValue()`},
		// cel-go's names for an extension get its newest version too;
		// reverse() is not in the first version of strings.
		{"cel.lib.ext.strings", `"abc".reverse() == "cba"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := loadOptions(t, "name: test\nextensions:\n  - name: "+tt.name+"\n")
			diags, err := lsp.Check(tt.expr, opts)
			ok.MustNoError(t, err)
			ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
		})
	}
}

// The --ext flag adds to whatever a configuration already asks for rather than
// replacing it.
func TestExtensionsAddToConfig(t *testing.T) {
	t.Parallel()

	opts := loadOptions(t, `
name: test
extensions:
  - name: math
`)
	opts.Extensions = []string{"strings"}

	diags, err := lsp.Check(`math.greatest(1, 2) == 2 && "a,b".split(",")[0] == "a"`, opts)
	ok.MustNoError(t, err)
	ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
}

// An extension pinned to a version is left to cel-go, which can supply older
// versions; cells' own constructors are always the newest.
func TestConfigExtensionVersion(t *testing.T) {
	t.Parallel()

	// reverse() arrived in version 2 of the strings extension.
	const expr = `"abc".reverse() == "cba"`

	v1 := loadOptions(t, "name: test\nextensions:\n  - name: strings\n    version: 1\n")
	diags, err := lsp.Check(expr, v1)
	ok.MustNoError(t, err)
	ok.True(t, len(diags) > 0, ok.Sprintf("diagnostics: %v", diags))

	latest := loadOptions(t, "name: test\nextensions:\n  - name: strings\n    version: latest\n")
	diags, err = lsp.Check(expr, latest)
	ok.MustNoError(t, err)
	ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
}

func TestConfigUnknownNames(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		config string
		// want is each part of the error, which is empty for a configuration
		// that loads.
		want []string
	}{
		// The name cells uses, and the names it accepts.
		"extension": {
			config: "extensions:\n  - name: nope\n",
			want:   []string{`unknown CEL extension "nope"`, "available:"},
		},
		"feature": {
			config: "features:\n  - name: cel.feature.nope\n    enabled: true\n",
			want:   []string{`unknown CEL feature "cel.feature.nope"`},
		},
		"limit": {
			config: "limits:\n  - name: cel.limit.nope\n    value: 10\n",
			want:   []string{`unknown CEL limit "cel.limit.nope"`},
		},
		"validator": {
			config: "validators:\n  - name: cel.validator.nope\n",
			want:   []string{`unknown CEL validator "cel.validator.nope"`},
		},
		"known": {
			config: "features:\n" +
				"  - name: cel.feature.cross_type_numeric_comparisons\n    enabled: true\n" +
				"  - name: cel.feature.backtick_escape_syntax\n    enabled: false\n" +
				"limits:\n" +
				"  - name: cel.limit.expression_code_points\n    value: 4096\n" +
				"  - name: cel.limit.parse_error_recovery\n    value: 0\n" +
				"validators:\n  - name: cel.validator.homogeneous_literals\n",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := lsp.Check("1 < 2.5", loadOptions(t, "name: test\n"+tt.config))
			if len(tt.want) == 0 {
				ok.NoError(t, err)
				return
			}
			if !ok.True(t, err != nil) {
				return
			}
			for _, want := range tt.want {
				ok.True(t, strings.Contains(err.Error(), want), ok.Sprintf("error: %v", err))
			}
		})
	}
}

func TestLoadConfigErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing_file", func(t *testing.T) {
		t.Parallel()

		_, err := lsp.LoadConfig(filepath.Join(t.TempDir(), "absent.yaml"))
		ok.True(t, err != nil)
	})

	t.Run("malformed_yaml", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, "name: [unterminated\n")
		_, err := lsp.LoadConfig(path)
		if !ok.True(t, err != nil) {
			return
		}
		// The path is named, so the reader knows which file to fix.
		ok.True(t, strings.Contains(err.Error(), path), ok.Sprintf("error: %v", err))
	})

	t.Run("invalid_config", func(t *testing.T) {
		t.Parallel()

		// A variable with no type is not a usable declaration.
		path := writeConfig(t, "name: test\nvariables:\n  - name: x\n")
		_, err := lsp.LoadConfig(path)
		ok.True(t, err != nil)
	})
}

// Without a configuration, cells behaves exactly as it did before there was
// one: plain CEL, and check-phase diagnostics reported as warnings.
func TestNoConfigIsPlainCEL(t *testing.T) {
	t.Parallel()

	diags, err := lsp.Check(`1 + 2`, lsp.Options{})
	ok.MustNoError(t, err)
	ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))

	diags, err = lsp.Check(`request.method`, lsp.Options{})
	ok.MustNoError(t, err)
	if ok.Equal(t, len(diags), 1) {
		ok.Equal(t, diags[0].Severity, "warning")
	}
}

// A client points the server at a configuration with the "config" key in its
// initializationOptions, the same way it names extensions.
func TestInitializeConfig(t *testing.T) {
	t.Parallel()

	config := writeConfig(t, `
name: test
variables:
  - name: count
    type: "int"
`)

	// Without a configuration, "count" is undeclared and only a warning.
	diags := diagnosticsFor(t, nil, "", "count > 1")
	if ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags)) {
		ok.Equal(t, diags[0].Severity, protocol.DiagnosticSeverityWarning)
	}

	// With one, it is declared and there is nothing to report.
	diags = diagnosticsFor(t, nil, `{"config":`+quote(config)+`}`, "count > 1")
	ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))

	// And a type error against it is an error rather than a warning.
	diags = diagnosticsFor(t, nil, `{"config":`+quote(config)+`}`, `count + "x"`)
	if ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags)) {
		ok.Equal(t, diags[0].Severity, protocol.DiagnosticSeverityError)
	}
}

// An empty "config" clears whatever the server was started with, where
// omitting the key leaves it alone.
func TestInitializeConfigCleared(t *testing.T) {
	t.Parallel()

	diags := diagnosticsFor(t, nil, `{"config":""}`, "count > 1")
	if ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags)) {
		ok.Equal(t, diags[0].Severity, protocol.DiagnosticSeverityWarning)
	}
}

func TestInitializeConfigMissingFails(t *testing.T) {
	t.Parallel()

	clientRPC := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})
	var initResult protocol.InitializeResult
	_, err := clientRPC.Call(t.Context(), "initialize", protocol.InitializeParams{
		InitializationOptions: protocol.LSPAny(`{"config":"/no/such/cel.yaml"}`),
	}, &initResult)
	ok.ErrorContains(t, err, "/no/such/cel.yaml")
}

// quote renders s as a JSON string, so that a Windows-style path or a path
// with a quote in it survives being embedded in initializationOptions.
func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The server discovers a configuration for each document, so documents in
// differently configured directories are checked against different
// environments.
func TestServerDiscoversConfigPerDocument(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ok.MustNoError(t, os.WriteFile(filepath.Join(dir, lsp.ConfigFileName), []byte(`
name: outer
variables:
  - name: count
    type: "int"
`), 0o600))
	inner := filepath.Join(dir, "inner")
	ok.MustNoError(t, os.MkdirAll(inner, 0o700))
	ok.MustNoError(t, os.WriteFile(filepath.Join(inner, lsp.ConfigFileName), []byte(`
name: inner
variables:
  - name: other
    type: "int"
`), 0o600))

	conn := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})
	initializeServer(t, conn, "")

	// The outer document sees "count"...
	ok.Equal(t, len(openAndDiagnose(t, conn, filepath.Join(dir, "a.cel"), "count > 1")), 0)
	// ...and the inner one does not, because its own configuration wins.
	innerDiags := openAndDiagnose(t, conn, filepath.Join(inner, "b.cel"), "count > 1")
	if ok.Equal(t, len(innerDiags), 1, ok.Sprintf("diagnostics: %v", innerDiags)) {
		ok.True(t, strings.Contains(diagnosticMessage(innerDiags[0]), "count"),
			ok.Sprintf("message: %v", innerDiags[0].Message))
	}
}

// Editing a configuration takes effect without restarting the server: the
// environment built from it is rebuilt when the file on disk changes.
func TestServerReloadsChangedConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, lsp.ConfigFileName)
	ok.MustNoError(t, os.WriteFile(configPath, []byte("name: test\n"), 0o600))
	celPath := filepath.Join(dir, "a.cel")

	conn := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})
	initializeServer(t, conn, "")

	// Nothing is declared yet.
	diags := openAndDiagnose(t, conn, celPath, "count > 1")
	ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags))

	// Declare it, and ask again.
	ok.MustNoError(t, os.WriteFile(configPath, []byte(`
name: test
variables:
  - name: count
    type: "int"
`), 0o600))
	diags = diagnoseOpen(t, conn, celPath)
	ok.Equal(t, len(diags), 0, ok.Sprintf("diagnostics: %v", diags))
}

// Diagnostics already published are made good when the configuration they were
// judged against is edited, without the document itself being touched: the
// editor is left showing errors for a name the configuration now declares
// otherwise, or no errors under a configuration that no longer loads.
func TestServerRefreshesDiagnosticsAfterConfigChange(t *testing.T) {
	t.Parallel()

	const declaresCount = `
name: test
variables:
  - name: count
    type: "int"
`
	tests := []struct {
		name string
		// before and after are the configuration's content; an empty before
		// is no configuration at all.
		before, after string
		// watched has the client report the edit with
		// workspace/didChangeWatchedFiles, rather than leaving the server to
		// notice it at the next request about the document.
		watched bool
		// wantMessages are substrings of the messages republished after the
		// edit, one per diagnostic.
		wantMessages []string
	}{
		{
			name:   "declares the name",
			before: "name: test\n",
			after:  declaresCount,
		},
		{
			name:         "stops loading",
			before:       declaresCount,
			after:        "name: [unterminated\n",
			wantMessages: []string{lsp.ConfigFileName},
		},
		{
			name:    "declares the name, reported by the client",
			before:  "name: test\n",
			after:   declaresCount,
			watched: true,
		},
		{
			name:    "created above the document, reported by the client",
			after:   declaresCount,
			watched: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			dir := t.TempDir()
			configPath := filepath.Join(dir, lsp.ConfigFileName)
			if tt.before != "" {
				ok.MustNoError(t, os.WriteFile(configPath, []byte(tt.before), 0o600))
			}
			celURI := uri.File(filepath.Join(dir, "a.cel"))

			dc := newDiagnosticCollector()
			conn := newLSPClient(t, dc, lsp.Options{})
			initializeServer(t, conn, "")

			ok.MustNoError(t, conn.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{
					URI: celURI, LanguageID: "cel", Version: 1, Text: "count > 1",
				},
			}))
			dc.waitForDiagnostics(t, 1)
			published := dc.count()

			ok.MustNoError(t, os.WriteFile(configPath, []byte(tt.after), 0o600))

			if tt.watched {
				changeType := protocol.FileChangeTypeChanged
				if tt.before == "" {
					changeType = protocol.FileChangeTypeCreated
				}
				ok.MustNoError(t, conn.Notify(ctx, "workspace/didChangeWatchedFiles", protocol.DidChangeWatchedFilesParams{
					Changes: []protocol.FileEvent{{URI: uri.File(configPath), Type: changeType}},
				}))
			} else {
				// Any request that resolves the document's environment notices
				// the edit. This one is the request an editor makes without
				// being asked, as soon as the file is on screen again.
				var tokens protocol.SemanticTokens
				_, err := conn.Call(ctx, "textDocument/semanticTokens/full", protocol.SemanticTokensParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: celURI},
				}, &tokens)
				ok.MustNoError(t, err)
			}

			dc.waitForDiagnostics(t, published+1)
			params := dc.latest()
			ok.Equal(t, string(params.URI), string(celURI))
			messages := diagMessages(params.Diagnostics)
			if ok.Equal(t, len(messages), len(tt.wantMessages), ok.Sprintf("diagnostics: %v", messages)) {
				for i, want := range tt.wantMessages {
					ok.True(t, strings.Contains(messages[i], want), ok.Sprintf("message: %v", messages[i]))
				}
			}
		})
	}
}

// refreshRecorder is a client that supports the workspace refresh requests and
// records each one it receives.
type refreshRecorder struct {
	protocol.UnimplementedClient
	got chan string
}

func (r *refreshRecorder) PublishDiagnostics(context.Context, *protocol.PublishDiagnosticsParams) error {
	return nil
}

func (r *refreshRecorder) InlayHintRefresh(context.Context) error {
	r.got <- "inlayHint"
	return nil
}

func (r *refreshRecorder) SemanticTokensRefresh(context.Context) error {
	r.got <- "semanticTokens"
	return nil
}

func (r *refreshRecorder) DiagnosticRefresh(context.Context) error {
	r.got <- "diagnostic"
	return nil
}

func (r *refreshRecorder) TextDocumentContentRefresh(_ context.Context, params *protocol.TextDocumentContentRefreshParams) error {
	r.got <- "textDocumentContent " + string(params.URI)
	return nil
}

// What a client requests as a document changes and keeps until it next
// changes is requested again when the configuration it was computed under is
// edited, for each kind the client can be asked to refresh: inlay hints and
// semantic tokens, diagnostics when the client pulls them, and each rendered
// .proto file it has been sent, which is then rendered from the descriptor
// sets as they are now.
func TestServerRequestsRefreshAfterConfigChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pull    bool
		content bool
		want    []string
	}{
		{"push diagnostics", false, false, []string{"inlayHint", "semanticTokens"}},
		{"pull diagnostics", true, false, []string{"diagnostic", "inlayHint", "semanticTokens"}},
		{"proto content", false, true, []string{"inlayHint", "semanticTokens", "textDocumentContent cells-proto:/cells/test/request.proto"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			dir := t.TempDir()
			configPath := filepath.Join(dir, lsp.ConfigFileName)
			ok.MustNoError(t, os.WriteFile(configPath, []byte("name: test\n"), 0o600))
			celPath := filepath.Join(dir, "a.cel")

			recorder := &refreshRecorder{got: make(chan string, 10)}
			var opts lsp.Options
			if tt.content {
				opts.DescriptorSets = []string{writeDescriptorSet(t)}
			}
			conn := newLSPClient(t, recorder, opts)
			params := protocol.InitializeParams{
				Capabilities: protocol.ClientCapabilities{
					Workspace: &protocol.WorkspaceClientCapabilities{
						InlayHint:      &protocol.InlayHintWorkspaceClientCapabilities{RefreshSupport: new(true)},
						SemanticTokens: &protocol.SemanticTokensWorkspaceClientCapabilities{RefreshSupport: new(true)},
						Diagnostics:    &protocol.DiagnosticWorkspaceClientCapabilities{RefreshSupport: new(true)},
					},
				},
			}
			if tt.pull {
				params.InitializationOptions = protocol.LSPAny(`{"pullDiagnostics": true}`)
			}
			if tt.content {
				params.Capabilities.Workspace.TextDocumentContent = &protocol.TextDocumentContentClientCapabilities{}
			}
			var initResult protocol.InitializeResult
			_, err := conn.Call(ctx, "initialize", params, &initResult)
			ok.MustNoError(t, err)
			ok.MustNoError(t, conn.Notify(ctx, "initialized", protocol.InitializedParams{}))

			requestHints := func() {
				var hints []protocol.InlayHint
				_, err := conn.Call(ctx, "textDocument/inlayHint", protocol.InlayHintParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(celPath)},
				}, &hints)
				ok.MustNoError(t, err)
			}

			// Opening the document builds its environment for the first time,
			// which nothing the client holds depends on yet, so the requests
			// that follow have nothing to refresh.
			openAndDiagnose(t, conn, celPath, "items.all(x, x > 0)")
			requestHints()
			if tt.content {
				var result protocol.TextDocumentContentResult
				_, err := conn.Call(ctx, "workspace/textDocumentContent", protocol.TextDocumentContentParams{URI: requestProtoURI}, &result)
				ok.MustNoError(t, err)
				// A file no descriptor set describes is never sent, so there
				// is nothing of it to refresh.
				_, err = conn.Call(ctx, "workspace/textDocumentContent", protocol.TextDocumentContentParams{URI: "cells-proto:/cells/test/missing.proto"}, &result)
				ok.ErrorContains(t, err, "no descriptor set describes")
			}

			ok.MustNoError(t, os.WriteFile(configPath, []byte(`
name: test
variables:
  - name: items
    type_name: list
    params: [{type_name: int}]
`), 0o600))
			if tt.content {
				data, err := os.ReadFile(writeDescriptorSetWithout(t, func(file *descriptorpb.FileDescriptorProto) {
					file.MessageType[0].Field[0].Name = new("http_method")
				}))
				ok.MustNoError(t, err)
				ok.MustNoError(t, os.WriteFile(opts.DescriptorSets[0], data, 0o600))
			}
			requestHints()

			var got []string
			for range tt.want {
				select {
				case method := <-recorder.got:
					got = append(got, method)
				case <-time.After(5 * time.Second):
					t.Fatalf("refreshes: got %v, want %v", got, tt.want)
				}
			}
			slices.Sort(got)
			ok.Equal(t, got, tt.want)
			if tt.content {
				var result protocol.TextDocumentContentResult
				_, err := conn.Call(ctx, "workspace/textDocumentContent", protocol.TextDocumentContentParams{URI: requestProtoURI}, &result)
				ok.MustNoError(t, err)
				ok.True(t, strings.Contains(result.Text, "http_method"), ok.Sprintf("text: %s", result.Text))
				requestHints()
			}
			select {
			case method := <-recorder.got:
				t.Errorf("unexpected %s refresh", method)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// registrationRecorder is a client that records each registration it
// receives.
type registrationRecorder struct {
	protocol.UnimplementedClient
	got chan protocol.Registration
}

func (r *registrationRecorder) RegisterCapability(_ context.Context, params *protocol.RegistrationParams) error {
	for _, reg := range params.Registrations {
		r.got <- reg
	}
	return nil
}

// A client that watches files for the server is asked to watch every
// configuration in the workspace, and, when it accepts patterns anchored
// outside the workspace, the configuration and descriptor sets the server was
// told to use. One that does not watch files is asked for nothing.
func TestServerRegistersFileWatchers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "service.yaml")
	ok.MustNoError(t, os.WriteFile(configPath, []byte("name: test\n"), 0o600))
	descriptorPath := writeDescriptorSet(t)

	workspaceConfigs := map[string]any{"globPattern": "**/" + lsp.ConfigFileName}
	anchored := func(path string) map[string]any {
		return map[string]any{"globPattern": map[string]any{
			"baseUri": string(uri.File(filepath.Dir(path))),
			"pattern": filepath.Base(path),
		}}
	}
	tests := []struct {
		name         string
		capabilities *protocol.DidChangeWatchedFilesClientCapabilities
		want         []map[string]any // nil when nothing is registered
	}{
		{name: "no watching"},
		{
			name:         "workspace patterns",
			capabilities: &protocol.DidChangeWatchedFilesClientCapabilities{DynamicRegistration: new(true)},
			want:         []map[string]any{workspaceConfigs},
		},
		{
			name: "relative patterns",
			capabilities: &protocol.DidChangeWatchedFilesClientCapabilities{
				DynamicRegistration:    new(true),
				RelativePatternSupport: new(true),
			},
			want: []map[string]any{workspaceConfigs, anchored(descriptorPath), anchored(configPath)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			recorder := &registrationRecorder{got: make(chan protocol.Registration, 1)}
			conn := newLSPClient(t, recorder, lsp.Options{
				ConfigPath:     relativePath(t, configPath),
				DescriptorSets: []string{descriptorPath},
			})
			params := protocol.InitializeParams{
				Capabilities: protocol.ClientCapabilities{
					Workspace: &protocol.WorkspaceClientCapabilities{DidChangeWatchedFiles: tt.capabilities},
				},
			}
			var initResult protocol.InitializeResult
			_, err := conn.Call(ctx, "initialize", params, &initResult)
			ok.MustNoError(t, err)
			ok.MustNoError(t, conn.Notify(ctx, "initialized", protocol.InitializedParams{}))

			if tt.want == nil {
				select {
				case reg := <-recorder.got:
					t.Errorf("unexpected registration for %s", reg.Method)
				case <-time.After(100 * time.Millisecond):
				}
				return
			}
			var reg protocol.Registration
			select {
			case reg = <-recorder.got:
			case <-time.After(5 * time.Second):
				t.Fatal("no registration")
			}
			ok.Equal(t, reg.Method, "workspace/didChangeWatchedFiles")
			var options struct {
				Watchers []map[string]any `json:"watchers"`
			}
			ok.MustNoError(t, json.Unmarshal(reg.RegisterOptions, &options))
			ok.Equal(t, options.Watchers, tt.want)
		})
	}
}

// A configuration that does not load is reported against the document that
// depends on it, since nothing else in an editor would show it.
func TestServerReportsBrokenConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, lsp.ConfigFileName)
	ok.MustNoError(t, os.WriteFile(configPath, []byte("name: [unterminated\n"), 0o600))

	conn := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})
	initializeServer(t, conn, "")

	diags := openAndDiagnose(t, conn, filepath.Join(dir, "a.cel"), "1 + 1")
	if ok.Equal(t, len(diags), 1, ok.Sprintf("diagnostics: %v", diags)) {
		ok.Equal(t, diags[0].Severity, protocol.DiagnosticSeverityError)
		ok.True(t, strings.Contains(diagnosticMessage(diags[0]), configPath),
			ok.Sprintf("message: %v", diags[0].Message))
	}
}

// initializeServer completes the initialize handshake, sending initOptions as
// raw initializationOptions JSON when it is not empty.
func initializeServer(t *testing.T, conn jsonrpc2.Conn, initOptions string) {
	t.Helper()

	params := protocol.InitializeParams{}
	if initOptions != "" {
		params.InitializationOptions = protocol.LSPAny(initOptions)
	}
	var initResult protocol.InitializeResult
	_, err := conn.Call(t.Context(), "initialize", params, &initResult)
	ok.MustNoError(t, err)
	ok.MustNoError(t, conn.Notify(t.Context(), "initialized", protocol.InitializedParams{}))
}

// openAndDiagnose opens a document at path holding content and returns the
// diagnostics reported for it.
func openAndDiagnose(t *testing.T, conn jsonrpc2.Conn, path, content string) []protocol.Diagnostic {
	t.Helper()

	err := conn.Notify(t.Context(), "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        uri.File(path),
			LanguageID: "cel",
			Version:    1,
			Text:       content,
		},
	})
	ok.MustNoError(t, err)
	return diagnoseOpen(t, conn, path)
}

// diagnoseOpen pulls the diagnostics for an already-open document.
func diagnoseOpen(t *testing.T, conn jsonrpc2.Conn, path string) []protocol.Diagnostic {
	t.Helper()

	var report protocol.RelatedFullDocumentDiagnosticReport
	_, err := conn.Call(t.Context(), "textDocument/diagnostic", protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	}, &report)
	ok.MustNoError(t, err)
	return report.Items
}

// diagnosticMessage returns a diagnostic's message text.
func diagnosticMessage(d protocol.Diagnostic) string {
	message, _ := d.Message.(protocol.String)
	return string(message)
}

// Every request against a document whose configuration does not load must
// still answer. Only diagnostics have anything to say in that case, but none
// of the others may fall over.
func TestServerRequestsWithBrokenConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ok.MustNoError(t, os.WriteFile(filepath.Join(dir, lsp.ConfigFileName), []byte("name: [unterminated\n"), 0o600))
	celPath := filepath.Join(dir, "a.cel")

	conn := newLSPClient(t, protocol.UnimplementedClient{}, lsp.Options{})
	initializeServer(t, conn, "")

	docURI := uri.File(celPath)
	err := conn.Notify(t.Context(), "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: docURI, LanguageID: "cel", Version: 1, Text: "x + x",
		},
	})
	ok.MustNoError(t, err)

	doc := protocol.TextDocumentIdentifier{URI: docURI}
	pos := protocol.Position{Line: 0, Character: 0}
	for _, tt := range []struct {
		method string
		params any
	}{
		{"textDocument/hover", protocol.HoverParams{TextDocument: doc, Position: pos}},
		{"textDocument/completion", protocol.CompletionParams{TextDocument: doc, Position: pos}},
		{"textDocument/formatting", protocol.DocumentFormattingParams{TextDocument: doc}},
		{"textDocument/references", map[string]any{
			"textDocument": map[string]any{"uri": docURI},
			"position":     map[string]any{"line": 0, "character": 0},
			"context":      map[string]any{"includeDeclaration": true},
		}},
		{"textDocument/documentHighlight", protocol.DocumentHighlightParams{TextDocument: doc, Position: pos}},
		{"textDocument/rename", protocol.RenameParams{TextDocument: doc, Position: pos, NewName: "y"}},
		{"textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": docURI},
			"position":     map[string]any{"line": 0, "character": 0},
		}},
		{"textDocument/signatureHelp", protocol.SignatureHelpParams{TextDocument: doc, Position: pos}},
		{"textDocument/semanticTokens/full", protocol.SemanticTokensParams{TextDocument: doc}},
		{"textDocument/inlayHint", protocol.InlayHintParams{TextDocument: doc}},
		{"textDocument/codeAction", protocol.CodeActionParams{TextDocument: doc}},
		{"textDocument/linkedEditingRange", protocol.LinkedEditingRangeParams{TextDocument: doc, Position: pos}},
	} {
		t.Run(tt.method, func(t *testing.T) {
			var result any
			_, err := conn.Call(t.Context(), tt.method, tt.params, &result)
			ok.NoError(t, err)
		})
	}
}
