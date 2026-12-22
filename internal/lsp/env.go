package lsp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/env"
	"cel.dev/cel-go/ext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// unknownExtensionError reports an extension name cells does not accept,
// listing the ones it does.
func unknownExtensionError(name string) error {
	return fmt.Errorf("unknown CEL extension %q (available: %s)", name, strings.Join(sortedExtensionNames(), ", "))
}

// latestExtensionVersion is the version string cel-go reads as "the newest
// version of this extension library".
const latestExtensionVersion = "latest"

// Options describe the CEL environment that cells checks expressions against.
// The zero value is plain CEL with no declarations, which is what cells uses
// when a user configures nothing.
type Options struct {
	// ConfigPath names a CEL environment configuration file, declaring the
	// variables, types and functions that expressions may refer to. An empty
	// path means cells knows about nothing beyond the CEL standard library —
	// callers that want a configuration found rather than named should look
	// for one with FindConfig.
	ConfigPath string

	// Extensions names CEL extension libraries to enable on top of whatever
	// the configuration asks for. See ExtensionNames for the valid names.
	Extensions []string

	// DescriptorSets names files holding an encoded
	// google.protobuf.FileDescriptorSet, as protoc --descriptor_set_out and
	// buf build produce. The message types they describe become resolvable,
	// so that a configuration can declare a variable of one.
	DescriptorSets []string
}

// declared reports whether these options tell cells what the expressions it
// sees are allowed to refer to. Diagnostics are reported as errors when they
// do, and as warnings when they do not: without declarations every reference
// to a real variable is undeclared, so the check phase cannot distinguish a
// typo from a name cells was simply never told about.
func (o Options) declared() bool {
	return o.ConfigPath != ""
}

// ConfigFileName is the file cells looks for when no configuration is named
// explicitly.
const ConfigFileName = "cel.yaml"

