# cells

A [language server](https://microsoft.github.io/language-server-protocol/) for [CEL (Common Expression Language)](https://cel.dev).
It operates on individual `.cel` files, providing various LSP features.

## Installation

```console
$ go install go.vanburen.xyz/cells/cmd/cells@latest
```

## Features

* [Semantic highlighting](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_semanticTokens)
* [Diagnostics](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_publishDiagnostics) (including expressions that take no input and always fail, such as `1 / 0`, and hints for unused macro variables)
* [Quick fixes](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_codeAction) (the spellings CEL suggests for undeclared names, and enabling the extension that declares them)
* [Formatting](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_formatting) (keeps comments and literals as written, breaking lines at 100 columns), of a whole file or [selected ranges](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_rangeFormatting)
* [Hover](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_hover) (including function return types, the values of subexpressions that take no input, declared variable types, and message field types and comments)
* [References](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_references)
* [Document highlight](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_documentHighlight) (every occurrence of the name under the cursor)
* [Go to definition](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_definition) (including messages and fields from descriptor sets, rendered as `.proto` source, for clients that support [`workspace/textDocumentContent`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#workspace_textDocumentContent))
* [Completion](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_completion) (including declared variables, the variables macros bind, and message fields)
* [Signature help](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_signatureHelp)
* [Variable renaming](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_rename)
* [Linked editing](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_linkedEditingRange) (the variables macros bind, edited everywhere at once)
* [Inlay hints](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_inlayHint) (expression evaluation and loop variable types)
* [Selection ranges](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_selectionRange) (expand and shrink selection by expression)
* [Folding ranges](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_foldingRange) (brackets spanning lines, comment blocks and multi-line strings)

## CLI

In addition to operating as a language server, `cells` provides CLI commands for use outside an editor.

### `cells format`

Format CEL source files.
With no arguments, reads from stdin and writes to stdout.
`--write` replaces a file by renaming a new copy over it, so an interrupted
write leaves the original whole; a symlink is kept and the file it points to
is replaced.

```console
$ echo "1+2" | cells format
1 + 2
$ cells format file.cel
$ cells format --write file.cel
$ cells format --diff file.cel
$ cells format --diff --write file.cel
```

### `cells check`

Check CEL source files for parse and type errors, plus invalid `duration()`,
`timestamp()`, and `matches()` literal arguments.
Prints `file:line:col: severity: message` for each diagnostic.
A file named `-` is read from stdin and reported as `<stdin>`.

```console
$ cells check file.cel
$ cells check *.cel
$ echo "1 + 'x'" | cells check -
```

Type errors are reported as warnings unless [an environment](#environment) is
declared, since without one every reference to a real variable is an undeclared
reference and `cells` cannot tell a typo from a name it was never told about.

### `cells hover`

Show documentation for the element at a given position (`file:line:col`, 1-indexed).

```console
$ cells hover file.cel:1:7
```

### `cells references`

List all references to the identifier at a given position.
Each reference is printed as `file:line:col`.

```console
$ cells references file.cel:1:1
```

### `cells definition`

Show where the name at a given position was declared.

```console
$ cells definition file.cel:1:1
cel.yaml:5:11
```

CEL has nothing to import, and every standard-library and extension function is
defined in Go, so the names with a definition to point at are the ones
[a configuration](#environment) declared — its `variables` and `functions`
entries — and the ones a macro binds, such as the `x` in `list.map(x, x * 2)`
or the `v` in `cel.bind(v, ..., ...)`, which resolve within the file itself.

### `cells rename`

Rename the identifier at a given position.
Without `--write`, prints the updated content to stdout.

```console
$ cells rename --new-name=newVar file.cel:1:1
$ cells rename --new-name=newVar --write file.cel:1:1
```

### `cells version`

Show what this binary was built from. The Go toolchain records it; nothing is
stamped by hand. `cells --version` prints the same.

```console
$ cells version
cells    v0.4.0
revision 8d6dbb7fb8d4
built    2026-09-11T18:08:46Z
go       go1.27.1
```

A binary installed from a module tag reports that tag and carries no revision.
One built from a checkout reports the revision it came from, marked when the
tree had uncommitted changes.

### Exit codes

Like `diff` and `grep`, every command exits 0 when there is nothing to report
and 1 when there is: a diagnostic from `check`, a difference from
`format --diff`, or a file `format` cannot parse (reported in the same form as
`check`). It exits 2 when it could not do what was asked, such as for a misused
flag, an unreadable file, or a configuration that does not load; when one file
of several cannot be read, the others are still checked.

## Environment

Real CEL expressions refer to variables their host provides — `request`,
`resource`, a request message. `cells` knows nothing about those by default, so
every one of them reads as an undeclared reference:

```console
$ cat policy.cel
request.method == "POST" && retries < 3
$ cells check policy.cel
policy.cel:1:1: warning: undeclared reference to 'request' (in container '')
policy.cel:1:29: warning: undeclared reference to 'retries' (in container '')
```

Declare them in a [cel-go environment configuration](https://pkg.go.dev/cel.dev/cel-go/common/env#Config),
the same YAML format other CEL tooling reads:

```yaml
# cel.yaml
name: my-service
extensions:
  - name: strings
variables:
  - name: request
    type: "map<string, dyn>"
  - name: retries
    type: "int"
```

```console
$ cells check --config=cel.yaml policy.cel
```

`cells` finds `cel.yaml` on its own: with no `--config`, it looks in the
directory of each file being checked and then in each parent, so a
configuration covers the tree beneath it and a repository with differently
configured subdirectories works without any flags. The nearest one wins, and
`--config` overrides the search entirely.

The language server discovers a configuration per document the same way, and
picks up edits to it without a restart: as soon as it is saved, for a client
that watches files for the server, and otherwise at the next request about a
document it covers. A configuration that fails to load is reported as a
diagnostic on the files that depend on it.

With the environment declared, a genuine mistake is an error rather than a
warning lost among undeclared references:

```console
$ echo 'retries + "x"' > bad.cel
$ cells check --config=cel.yaml bad.cel
bad.cel:1:9: error: found no matching overload for '+' applied to '(int, string)'
```

`--config` applies to every command. To name one explicitly for the language
server, set `config` in your editor's `initializationOptions`:

```json
{ "config": "/path/to/cel.yaml" }
```

The configuration also accepts `container` and `imports` for namespacing,
`functions` for host-provided functions, `extensions` (see below), and
`features`, `limits`, and `validators` to match how the host sets up cel-go.
`stdlib` subsetting is not supported.

### Protobuf schemas

To declare a variable whose type is a protobuf message, point `cells` at an
encoded `FileDescriptorSet` so it can resolve the type:

```console
$ buf build -o descriptors.binpb          # or protoc --descriptor_set_out=...
$ cells check --descriptor-set=descriptors.binpb --config=cel.yaml policy.cel
```

```yaml
# cel.yaml
name: my-service
variables:
  - name: request
    type_name: "my.service.Request"
```

Field access is then checked against the message:

```console
$ echo 'request.nosuchfield == 1' > bad.cel
$ cells check --descriptor-set=descriptors.binpb --config=cel.yaml bad.cel
bad.cel:1:8: error: undefined field 'nosuchfield'
```

Hover and completion report a field's type along with the comment written
above it in the `.proto` file, which travels in the descriptor set:

```console
$ cells hover --descriptor-set=descriptors.binpb --config=cel.yaml policy.cel:1:9
`method`: `string`

The HTTP method, uppercased.
```

`buf build` includes the comments by default; `protoc` needs
`--include_source_info`. Without them the type is reported on its own.

Hover reports a declared variable's type and whatever `description` the
configuration gave it, and completion offers the declared names — after a dot
on a message-typed value, its fields:

```console
$ cells hover --descriptor-set=descriptors.binpb --config=cel.yaml policy.cel:1:1
`request`: `my.service.Request`

The request being authorized.
```

`context_variable` declares every field of a message as a top-level name
instead, which is how many hosts present their input:

```yaml
context_variable:
  type_name: "my.service.Request"
```

```console
$ echo 'method == "POST" && retries < 3' | cells check --descriptor-set=descriptors.binpb --config=cel.yaml /dev/stdin
```

`--descriptor-set` is repeatable. For the language server, set
`descriptorSets` in your editor's `initializationOptions`:

```json
{ "descriptorSets": ["/path/to/descriptors.binpb"] }
```

## Extensions

`cells` checks against plain CEL by default. Enable [cel-go extension libraries](https://pkg.go.dev/cel.dev/cel-go/ext)
(`strings`, `math`, `network`, etc.) to match the environment your expressions actually run in.

Also available: `optional` for [optional types](https://pkg.go.dev/cel.dev/cel-go/cel#OptionalTypes)
(`?.`, `[?_]`, `optional.of`), and `jwt` and `hmac` from
[cel-go's security extensions](https://pkg.go.dev/cel.dev/cel-go/ext/security).
Enabling `regex` or `jwt` enables `optional` too, since both depend on it.

On the CLI, pass `--ext` (repeatable) to any command:

```console
$ cells check --ext=network file.cel
$ cells hover --ext=network --ext=strings file.cel:1:1
```

For the language server, set `extensions` in your editor's `initializationOptions`:

```json
{ "extensions": ["network", "strings"] }
```

Extensions can also be named in a [configuration](#environment), under the same
names, where a `version` may be pinned:

```yaml
extensions:
  - name: strings
    version: 2
  - name: network
```

`--ext` adds to whatever the configuration already asks for. Names given
without a version get the newest one. cel-go's names for an extension, such as
`two-var-comprehensions` or `cel.lib.ext.strings`, work anywhere these do.

Run `cells --help` for the full list of supported names.

## Diagnostics

`cells` publishes diagnostics as a file is opened and edited. Clients that
implement the LSP [pull model](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.18/specification/#textDocument_pullDiagnostics) can ask for them instead; set `pullDiagnostics` in
your editor's `initializationOptions`:

```json
{ "pullDiagnostics": true }
```

The two models are mutually exclusive. With `pullDiagnostics` on, `cells`
advertises the capability and stops publishing, so a client that does both does
not show every diagnostic twice. The trade is that an edit to a configuration
reaches an open file when the client next asks, rather than as soon as `cells`
notices.

## Usage

### Neovim

Add to your config (e.g. `~/.config/nvim/init.lua`):

```lua
vim.lsp.config("cells", {
  filetypes = { "cel" },
  cmd = { "cells", "serve" },
})
vim.lsp.enable("cells")
```

Neovim recognizes `.cel` files by default as of [0.12](https://github.com/neovim/neovim/pull/37834).

Anything this README gives as `initializationOptions` goes in `init_options`:

```lua
vim.lsp.config("cells", {
  filetypes = { "cel" },
  cmd = { "cells", "serve" },
  init_options = {
    config = "/path/to/cel.yaml",
    pullDiagnostics = true,
  },
})
```

Neovim does not open the `.proto` source that go to definition leads to with
[descriptor sets](#protobuf-schemas) on its own. Declare support for it, and
ask `cells` for the text:

```lua
vim.lsp.config("cells", {
  capabilities = {
    workspace = { textDocumentContent = { dynamicRegistration = false } },
  },
  handlers = {
    -- Reload an open .proto when its descriptor set changes. Requires Neovim 0.13.
    ["workspace/textDocumentContent/refresh"] = function(_, params)
      vim.api.nvim_buf_call(vim.uri.to_buf(params.uri), vim.cmd.edit)
      return vim.NIL
    end,
  },
})

vim.api.nvim_create_autocmd("BufReadCmd", {
  pattern = "cells-proto:/*",
  callback = function(ev)
    local client = assert(vim.lsp.get_clients({ name = "cells" })[1], "cells is not running")
    local response = assert(client:request_sync("workspace/textDocumentContent", { uri = ev.match }))
    assert(not response.err, response.err and response.err.message)
    vim.api.nvim_buf_set_lines(ev.buf, 0, -1, false, vim.split(response.result.text, "\n"))
    vim.bo[ev.buf].buftype = "nofile"
    vim.bo[ev.buf].readonly = true
    vim.bo[ev.buf].filetype = "proto"
  end,
})
```

To verify it's working, open a `.cel` file and run `:checkhealth lsp` or `:LspInfo`.
