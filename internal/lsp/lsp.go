// Package lsp implements a language server for CEL (Common Expression Language).
//
// The main entry-point is the Serve() function, which creates a new LSP server
// communicating over stdin/stdout.
package lsp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"go.vanburen.xyz/cells/internal/version"
)

const serverName = "cells"

// Serve starts the LSP server, communicating over stdin/stdout.
// It blocks until the connection is closed.
//
// opts describe the environment to start with. A client that sends the
// corresponding key in its initialize request's initializationOptions
// overrides that part of it for the lifetime of the connection.
func Serve(opts Options) error {
	return ServeStream(context.Background(), stdinout{}, opts)
}

// stdinout wraps stdin/stdout into a ReadWriteCloser.
type stdinout struct{}

func (stdinout) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdinout) Write(p []byte) (int, error) { return os.Stdout.Write(p) }

// Close closes both directions of the wrapped stream. Closing only stdout
// would leave a concurrent blocked os.Stdin.Read() (e.g. the jsonrpc2 read
// loop, during connection teardown after a broken pipe) unable to ever
// return.
func (stdinout) Close() error {
	err := os.Stdin.Close()
	if writeErr := os.Stdout.Close(); err == nil {
		err = writeErr
	}
	return err
}

// ServeStream starts the LSP server over the given stream.
// Exposed for testing.
func ServeStream(ctx context.Context, rwc io.ReadWriteCloser, opts Options) error {
	s, err := newServer(opts)
	if err != nil {
		return err
	}

	stream := jsonrpc2.NewStream(rwc)
	conn := jsonrpc2.NewConn(stream, jsonrpc2.WithCodec(lspCodec{}))
	ctx = protocol.WithClient(ctx, protocol.ClientDispatcher(conn))

	// Dispatch synchronously (unlike protocol.NewServer's default, which wraps
	// every handler in jsonrpc2.AsyncHandler): cells relies on messages being
	// fully processed in wire order, e.g. a didOpen notification must finish
	// registering the file before a following hover/completion request reads
	// it back. cells never makes a server-initiated call awaiting a response
	// (only fire-and-forget notifications like publishDiagnostics), so
	// synchronous dispatch carries no deadlock risk.
	//
	// protocol.CancelHandler is deliberately omitted: it derives a
	// context.WithCancel from the per-request context, which assumes the
	// request has been async-released (and so cloned) per jsonrpc2's pooling
	// contract; under synchronous dispatch the request is recycled as soon as
	// the handler returns, racing that derivation. cells' requests complete
	// near-instantly, so $/cancelRequest support isn't worth the tradeoff.
	conn.Go(ctx, keepSession(os.Stderr, s.lifecycleGuard(protocol.ServerHandler(s, jsonrpc2.MethodNotFoundHandler))))
	<-conn.Done()
	return nil
}

// lspCodec mirrors go.lsp.dev/protocol's own (unexported) codec: it marshals
// and unmarshals LSP payloads through protocol.Marshal/Unmarshal so
// sealed-interface union values round-trip correctly, with a passthrough for
// already-encoded jsonrpc2.RawMessage values per the jsonrpc2.Codec contract.
type lspCodec struct{}

var _ jsonrpc2.Codec = lspCodec{}

func (lspCodec) Marshal(v any) ([]byte, error) {
	switch m := v.(type) {
	case jsonrpc2.RawMessage:
		if m == nil {
			return []byte("null"), nil
		}
		return m, nil
	case *jsonrpc2.RawMessage:
		if m == nil || *m == nil {
			return []byte("null"), nil
		}
		return *m, nil
	}
	return protocol.Marshal(v)
}

func (lspCodec) Unmarshal(data []byte, v any) error {
	if p, ok := v.(*jsonrpc2.RawMessage); ok {
		b := make(jsonrpc2.RawMessage, len(data))
		copy(b, data)
		*p = b
		return nil
	}
	return protocol.Unmarshal(data, v)
}

