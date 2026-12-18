package lsp

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/go-json-experiment/json"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// watchRegistrationID names the one registration cells makes for
// workspace/didChangeWatchedFiles.
const watchRegistrationID = "cells-watched-files"

// watchSupport is what a client says, when it initializes, about watching
// files on the server's behalf.
type watchSupport struct {
	// dynamic is whether the client accepts a registration for
	// workspace/didChangeWatchedFiles, which is the only way a server can ask
	// for it.
	dynamic bool

	// relativePatterns is whether the client accepts a pattern anchored at a
	// directory, which is how a file outside the workspace is named.
	relativePatterns bool
}

// registerWatchers asks the client to report changes to the files
// environments are built from: every configuration in the workspace, and the
// configuration and descriptor sets the server was told to use.
//
// The request is sent from a goroutine of its own, for the reason
// requestRefresh gives.
func (s *server) registerWatchers(ctx context.Context) {
	if !s.watch.dynamic {
		return
	}
	client, ok := protocol.ClientFromContext(ctx)
	if !ok {
		return
	}
	options, err := json.Marshal(protocol.DidChangeWatchedFilesRegistrationOptions{Watchers: s.watchers()})
	if err != nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		_ = client.RegisterCapability(ctx, &protocol.RegistrationParams{
			Registrations: []protocol.Registration{{
				ID:              watchRegistrationID,
				Method:          protocol.MethodWorkspaceDidChangeWatchedFiles,
				RegisterOptions: options,
			}},
		})
	}()
}

// watchers returns the patterns registerWatchers asks the client to watch.
//
// A configuration found by searching is named cel.yaml wherever it is, so one
// pattern covers those in the workspace, including one created nearer a
// document than the configuration it used before. A named configuration or
// descriptor set can be anywhere, so each is watched by its own path, when
// the client accepts a pattern anchored outside the workspace.
func (s *server) watchers() []protocol.FileSystemWatcher {
	watchers := []protocol.FileSystemWatcher{{GlobPattern: protocol.Pattern("**/" + ConfigFileName)}}
	if !s.watch.relativePatterns {
		return watchers
	}
	named := slices.Clone(s.envs.opts.DescriptorSets)
	if s.envs.opts.ConfigPath != "" {
		named = append(named, s.envs.opts.ConfigPath)
	}
	for _, path := range named {
		path, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		watchers = append(watchers, protocol.FileSystemWatcher{GlobPattern: &protocol.RelativePattern{
			BaseURI: protocol.URI(uri.File(filepath.Dir(path))),
			Pattern: protocol.Pattern(filepath.Base(path)),
		}})
	}
	return watchers
}

// DidChangeWatchedFiles brings the client up to date with a configuration or
// descriptor set that changed on disk, without waiting for the next request
// about a document to notice.
//
// Every open document is republished, as refreshDiagnostics does, and whether
// or not its environment was rebuilt: a document can move to a configuration
// created above it, or fall back to an outer one when its own is deleted, and
// neither of those rebuilds anything.
func (s *server) DidChangeWatchedFiles(ctx context.Context, _ *protocol.DidChangeWatchedFilesParams) error {
	s.mu.Lock()
	open := slices.Collect(maps.Values(s.files))
	s.mu.Unlock()

	// Resolved before republishing, so that the requests the refresh prompts
	// find the environments already current and do not refresh again.
	for _, f := range open {
		_, _ = s.envs.forDocument(f.uri)
	}
	s.publishedGeneration = s.envs.generation
	for _, f := range open {
		s.publishDiagnostics(ctx, f)
	}
	s.requestRefresh(ctx)
	return nil
}
