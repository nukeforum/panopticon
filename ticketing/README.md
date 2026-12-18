# ticketing

Panopticon's plugin point for a ticketing system: what happens to the ticket
behind one of your PRs once it merges. Panopticon itself knows no ticketing
system. When a SELF PR merges it reports the PR to the active **provider**, shows
the provider's items in the tickets panel (`J`), passes the keys pressed there
back to it, and runs the provider's long work off the UI thread. Every word in
the panel, and every decision about a ticket, comes from the provider.

Code: `provider.go` (the contract), `registry.go` (compiled-in providers and the
choice of the active one), `rpc.go` (side-loading over stdin/stdout). The watch
side is [`../internal/tui/tickets.go`](../internal/tui/tickets.go); the core
side (merged-PR detection, poll, config) is
[`../internal/core/tickets.go`](../internal/core/tickets.go).

## Providers: compiled in or side-loaded

A provider is a Go value implementing `ticketing.Provider`. It reaches panopticon
one of two ways, and panopticon treats both the same.

- **Compiled in (the default).** A package calls `ticketing.Register` from an
  `init` function, and a `main` imports it and runs panopticon's command line,
  `cli.Main`:

  ```go
  package main

  import (
      "panopticon/cli"
      _ "example.com/my-provider" // its init calls ticketing.Register
  )

  func main() { cli.Main() }
  ```

  Built from another module, that `main` needs `require panopticon v0.0.0` and
  `replace panopticon => <path to this repo>` in its `go.mod`. The binary is all
  of panopticon, with the provider in it. `panopticon --help` lists the
  compiled-in providers. This repository's own build has none.

- **Side-loaded (at execution time).** A separate program whose `main` is
  `os.Exit(ticketing.Main(provider))`. `config.json` names it in
  `ticketing.exec`, and panopticon starts it when it is chosen. The two talk over
  the program's stdin and stdout (see [Protocol](#protocol)). The program can be
  rebuilt without rebuilding panopticon: switch away and back (or restart
  `watch`) to load the new build. If it crashes, its work fails, but `watch`
  keeps running.

One codebase can ship both ways: a `register` package for compiling it in, and a
`main` that calls `ticketing.Main` for side-loading.

## Choosing one

`config.json`'s `ticketing` object:

```json
{
  "ticketing": {
    "provider": "jira",
    "exec": ["~/tools/my-provider/bin/my-provider"],
    "options": {
      "jira": { "site": "example.atlassian.net" }
    }
  }
}
```

| Field | Meaning |
|---|---|
| `provider` | `off`, a compiled-in provider's name, or `exec` (the `exec` program). Unset: the first compiled-in provider (by name), else `exec` if a program is set, else `off`. |
| `exec` | The side-loaded program and its arguments. A leading `~/` is the home folder. |
| `options` | Each provider's own configuration, keyed by provider name and passed to it verbatim (`Env.Options`). The same name keys it whether it is compiled in or side-loaded. |

The settings screen's `tickets` row steps through `off`, the compiled-in
providers, and `exec` (when a program is set). It switches the provider live and
saves the choice. Switching cancels the old provider's running work and closes
it. The new one's `Resume` picks up whatever was left, because both read the same
state directory. A provider's own settings rows (`Settings`) follow the fixed
rows. A changed setting comes back as `Outcome.Options` and is saved into
`ticketing.options.<name>`.

A provider that fails to start (an unknown name, a program that won't run, an
`Open` error such as missing options) leaves ticketing off for that run. The
startup status line and the `J` panel say why.

## The contract

```go
type Provider interface {
    Name() string  // stable id: registry key, options key
    Title() string // shown to the user, e.g. "Jira"
    Open(env Env) error
    Close() error
    Record(prs []MergedPR) (Outcome, error)
    Resume() (Outcome, error)
    Work(ctx context.Context, id string) (Outcome, error)
    Act(id, key string) (Outcome, error)
    Items() ([]Item, error)
    Settings() ([]Setting, error)
    Set(key, value string) (Outcome, error)
}
```