// server holds all of the LSP server's mutable state.
type server struct {
	protocol.UnimplementedServer

	mu    sync.Mutex
	files map[uri.URI]*file

	// envs holds the CEL environment for each configuration in use. It is
	// written by Initialize and mutated as documents are seen, and is
	// deliberately not guarded by mu — neither it nor its readers take the
	// lock. What makes that safe is ServeStream's synchronous dispatch: every
	// handler runs on one goroutine in wire order, and the LSP spec puts
	// initialize before any other request. Introducing an async handler would
	// invalidate this.
	envs *envCache

	// startOpts are the options the server was started with, which
	// initializationOptions overrides key by key.
	startOpts Options

	// publishedGeneration is the envCache generation the diagnostics the
	// client is currently showing were computed under. It is read and written
	// on the same terms as envs itself.
	publishedGeneration uint64

	// pullDiagnostics makes the client ask for diagnostics rather than be told
	// them. The two models are mutually exclusive here: a server that
	// advertises the pull capability and goes on publishing leaves clients
	// that do both showing every diagnostic twice.
	pullDiagnostics bool

	// completionLabelDetails is whether the client shows a completion item's
	// labelDetails, which it says when it initializes.
	completionLabelDetails bool

	// textDocumentContent is whether the client can open the .proto files
	// cells renders from its descriptor sets, which it says when it
	// initializes. Go to definition only points into them if it can.
	textDocumentContent bool

	// servedProtos are the rendered .proto files the client has been sent,
	// which it is asked to request again when the environment is rebuilt. It
	// is guarded by mu.
	servedProtos map[uri.URI]bool

	// refresh is which of the workspace refresh requests the client supports,
	// which it says when it initializes.
	refresh refreshSupport

	// watch is what the client supports of watching files for the server,
	// which it says when it initializes.
	watch watchSupport

	initialized atomic.Bool // set by Initialize; read by the lifecycle guard
	shutdown    atomic.Bool // set by Shutdown; read by Exit to pick its process exit code
}

// lifecycleGuard enforces the order the specification puts on a session:
// nothing before initialize, one initialize per connection, and nothing but
// exit once shutdown has been received. A client that keeps to that order
// never meets it.
//
// A call that breaks the order is refused with the code the specification
// names for it. A notification has nobody to answer, so it is dropped
// silently instead. Exit is exempt either way: it is how a client ends a
// session, and it has to work whatever state that session is in.
func (s *server) lifecycleGuard(next jsonrpc2.Handler) jsonrpc2.Handler {
	return func(ctx context.Context, req *jsonrpc2.Request) (any, error) {
		switch err := s.lifecycleError(req.Method()); {
		case err == nil:
			return next(ctx, req)
		case req.IsCall():
			return nil, err
		default:
			return nil, nil
		}
	}
}

// keepSession keeps a handler that panics, or that returns an error for a
// notification, from ending the session, which jsonrpc2 does by failing the
// connection. A call that panics is answered with an internal error naming the
// panic; a notification that fails either way is dropped. The stack or the
// error is written to stderr, which editors keep in their log of the server,
// except for the errors of "$/" notifications: the specification lets a server
// ignore those, and clients send $/cancelRequest routinely.
func keepSession(stderr io.Writer, next jsonrpc2.Handler) jsonrpc2.Handler {
	return func(ctx context.Context, req *jsonrpc2.Request) (result any, err error) {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			fmt.Fprintf(stderr, "%s panicked: %v\n%s", req.Method(), r, debug.Stack())
			result, err = nil, nil
			if req.IsCall() {
				err = jsonrpc2.Errorf(jsonrpc2.InternalError, "%s panicked: %v", req.Method(), r)
			}
		}()
		result, err = next(ctx, req)
		if err != nil && !req.IsCall() {
			if !strings.HasPrefix(req.Method(), "$/") {
				fmt.Fprintf(stderr, "%s failed: %v\n", req.Method(), err)
			}
			return nil, nil
		}
		return result, err
	}
}

// lifecycleError reports why a method cannot be handled in the state the
// session is in, or nil when it can.
func (s *server) lifecycleError(method string) error {
	switch method {
	case protocol.MethodExit:
		return nil
	case protocol.MethodInitialize:
		if s.initialized.Load() {
			return jsonrpc2.NewError(jsonrpc2.InvalidRequest, "server is already initialized")
		}
		return nil
	}
	if !s.initialized.Load() {
		return jsonrpc2.NewError(jsonrpc2.ServerNotInitialized, "server is not initialized")
	}
	if s.shutdown.Load() {
		return jsonrpc2.NewError(jsonrpc2.InvalidRequest, "server is shut down")
	}
	return nil
}

func newServer(opts Options) (*server, error) {
	s := &server{
		files:     make(map[uri.URI]*file),
		startOpts: opts,
	}
	return s, s.setEnv(opts)
}

// setEnv installs the environment the server builds from, discarding anything
// it had cached against the previous one. An opts.ConfigPath applies to every
// document; without one, each document uses the nearest configuration above it.
func (s *server) setEnv(opts Options) error {
	envs := newEnvCache(opts)
	// Build the named environment now so that a configuration or extension the
	// server cannot use is reported from initialize, where a client will show
	// it, rather than from the first request that happens to need it.
	if _, err := envs.forPath(opts.ConfigPath); err != nil {
		return fmt.Errorf("failed to create CEL environment: %w", err)
	}
	s.envs = envs
	return nil
}

