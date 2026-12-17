package lsp

import (
	"slices"
	"strings"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/ext"
	"cel.dev/cel-go/ext/security/hmac"
	"cel.dev/cel-go/ext/security/jwt"
)

// extensionFactories maps a stable, user-facing extension name to its cel-go
// library constructor. Each is registered with cel-go's default options, which
// for the versioned libraries means their newest version; cells has no need to
// pin older versions since it never persists compiled expressions.
//
// ext.NativeTypes is deliberately absent: it maps Go struct types into the
// environment, so there is nothing a client could name on the command line or
// in initializationOptions to configure it.
var extensionFactories = map[string]func() cel.EnvOption{
	"bindings":       func() cel.EnvOption { return ext.Bindings() },
	"comprehensions": func() cel.EnvOption { return ext.TwoVarComprehensions() },
	// json.parse and yaml.parse return optionals, which are of little use
	// without the optional library's methods to unwrap them.
	"encoders": func() cel.EnvOption { return withOptions(cel.OptionalTypes(), ext.Encoders()) },
	// hmac.Library registers the common algorithms (SHA256/384/512 and their
	// JOSE aliases) when no explicit set is configured.
	"hmac": func() cel.EnvOption { return hmac.Library() },
	// jwt.Library also enables optional types, since jwt.Token.claim returns
	// an optional. Enabling "optional" alongside it is harmless.
	"jwt":      func() cel.EnvOption { return jwt.Library() },
	"lists":    func() cel.EnvOption { return ext.Lists() },
	"math":     func() cel.EnvOption { return ext.Math() },
	"network":  func() cel.EnvOption { return ext.Network() },
	"optional": func() cel.EnvOption { return cel.OptionalTypes() },
	"protos":   func() cel.EnvOption { return ext.Protos() },
	// ext.Regex refuses to install unless the optional library is already
	// present, so it has to bring it along.
	"regex":   func() cel.EnvOption { return withOptions(cel.OptionalTypes(), ext.Regex()) },
	"sets":    func() cel.EnvOption { return ext.Sets() },
	"strings": func() cel.EnvOption { return ext.Strings() },
}

// extensionAliases maps the other names cel-go gives an extension to the name
// cells uses: the alias cel-go's configuration loader accepts where it differs,
// and each library's LibraryName, which is what [cel.Env.ToConfig] writes.
var extensionAliases = map[string]string{
	"two-var-comprehensions":    "comprehensions",
	"cel.lib.ext.cel.bindings":  "bindings",
	"cel.lib.ext.comprev2":      "comprehensions",
	"cel.lib.ext.encoders":      "encoders",
	"cel.lib.ext.lists":         "lists",
	"cel.lib.ext.math":          "math",
	"cel.lib.ext.network":       "network",
	"cel.lib.ext.protos":        "protos",
	"cel.lib.ext.regex":         "regex",
	"cel.lib.ext.security.hmac": "hmac",
	"cel.lib.ext.security.jwt":  "jwt",
	"cel.lib.ext.sets":          "sets",
	"cel.lib.ext.strings":       "strings",
	"cel.lib.optional":          "optional",
}

// extensionName returns the name cells uses for the extension cel-go calls
// name, or name itself when it is not one of cel-go's.
func extensionName(name string) string {
	if alias, ok := extensionAliases[name]; ok {
		return alias
	}
	return name
}

// withOptions applies several environment options as one, for extensions that
// depend on another library being installed first.
func withOptions(opts ...cel.EnvOption) cel.EnvOption {
	return func(e *cel.Env) (*cel.Env, error) {
		var err error
		for _, opt := range opts {
			if e, err = opt(e); err != nil {
				return nil, err
			}
		}
		return e, nil
	}
}

// sortedExtensionNames returns the known extension names in sorted order, for
// use in help text and error messages.
func sortedExtensionNames() []string {
	names := make([]string, 0, len(extensionFactories))
	for name := range extensionFactories {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// resolveExtensions converts extension names (e.g. "strings", "math") into
// cel-go environment options, in the order given. It accepts cel-go's names
// for them as well.
func resolveExtensions(names []string) ([]cel.EnvOption, error) {
	opts := make([]cel.EnvOption, 0, len(names))
	for _, name := range names {
		factory, ok := extensionFactories[extensionName(name)]
		if !ok {
			return nil, unknownExtensionError(name)
		}
		opts = append(opts, factory())
	}
	return opts, nil
}

// extensionsByName maps each function, macro, macro key, and function
// namespace an extension declares, and the base environment does not, to the
// extensions that declare it. An extension that installs another (as regex installs
// optional) is left out for the names it gets that way.
var extensionsByName = sync.OnceValue(func() map[string][]string {
	base, err := cel.NewEnv()
	if err != nil {
		return nil
	}
	baseNames := envNames(base)
	added := make(map[string]map[string]bool, len(extensionFactories))
	for ext, factory := range extensionFactories {
		e, err := cel.NewEnv(factory())
		if err != nil {
			continue
		}
		names := envNames(e)
		for name := range baseNames {
			delete(names, name)
		}
		added[ext] = names
	}
	index := make(map[string][]string)
	for ext, names := range added {
		for name := range names {
			index[name] = append(index[name], ext)
		}
	}
	for name, exts := range index {
		index[name] = slices.DeleteFunc(slices.Clone(exts), func(ext string) bool {
			return slices.ContainsFunc(exts, func(other string) bool {
				return other != ext && isSubset(added[other], added[ext])
			})
		})
		slices.Sort(index[name])
	}
	return index
})

// envNames returns the names of e's functions and macros, along with every
// namespace prefix of a qualified function name ("math" for "math.greatest")
// and each macro's key ("all:3:true"), which tells apart the macros that share
// a name. Internal functions, whose final segment starts with "@", are left
// out.
func envNames(e *cel.Env) map[string]bool {
	names := make(map[string]bool)
	for name := range e.Functions() {
		if strings.HasPrefix(name[strings.LastIndex(name, ".")+1:], "@") {
			continue
		}
		names[name] = true
		for i, r := range name {
			if r == '.' {
				names[name[:i]] = true
			}
		}
	}
	for _, m := range e.Macros() {
		names[m.Function()] = true
		names[m.MacroKey()] = true
	}
	return names
}

// isSubset reports whether a is a proper subset of b.
func isSubset(a, b map[string]bool) bool {
	if len(a) >= len(b) {
		return false
	}
	for name := range a {
		if !b[name] {
			return false
		}
	}
	return true
}