// FindConfig returns the path of the nearest ConfigFileName in dir or one of
// its parents, or "" when there is none. A configuration therefore covers the
// directory tree beneath it, the way most per-repository tool configuration
// does.
func FindConfig(dir string) string {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		candidate := filepath.Join(dir, ConfigFileName)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// LoadConfig reads a CEL environment configuration from path. The format is
// cel-go's own, shared with other CEL tooling; see
// https://pkg.go.dev/cel.dev/cel-go/common/env#Config.
func LoadConfig(path string) (*env.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	config, err := env.ConfigFromYAML(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := validateNames(config); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return config, nil
}

// validateNames reports the features and limits in config that cel-go does not
// know, which it otherwise ignores.
//
// cel-go does not export the names it knows, but [cel.Env.ToConfig] writes
// back only those, so the ones missing from its result are unknown.
func validateNames(config *env.Config) error {
	if len(config.Features) == 0 && len(config.Limits) == 0 {
		return nil
	}
	named := env.NewConfig(config.Name).SetStdLib(env.NewLibrarySubset().SetDisabled(true))
	for _, feature := range config.Features {
		named.AddFeatures(env.NewFeature(feature.Name, true))
	}
	for _, limit := range config.Limits {
		// ToConfig leaves out a limit of 0.
		named.AddLimits(env.NewLimit(limit.Name, 1))
	}
	celEnv, err := cel.NewCustomEnv(cel.FromConfig(named))
	if err != nil {
		return err
	}
	known, err := celEnv.ToConfig(config.Name)
	if err != nil {
		return err
	}
	var errs []error
	for _, feature := range config.Features {
		if !slices.ContainsFunc(known.Features, func(f *env.Feature) bool { return f.Name == feature.Name }) {
			errs = append(errs, fmt.Errorf("unknown CEL feature %q", feature.Name))
		}
	}
	for _, limit := range config.Limits {
		if !slices.ContainsFunc(known.Limits, func(l *env.Limit) bool { return l.Name == limit.Name }) {
			errs = append(errs, fmt.Errorf("unknown CEL limit %q", limit.Name))
		}
	}
	return errors.Join(errs...)
}

// newEnvironment builds the environment described by opts: the CEL environment
// itself, and what cells knows about it that cel-go does not record.
func newEnvironment(opts Options) (*environment, error) {
	celEnv, sets, err := newCELEnv(opts)
	if err != nil {
		return nil, err
	}
	fieldDocs := make(map[string]string)
	for _, set := range sets {
		protoFieldDocs(set, fieldDocs)
	}
	return &environment{
		celEnv:        celEnv,
		checkSeverity: checkSeverity(opts),
		fieldDocs:     fieldDocs,
		protoFiles:    newProtoFiles(sets),
		configPath:    opts.ConfigPath,
	}, nil
}

// newCELEnv builds the CEL environment described by opts, and returns it with
// the descriptor sets it was given, which carry what cel-go's type provider
// does not keep: documentation, and where each type was declared.
func newCELEnv(opts Options) (*cel.Env, []*descriptorpb.FileDescriptorSet, error) {
	// Types are registered before the configuration is applied, because the
	// type provider in place when FromConfig runs is the one it resolves the
	// configuration's type references against.
	envOpts := make([]cel.EnvOption, 0, len(opts.DescriptorSets)+3)
	sets := make([]*descriptorpb.FileDescriptorSet, 0, len(opts.DescriptorSets))
	for _, path := range opts.DescriptorSets {
		descriptors, err := loadDescriptorSet(path)
		if err != nil {
			return nil, nil, err
		}
		envOpts = append(envOpts, cel.TypeDescs(descriptors))
		sets = append(sets, descriptors)
	}

	config := env.NewConfig(serverName)
	if opts.ConfigPath != "" {
		loaded, err := LoadConfig(opts.ConfigPath)
		if err != nil {
			return nil, nil, err
		}
		config = loaded
	}
	// cells supplies the newest version of an extension named without one,
	// under its own name or cel-go's.
	// cel-go reads a missing version as version 0, and resolves optional
	// itself without asking extensionOptionFactory, so the version is filled
	// in before cel-go sees the configuration. Extensions named outside the
	// configuration are added to it, so that there is one path into the
	// environment rather than two. Copy first: the caller's configuration is
	// not ours to modify.
	withExts := *config
	withExts.Extensions = make([]*env.Extension, 0, len(config.Extensions)+len(opts.Extensions))
	for _, extension := range config.Extensions {
		if name := extensionName(extension.Name); extensionFactories[name] != nil && extension.Version == "" {
			extension = &env.Extension{Name: name, Version: latestExtensionVersion}
		}
		withExts.Extensions = append(withExts.Extensions, extension)
	}
	for _, name := range opts.Extensions {
		withExts.Extensions = append(withExts.Extensions, &env.Extension{Name: extensionName(name), Version: latestExtensionVersion})
	}
	config = &withExts

	envOpts = append(envOpts,
		cel.FromConfig(config, extensionOptionFactory),

		// These come after FromConfig deliberately, and the order is load
		// bearing. cells needs macro call tracking whatever a configuration
		// says — hover and rename both read SourceInfo.MacroCalls() — and a
		// configuration that disables the feature silently wins if it is
		// applied last. Nothing errors in that case; hover over a macro just
		// stops working.
		cel.EnableMacroCallTracking(),

		// Validate the arguments to duration(), timestamp(), and matches()
		// when they are literals. cel-go runs these during Check, so bad
		// literals surface as diagnostics rather than as runtime errors the
		// author only finds later.
		//
		// This is deliberately not cel.ExtendedValidations(), which also
		// bundles ValidateHomogeneousAggregateLiterals(). Heterogeneous
		// literals like [1, 'two'] are valid CEL — they type as list(dyn) —
		// so flagging them would be a false positive.
		cel.ASTValidators(
			cel.ValidateDurationLiterals(),
			cel.ValidateTimestampLiterals(),
			cel.ValidateRegexLiterals(),
		),
	)
	celEnv, err := cel.NewEnv(envOpts...)
	if err != nil {
		return nil, nil, err
	}
	return celEnv, sets, nil
}

// loadDescriptorSet reads an encoded google.protobuf.FileDescriptorSet.
func loadDescriptorSet(path string) (*descriptorpb.FileDescriptorSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	descriptors := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(data, descriptors); err != nil {
		return nil, fmt.Errorf("%s: not a FileDescriptorSet: %w", path, err)
	}
	return descriptors, nil
}

// extensionOptionFactory resolves an extension named in a configuration, and
// rejects a validator cel-go does not know, which cel-go otherwise ignores.
//
// It answers for the names cel-go's own factory does not know, and for regex,
// whose library refuses to install unless optional types are already present.
// Everything else falls through to cel-go, which honors the version pinned in
// the configuration; the names cells answers for are always the newest
// version, since cells never persists a compiled expression and so has no
// reason to reproduce an older one.
func extensionOptionFactory(configElement any) (cel.EnvOption, bool) {
	if validator, ok := configElement.(*env.Validator); ok {
		// cel-go asks only about the validators it cannot resolve itself.
		err := fmt.Errorf("unknown CEL validator %q", validator.Name)
		return func(*cel.Env) (*cel.Env, error) { return nil, err }, true
	}
	extension, ok := configElement.(*env.Extension)
	if !ok {
		return nil, false
	}
	if cellsOwnsExtension(extension) {
		return extensionFactories[extension.Name](), true
	}
	if opt, ok := ext.ExtensionOptionFactory(configElement); ok {
		return opt, true
	}
	// Claim the element even though it cannot be resolved, so that the failure
	// is reported with the name cells uses and the list of names it accepts,
	// rather than cel-go's bare "unrecognized extension".
	err := unknownExtensionError(extension.Name)
	return func(*cel.Env) (*cel.Env, error) { return nil, err }, true
}

// cellsOwnsExtension reports whether cells, rather than cel-go, supplies the
// named extension. cells cannot honor a pinned version, so a configuration
// asking for one is left to cel-go to answer or reject.
func cellsOwnsExtension(extension *env.Extension) bool {
	if _, ok := extensionFactories[extension.Name]; !ok {
		return false
	}
	return extension.Version == latestExtensionVersion
}