// document returns the open document at docURI along with the CEL environment
// that governs it. It returns a nil file when there is no such document, and a
// nil environment when the configuration covering it does not load — features
// other than diagnostics have nothing useful to say in that case.
//
// Resolving the environment is what notices an edit to a configuration, so
// this is also where diagnostics published against the old one are made good.
func (s *server) document(ctx context.Context, docURI uri.URI) (*file, *environment) {
	s.mu.Lock()
	f := s.files[docURI]
	s.mu.Unlock()

	if f == nil {
		return nil, nil
	}
	docEnv, err := s.envs.forDocument(docURI)
	s.refreshDiagnostics(ctx)
	if err != nil {
		return f, nil
	}
	return f, docEnv
}

// refreshDiagnostics brings the client up to date when an environment has
// been rebuilt since it was last told: it republishes every open document's
// diagnostics, and asks the client to request again whatever else it has
// cached that depends on the environment.
//
// Diagnostics are pushed, and only on open and on change. Editing a cel.yaml
// is neither: the document the edit invalidates is not itself being edited, so
// without this its errors would stand until the next keystroke in it, long
// after hover and completion had moved on to the new configuration. The same
// goes for what a client requests on change and keeps until then: inlay hints,
// semantic tokens, and pulled diagnostics.
//
// Every open document is refreshed rather than only those the rebuilt
// configuration governs. Working out which those are costs a search up the
// tree per document, and a document whose environment did not change still has
// its parse and type-check cached against it, so publishing again is close to
// free.
func (s *server) refreshDiagnostics(ctx context.Context) {
	if s.envs.generation == s.publishedGeneration {
		return
	}
	// Recorded before publishing, so that a rebuild triggered by the refresh
	// itself is picked up by the next request rather than recursed into.
	s.publishedGeneration = s.envs.generation

	s.mu.Lock()
	open := slices.Collect(maps.Values(s.files))
	s.mu.Unlock()

	for _, f := range open {
		s.publishDiagnostics(ctx, f)
	}
	s.requestRefresh(ctx)
}

// refreshSupport is which of the workspace refresh requests a client supports.
type refreshSupport struct {
	inlayHints, semanticTokens, diagnostics bool
}

// requestRefresh asks the client to request again the inlay hints, semantic
// tokens, and pulled diagnostics it has, of those it supports refreshing, and
// each rendered .proto file it has been sent.
//
// The requests are sent from a goroutine of their own. Handlers run on the
// goroutine that reads the connection, so one that waited for the client's
// response would never read it. Nothing waits for them: the client's answer
// is the requests it makes next.
func (s *server) requestRefresh(ctx context.Context) {
	client, ok := protocol.ClientFromContext(ctx)
	if !ok {
		return
	}
	var refreshes []func(context.Context) error
	if s.refresh.inlayHints {
		refreshes = append(refreshes, client.InlayHintRefresh)
	}
	if s.refresh.semanticTokens {
		refreshes = append(refreshes, client.SemanticTokensRefresh)
	}
	if s.refresh.diagnostics && s.pullDiagnostics {
		refreshes = append(refreshes, client.DiagnosticRefresh)
	}
	s.mu.Lock()
	for protoURI := range s.servedProtos {
		refreshes = append(refreshes, func(ctx context.Context) error {
			return client.TextDocumentContentRefresh(ctx, &protocol.TextDocumentContentRefreshParams{URI: protoURI})
		})
	}
	s.mu.Unlock()
	if len(refreshes) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		for _, refresh := range refreshes {
			_ = refresh(ctx)
		}
	}()
}

// clientInitializationOptions is the shape cells reads out of the LSP
// initialize request's initializationOptions. Unrecognized keys are ignored.
type clientInitializationOptions struct {
	// Extensions names CEL extension libraries to enable (see
	// extensionFactories). When present, even as an empty list, it replaces
	// whatever default extensions the server was started with.
	Extensions []string `json:"extensions"`

	// Config is the path to a CEL environment configuration file, declaring
	// the variables and types expressions may refer to. When present it
	// replaces whatever configuration the server was started with; an empty
	// string clears it, leaving each document to the configuration found
	// above it.
	Config *string `json:"config"`

	// DescriptorSets names files holding an encoded FileDescriptorSet, whose
	// message types a configuration may then declare variables of. When
	// present, even as an empty list, it replaces whatever the server was
	// started with.
	DescriptorSets []string `json:"descriptorSets"`

	// PullDiagnostics asks the server to answer textDocument/diagnostic
	// requests instead of publishing diagnostics as documents change. It is a
	// client-side choice because only the client knows whether it implements
	// the pull model, and cells has no way to ask.
	PullDiagnostics *bool `json:"pullDiagnostics"`
}