- **Only `Work` may be slow.** Panopticon calls every other method from its UI
  thread; a side-loaded provider's other calls time out after 15s. Anything that
  waits on a network or an agent session belongs in `Work`. Work calls run
  concurrently with each other and with the other methods, so a provider guards
  its own state.
- **`Outcome`** is how a provider asks for things: `Message` for the status
  line, `Work` for item IDs to run `Work` on next, and `Options` to persist new
  settings. A typical flow: `Record` stores a merge and returns its ID in
  `Work`. `Work` does the slow part and leaves the item needing the user. `Act`,
  on a key press, changes the item at once and returns its ID in `Work` again.
- **Persistence is the provider's.** It keeps its own files in `Env.StateDir`
  under names of its own. `Record` must persist before it returns, because
  `poll` (cron) only records: it runs no `Work`, so whatever `Record` queues must
  come back from the next `watch`'s `Resume`. A merge a provider could not take
  (it did not start, or `Record` failed) is kept by panopticon and handed to
  `Record` again on the next try, so `Record` ignores a PR it already has.
- **Cancellation.** A cancelled `Work` (the provider was switched away, or
  watch quit) should leave its item for `Resume`. A result that arrives from a
  provider that has since been replaced is dropped.
- **Items** carry their own presentation: `Label`, `State`, `Tone`, `Summary`,
  `Note` and `Details`, the `Actions` that apply now (`enter` runs the first),
  `Attention` (counted in the header, `<title>: N waiting on you`; `J`
  opens on the first one), `Busy`, and `URL`, the ticket's web page, which the
  panel's `o` key opens in the browser. The selected item's actions are listed,
  key and label, on the panel's tip line. All provider text is shown as printable
  ASCII only, so a provider can't put control sequences on the terminal, and
  only an absolute `http`/`https` URL with no spaces or control characters is
  opened.
- **The panel's own keys** are `↑`/`↓` (`k`/`j`), `o`, `J`, `esc` and `q`. An
  action can't use one of them: the panel handles the key itself.
- **`Commander`** (optional) gives a provider commands of its own, run as
  separate processes: `Env.Self` plus arguments. Compiled in, `Env.Self` is
  `panopticon __ticketing <name>`; side-loaded, it is the program itself. This
  is how a provider puts a hook in front of an agent session it starts.

## Protocol

Side-loaded providers speak newline-delimited JSON on stdin/stdout. Requests can
be answered in any order, and their IDs pair them up:

```text
→ {"id":1,"method":"hello"}
← {"id":1,"result":{"protocol":1,"name":"jira","title":"Jira"}}
→ {"id":2,"method":"open","params":{"state_dir":"…","clone_dir":"…","repo":"o/r","base_branch":"main","debug":false,"options":{…},"self":["…"]}}
← {"id":2,"result":{}}
→ {"id":3,"method":"work","params":{"id":"43548"}}
→ {"method":"cancel","params":{"id":3}}
← {"id":3,"error":"context canceled"}
```

The methods are the Provider's in lower case: `open`, `close`, `record` (params:
the PR list), `resume`, `work` (`{"id"}`), `act` (`{"id","key"}`), `items`,
`settings`, `set` (`{"key","value"}`), plus `hello`, which comes first. An
answer whose `protocol` isn't `ProtocolVersion` is refused. `cancel` gets no
reply. `Serve` handles `hello`, `open` and `close` in order, before any request
sent after them, and answers every other method with an error until an `open`
has succeeded and after `close`, so a provider is never called unopened. `close`
cancels the `work` still running. When stdin closes, `Serve` cancels whatever is
still running, closes the provider (if it opened and was not closed) and
returns. The program's stderr is appended to
`$PANOPTICON_DIR/ticketing-exec.log`.
