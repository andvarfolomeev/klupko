# klupko

*Klupko* (Serbian: “a ball of yarn”) is a language server that turns any LSP editor into a linked-notes tool in the spirit of Obsidian: a folder of markdown files, `[[wikilinks]]`, backlinks, tags and a live graph in the browser.

It works with existing Obsidian vaults: links are resolved the same way (by name or path suffix, case-insensitive, nearest note first).

## Features

| | LSP method |
|---|---|
| Completion of `[[note`, `[[note#heading`, `[[note#^block`, `![[attachment`, `#tag`, aliases from front matter | `textDocument/completion` |
| Go to the note, heading or block under the cursor | `textDocument/definition`, `documentLink` |
| Backlinks: on a link, the links to its target; on a heading, the links to that heading; elsewhere, to the current note; on a tag, every use of it | `textDocument/references` |
| Preview of the linked note, section or block; notes with a tag | `textDocument/hover` |
| Broken links, missing headings and blocks, ambiguous links | diagnostics |
| Outline of headings; search across notes, aliases and headings | `documentSymbol`, `workspace/symbol` |
| Rename a note from any `[[link]]` to it, or a heading, updating every link | `textDocument/rename` |
| Links are updated when files or folders are renamed in the editor | `workspace/willRenameFiles` |
| Create a note for a broken link; extract the selection into a new note; convert between `[[wikilinks]]` and `[markdown](links.md)` | `textDocument/codeAction` |
| Graph in the browser, live, following the note you are in; click a node to open it | `klupko.graph` command |
| Daily notes | `klupko.daily` command |

### Commands

| Command | Arguments |
|---|---|
| `klupko.graph` | optional document URI to focus |
| `klupko.daily` | optional day offset: `0` today, `-1` yesterday, `1` tomorrow |
| `klupko.createNote` | note name or vault path |
| `klupko.reindex` | |

### Settings (`initializationOptions`)

```json
{ "dailyFolder": "daily", "dailyFormat": "2006-01-02", "newNoteFolder": "" }
```

`dailyFormat` is a [Go time layout](https://pkg.go.dev/time#pkg-constants).

## Install

```sh
go install github.com/andvarfolomeev/klupko/cmd/klupko@latest
# or
nix profile install github:andvarfolomeev/klupko
```

### Nix flake

```nix
inputs.klupko = {
  url = "github:andvarfolomeev/klupko";
  inputs.nixpkgs.follows = "nixpkgs";
};
```

Then either add the package directly:

```nix
home.packages = [ inputs.klupko.packages.${pkgs.stdenv.hostPlatform.system}.default ];
```

or apply `inputs.klupko.overlays.default` and use `pkgs.klupko`.

## Editors

The vault is the workspace root (the folder you open).

### Neovim (0.11+)

```lua
vim.lsp.config('klupko', {
  cmd = { 'klupko' },
  filetypes = { 'markdown' },
  root_markers = { '.obsidian', '.git' },
  init_options = { dailyFolder = 'daily' },
})
vim.lsp.enable('klupko')

local function klupko(command, args)
  local client = vim.lsp.get_clients({ name = 'klupko', bufnr = 0 })[1]
  if client then client:exec_cmd({ title = command, command = command, arguments = args }) end
end
vim.keymap.set('n', '<leader>ng', function() klupko('klupko.graph', { vim.uri_from_bufnr(0) }) end)
vim.keymap.set('n', '<leader>nd', function() klupko('klupko.daily', { 0 }) end)
```

The graph follows the cursor through `documentHighlight`; to have it called on cursor move:

```lua
vim.api.nvim_create_autocmd('CursorHold', { pattern = '*.md', callback = function() vim.lsp.buf.document_highlight() end })
```

### Helix

`~/.config/helix/languages.toml`:

```toml
[language-server.klupko]
command = "klupko"
config = { dailyFolder = "daily" }

[[language]]
name = "markdown"
language-servers = ["klupko"]
```

## Development

The toolchain comes from [devenv](https://devenv.sh): `devenv shell`, then `go test ./...`.

```
cmd/klupko       entry point (LSP over stdio)
internal/vault   parsing and the index: notes, links, headings, blocks, tags, link resolution
internal/lsp     JSON-RPC and the LSP handlers
internal/graph   HTTP server and the browser graph (SSE for live updates)
testdata/vault   sample vault used by tests
```