func (s *server) Initialize(_ context.Context, params *protocol.InitializeParams) (*protocol.InitializeResult, error) {
	if params != nil && len(params.InitializationOptions) > 0 {
		if err := s.applyInitializationOptions(params.InitializationOptions); err != nil {
			return nil, fmt.Errorf("invalid initializationOptions: %w", err)
		}
	}
	if params != nil {
		if c := params.Capabilities.TextDocument; c != nil && c.Completion != nil && c.Completion.CompletionItem != nil {
			s.completionLabelDetails = c.Completion.CompletionItem.LabelDetailsSupport != nil && *c.Completion.CompletionItem.LabelDetailsSupport
		}
		if w := params.Capabilities.Workspace; w != nil {
			s.textDocumentContent = w.TextDocumentContent != nil
			s.refresh = refreshSupport{
				inlayHints:     w.InlayHint != nil && w.InlayHint.RefreshSupport != nil && *w.InlayHint.RefreshSupport,
				semanticTokens: w.SemanticTokens != nil && w.SemanticTokens.RefreshSupport != nil && *w.SemanticTokens.RefreshSupport,
				diagnostics:    w.Diagnostics != nil && w.Diagnostics.RefreshSupport != nil && *w.Diagnostics.RefreshSupport,
			}
			if c := w.DidChangeWatchedFiles; c != nil {
				s.watch = watchSupport{
					dynamic:          c.DynamicRegistration != nil && *c.DynamicRegistration,
					relativePatterns: c.RelativePatternSupport != nil && *c.RelativePatternSupport,
				}
			}
		}
	}
	s.initialized.Store(true)
	return &protocol.InitializeResult{
		Capabilities: protocol.ServerCapabilities{
			TextDocumentSync: &protocol.TextDocumentSyncOptions{
				OpenClose: new(true),
				Change:    new(protocol.TextDocumentSyncKindFull),
			},
			HoverProvider:                   protocol.Boolean(true),
			DocumentFormattingProvider:      protocol.Boolean(true),
			DocumentRangeFormattingProvider: &protocol.DocumentRangeFormattingOptions{RangesSupport: new(true)},
			CompletionProvider: &protocol.CompletionOptions{
				TriggerCharacters: []string{"."},
				CompletionItem:    &protocol.ServerCompletionItemOptions{LabelDetailsSupport: new(true)},
			},
			SemanticTokensProvider: &protocol.SemanticTokensOptions{
				Legend: protocol.SemanticTokensLegend{
					TokenTypes:     semanticTypeLegend,
					TokenModifiers: semanticModifierLegend,
				},
				Full: protocol.Boolean(true),
			},
			SignatureHelpProvider: &protocol.SignatureHelpOptions{
				TriggerCharacters: []string{"(", ","},
			},
			DiagnosticProvider:         s.diagnosticProvider(),
			DefinitionProvider:         protocol.Boolean(true),
			RenameProvider:             &protocol.RenameOptions{PrepareProvider: new(true)},
			ReferencesProvider:         protocol.Boolean(true),
			DocumentHighlightProvider:  protocol.Boolean(true),
			InlayHintProvider:          protocol.Boolean(true),
			SelectionRangeProvider:     protocol.Boolean(true),
			FoldingRangeProvider:       protocol.Boolean(true),
			LinkedEditingRangeProvider: protocol.Boolean(true),
			Workspace: &protocol.WorkspaceOptions{
				TextDocumentContent: &protocol.TextDocumentContentOptions{Schemes: []string{protoScheme}},
			},
			CodeActionProvider: &protocol.CodeActionOptions{
				CodeActionKinds: []protocol.CodeActionKind{protocol.CodeActionKindQuickFix},
			},
		},
		ServerInfo: protocol.ServerInfo{
			Name:    serverName,
			Version: protocol.NewOptional(version.Short()),
		},
	}, nil
}

// diagnosticProvider is the pull-model capability, which cells advertises only
// when the client asked for it.
//
// cells has one document's worth of diagnostics to report and nothing
// cross-file to recompute, so neither inter-file dependencies nor workspace
// diagnostics apply.
func (s *server) diagnosticProvider() protocol.DiagnosticProvider {
	if !s.pullDiagnostics {
		return nil
	}
	return &protocol.DiagnosticOptions{Identifier: new(serverName)}
}

