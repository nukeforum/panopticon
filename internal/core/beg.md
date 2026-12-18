# Review-beg (Slack review requests)

Code: `beg.go` (store, guards, eligibility, compose/send), `chat.go`; the TUI
side (checkbox, channel prompt, `d` panel, `B`) is `../tui/begflow.go`.

Flag your own PRs for a review request. Begging is **clock-driven**: every
collect tick automatically composes an eligible batch per channel into a
pending **beg draft**, which you review — **accept** (posts to Slack) or
**reject** (discard) — in a dedicated full-screen review panel. `B` runs the
same eligibility on demand; nothing is ever sent without your explicit
accept.

- **Checkbox column (SELF PRs).** Every SELF PR row starts with a checkbox:
  `[ ]` unflagged · `[x]` flagged (bright-cyan when color is on) · `[.]`
  already begged today (dimmed). Click it, or enter row focus on SELF
  (`→`/`enter`) and press `space` on the focused row.
- **Channel prompt.** Toggling a PR *on* opens a one-line prompt pre-filled
  with your last target (before any, `config.json` `begChannel`, else empty). `Enter` flags it for that
  channel; `Esc` cancels and leaves it unflagged. Toggling *off* clears the
  flag entirely.
- **Clock trigger.** On every collect tick (and via `poll`, report-only), and
  on demand with **`B`**, panopticon computes the eligible set — flagged
  **AND** open **AND not APPROVED AND** last beg **not today**, **Mon–Fri**
  only (weekends refuse with a reason in the action bar) — via one shared
  predicate (`BegStore.ClockBatches`). Eligible PRs are grouped by target
  channel; each channel is **composed at most once per weekday** (the
  `lastBegOn` guard is stamped only on a successful post).
- **Compose → stage a draft.** Each eligible channel batch is composed via a
  headless `claude -p "/beg <channel> <urls>"` told to *compose only*
  (allow-listed to `Read` + `slack_search_channels`; **no** send tool),
  which writes the batched message + resolved channel to the status file.
  The result is staged as an **ephemeral beg draft** — one per channel, held
  in memory, **not** a `jobs.json` entry and **not** persisted. A channel
  that already has a pending draft (or a compose in flight) is not
  recomposed.
- **Draft-ready indicator + review panel.** When ≥1 draft is pending, the
  pinned header shows `beg drafts: N ready`, and the tip line offers `d`.
  Press **`d`** to open the
  full-screen beg-review panel: `↑`/`↓` move between drafts, **`a`/`enter`**
  POST the selected draft to its channel, **`x`** discard it, `PgUp`/`PgDn`
  scroll the message, `d`/`esc`/`q` close.
- **Accept posts.** Accepting reuses the existing send path (`SendBegJob`):
  on success each covered PR is stamped `lastBegOn = today` (the once/day
  guard), the draft is cleared. The send session deliberately does **not**
  invoke `/beg`, so that skill's send-approval hook never registers and
  cannot hang the headless session. Default is **direct**
  (`slack_send_message`, posts immediately); set `PANOPTICON_BEG_SEND=draft`
  for the hook-safe fallback (`slack_send_message_draft` lands a Slack draft
  you send by hand). **Reject** just discards the draft — no `lastBegOn`
  stamp.
- **Auto-clear on approval.** Each tick, any flagged PR whose review decision
  is now `APPROVED` has its flag cleared (`ClearApprovedBegs`).
- **Persistence.** Flags live in `$PANOPTICON_DIR/beg.json`
  (`{"flags":{"<pr>":{"target","lastBegOn"}},"lastTarget"}`), written
  atomically — never in `state.json`. `PANOPTICON_TODAY` (`YYYY-MM-DD`)
  overrides "today" for the guards so tests are deterministic.