// applyInitializationOptions replaces the server's environment with the one
// the client asked for. Each key the client sends overrides the corresponding
// value the server was started with; keys it omits are left alone.
func (s *server) applyInitializationOptions(raw jsontext.Value) error {
	var clientOpts clientInitializationOptions
	if err := json.Unmarshal(raw, &clientOpts); err != nil {
		return err
	}
	if clientOpts.PullDiagnostics != nil {
		s.pullDiagnostics = *clientOpts.PullDiagnostics
	}
	if clientOpts.Extensions == nil && clientOpts.Config == nil && clientOpts.DescriptorSets == nil {
		return nil
	}

	opts := s.startOpts
	if clientOpts.Extensions != nil {
		opts.Extensions = clientOpts.Extensions
	}
	if clientOpts.Config != nil {
		opts.ConfigPath = *clientOpts.Config
	}
	if clientOpts.DescriptorSets != nil {
		opts.DescriptorSets = clientOpts.DescriptorSets
	}
	return s.setEnv(opts)
}

func (s *server) Initialized(ctx context.Context, _ *protocol.InitializedParams) error {
	s.registerWatchers(ctx)
	return nil
}

func (s *server) Shutdown(context.Context) error {
	s.shutdown.Store(true)
	return nil
}

// Exit terminates the process per the LSP spec: exit code 0 if shutdown was
// received first, 1 otherwise.
//
// This was tried the "graceful" way first (close the connection and let
// ServeStream's <-conn.Done() return on its own, matching gopls and
// vscode-languageserver-node), but that relies on closing the connection
// interrupting the read loop's in-progress blocked read on stdin, and a
// goroutine dump confirmed that doesn't happen here: the read loop was still
// parked in syscall.Read on stdin seconds after close. A direct os.Exit is
// the reliable option for this transport.
func (s *server) Exit(context.Context) error {
	if s.shutdown.Load() {
		os.Exit(0)
	}
	os.Exit(1)
	return nil
}

func (s *server) DidOpen(ctx context.Context, params *protocol.DidOpenTextDocumentParams) error {
	f := &file{
		uri:     params.TextDocument.URI,
		version: params.TextDocument.Version,
		content: params.TextDocument.Text,
	}

	s.mu.Lock()
	s.files[f.uri] = f
	s.mu.Unlock()

	s.publishDiagnostics(ctx, f)
	return nil
}

func (s *server) DidChange(ctx context.Context, params *protocol.DidChangeTextDocumentParams) error {
	s.mu.Lock()
	prev := s.files[params.TextDocument.URI]
	s.mu.Unlock()

	if prev == nil {
		return fmt.Errorf("received update for file that was not open: %q", params.TextDocument.URI)
	}

	// A file is never written to in place: replacing it leaves any handler
	// that already took the old value with a consistent document, and drops
	// the parse cached against the old content.
	f := &file{
		uri:     prev.uri,
		version: params.TextDocument.Version,
		content: prev.content,
	}
	// We use full sync mode, so extract full text from content changes.
	if len(params.ContentChanges) > 0 {
		switch c := params.ContentChanges[0].(type) {
		case *protocol.TextDocumentContentChangeWholeDocument:
			f.content = c.Text
		case *protocol.TextDocumentContentChangePartial:
			f.content = c.Text
		}
	}

	s.mu.Lock()
	s.files[f.uri] = f
	s.mu.Unlock()

	s.publishDiagnostics(ctx, f)
	return nil
}

func (s *server) DidClose(ctx context.Context, params *protocol.DidCloseTextDocumentParams) error {
	s.mu.Lock()
	delete(s.files, params.TextDocument.URI)
	s.mu.Unlock()

	s.clearDiagnostics(ctx, params.TextDocument.URI)
	s.releaseUnusedEnvs()
	return nil
}

// releaseUnusedEnvs frees the environments no open document needs any more.
//
// An environment is built per configuration and lives in the cache from the
// first document that needs it onwards. One built from a configuration that
// names descriptor sets holds every type they describe, so a session that
// visits several projects is worth not accumulating.
func (s *server) releaseUnusedEnvs() {
	s.mu.Lock()
	openURIs := slices.Collect(maps.Keys(s.files))
	s.mu.Unlock()

	inUse := make(map[string]bool, len(openURIs))
	for _, docURI := range openURIs {
		inUse[s.envs.configPathFor(docURI)] = true
	}
	s.envs.retain(inUse)
}
