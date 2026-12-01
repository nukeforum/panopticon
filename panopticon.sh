#!/usr/bin/env bash
#
# panopticon.sh — GitHub PR watcher with a stable TUI and agent-based collection.
#
# Data collection is delegated, each tick, to a headless Claude Code session
# (`claude -p ... --output-format json`) that gathers + diffs WITH model
# judgment (bot-noise filtering, UNKNOWN-mergeState preservation, human-readable
# change summaries) and returns STRICT JSON. The CLI never re-does that work: it
# only renders the returned rows, fires notifications, and persists the returned
# state snapshot. There is intentionally NO bash-gather fallback for collection.
#
# Subcommands:
#   start [interval]   Write config.json (resolved interval), print the cron
#                      hint, and run ONE collector session to establish the
#                      baseline state.json. No notifications (baseline).
#   watch [opts]       Long-running alt-screen TUI. Owns the timer. Each tick:
#                      spawn collector -> parse JSON -> repaint frame -> fire one
#                      notification per changed item -> persist state.json.
#                      Options: --ticks N | --once | --interval SECONDS
#   poll               One-shot for cron/logging: one collector session ->
#                      render to stdout (non-TUI) -> notify -> persist.
#   stop               Remove any panopticon cron entry (or print how to).
#
# Environment overrides:
#   PANOPTICON_DIR          State/config dir (default ~/.panopticon). Point
#                           at a scratch dir to test safely.
#   PANOPTICON_COLLECT_CMD  If set, used as the collector command instead of the
#                           real `claude -p` invocation. The prompt is available
#                           on stdin and in $PANOPTICON_PROMPT. Its stdout must be
#                           the collector JSON (or a claude json envelope). Used
#                           for testing with canned JSON.
#   PANOPTICON_COLLECT_MODEL Model alias for the real collector (default: haiku).
#   PANOPTICON_NOTIFY       0 = dry-run notifications (echo the command instead of
#                           firing). Default 1 (fire).
#
# Requires: jq, BSD/macOS date, and either `claude` (real collection) or
# PANOPTICON_COLLECT_CMD. Uses terminal-notifier if on PATH (clickable), else
# osascript, else report-only.

set -uo pipefail

PANOPTICON_DIR="${PANOPTICON_DIR:-$HOME/.panopticon}"
STATE="$PANOPTICON_DIR/state.json"
CONFIG="$PANOPTICON_DIR/config.json"
DEBUG_LOG="$PANOPTICON_DIR/panopticon-debug.log"
LAST_ERROR_FILE="$PANOPTICON_DIR/panopticon-last-error.txt"
PANOPTICON_DEBUG="${PANOPTICON_DEBUG:-0}"
COLLECT_ATTEMPT_LABEL=""
_PANOPTICON_HYPERLINKS=0
_PANOPTICON_COLOR=0
DEFAULT_INTERVAL=600

die() { echo "panopticon: $*" >&2; exit 1; }
command -v jq >/dev/null 2>&1 || die "jq not found on PATH"

# ---- notifier detection (once) --------------------------------------------
if command -v terminal-notifier >/dev/null 2>&1; then
  NOTIFIER="terminal-notifier"
elif command -v osascript >/dev/null 2>&1; then
  NOTIFIER="osascript"
else
  NOTIFIER=""
  echo "panopticon: warning — neither terminal-notifier nor osascript found; notifications disabled (report-only)." >&2
fi

WORK="$(mktemp -d "${TMPDIR:-/tmp}/panopticon.XXXXXX")"
IN_TUI=0
on_exit() { [ "$IN_TUI" = 1 ] && leave_alt; rm -rf "$WORK"; }
trap on_exit EXIT
trap 'exit 130' INT TERM

# ---- interval parsing ------------------------------------------------------
parse_interval() {
  local raw="${1:-}" n unit secs
  [ -z "$raw" ] && { echo "$DEFAULT_INTERVAL"; return; }
  if [[ "$raw" =~ ^([0-9]+)([smh]?)$ ]]; then
    n="${BASH_REMATCH[1]}"; unit="${BASH_REMATCH[2]}"
    case "$unit" in
      m) secs=$((n * 60)) ;;
      h) secs=$((n * 3600)) ;;
      *) secs=$n ;;
    esac
  else
    secs=$DEFAULT_INTERVAL
  fi
  [ "$secs" -lt 60 ] && secs=60
  [ "$secs" -gt 3600 ] && secs=3600
  echo "$secs"
}
read_interval() { jq -r '.intervalSeconds // 600' "$CONFIG" 2>/dev/null || echo "$DEFAULT_INTERVAL"; }

# ---- notification (unchanged mechanism) -----------------------------------
notify() {
  local subtitle="$1" message="$2" url="$3" grp="$4"
  if [ "${PANOPTICON_NOTIFY:-1}" = "0" ]; then
    case "$NOTIFIER" in
      terminal-notifier) echo "    [notify:dry] terminal-notifier -title \"Panopticon\" -subtitle \"$subtitle\" -message \"$message\" -open \"$url\" -group \"panopticon-$grp\"" ;;
      osascript)         echo "    [notify:dry] osascript -e 'display notification \"$message\" with title \"Panopticon\" subtitle \"$subtitle\"'" ;;
      *)                 echo "    [notify:dry] (no notifier) $subtitle — $message" ;;
    esac
    return
  fi
  case "$NOTIFIER" in
    terminal-notifier)
      terminal-notifier -title "Panopticon" -subtitle "$subtitle" -message "$message" -open "$url" -group "panopticon-$grp" >/dev/null 2>&1 || true ;;
    osascript)
      osascript -e "display notification \"${message//\"/\'}\" with title \"Panopticon\" subtitle \"${subtitle//\"/\'}\"" >/dev/null 2>&1 || true ;;
    *) : ;;
  esac
}

fire_notifications() {
  local json="$1" count note emoji number message title url
  count=$(printf '%s' "$json" | jq '.notifications | length' 2>/dev/null || echo 0)
  if [ "${count:-0}" -eq 0 ]; then
    return 0
  fi
  while IFS= read -r note; do
    [ -z "$note" ] && continue
    emoji=$(printf '%s'  "$note" | jq -r '.emoji // "•"')
    number=$(printf '%s' "$note" | jq -r '.number // "?"')
    message=$(printf '%s' "$note" | jq -r '.message // "changed"')
    title=$(printf '%s'  "$note" | jq -r '.title // ""')
    url=$(printf '%s'    "$note" | jq -r '.url // ""')
    notify "$emoji #$number $message" "$title" "$url" "$number"
  done < <(printf '%s' "$json" | jq -c '.notifications[]')
}

# ---- collector -------------------------------------------------------------
# Build the collector prompt. The session GATHERS FACTS (with judgment) for every
# OPEN PR and authors notification summaries — it does NOT emit display tables or a
# state blob. The CLI derives tables/flags/state and owns merged/closed detection.
build_prompt() {
  local stored="$1" repo="$2"
  printf '%s\n' "Act as the Panopticon GitHub PR-watch data collector for repo ${repo}. Gather a compact FACT record for every OPEN pull request in the two populations and author notification summaries. Output STRICT JSON ONLY — no prose, no markdown fences, no tables, no state blob. Do NOT write files, do NOT schedule anything. Output ONE complete JSON object; ensure every { and [ is closed and the FINAL character is }. Do not stop until the top-level object is closed."
  printf 'REPO = %s . In EVERY gh command below, substitute this exact owner/name for <repo> and always pass --repo %s . Do NOT infer the repo from the working directory. If a gh call fails, still return the JSON object with whatever you gathered; never reply with prose.\n\n' "$repo" "$repo"
  printf '%s\n%s\n\n' "PRIOR_STATE (object keyed by PR number; use ONLY for UNKNOWN-ms preservation and to decide which notifications are new):" "$stored"
  cat <<'RULES'
BATCH THE GATHER — do NOT loop `gh pr view` per PR. Aim for a handful of turns:
- SELF (list, then per-PR): a single heavy `gh pr list --json ...statusCheckRollup,reviews,comments...`
  over ~100 PRs exceeds GitHub's GraphQL resource limits, so do NOT request those fields in the list call.
  First: gh pr list --repo <repo> --author "@me" --state open --limit 100 --json number
  Then for each number (run them in parallel, ~6 at a time):
  gh pr view <number> --repo <repo>
  --json number,title,url,isDraft,reviewDecision,mergeStateStatus,updatedAt,statusCheckRollup,reviews,comments,latestReviews
  Together these cover ALL your open PRs. Derive per PR:
    isDraft=isDraft (true when the PR is a draft),
    rd=reviewDecision, ms=mergeStateStatus, c=(comments|length), r=(reviews|length),
    lastReview=max(reviews[].submittedAt),
    fails=[statusCheckRollup entries with status=COMPLETED and conclusion NOT in
           SUCCESS/NEUTRAL/SKIPPED | .name // .context],
    stale = updatedAt older than 18h before now,
    myLastActivityAt = max over reviews[].submittedAt + comments[].createdAt where author is YOU,
    latestOthersActivityAt = same where author is NOT you AND NOT a bot (see below).
- OTHERS: gh search prs --repo <repo> --state open --reviewed-by @me  and
          gh search prs --repo <repo> --state open --commenter @me — union the numbers,
  drop any you authored. Then fetch reviews/comments/commits for that whole set in as
  FEW calls as possible — prefer ONE `gh api graphql` batched query (aliased
  repository(owner,name){pullRequest(number:N){reviews,comments,commits}} nodes) over
  N `gh pr view`s. If graphql is impractical, cap the per-PR calls but keep it to a few
  turns. Per OTHERS PR derive: myLastActivityAt (your latest review/comment),
  lastCommitAt = max(commit committedDate).

JUDGMENT:
- Bot-noise filtering: when computing latestOthersActivityAt / lastCommitAt and when
  authoring notifications, IGNORE activity by automation accounts (coderabbit(ai),
  danger-bot/dangerbot, buildkite-bot, any *-bot). Do not raise a
  reply/new-feedback/new-commit notification solely because a bot acted. (rd/ms/CI/stale
  are bot-agnostic.)
- Transient UNKNOWN mergeState: if a SELF PR's live ms is "UNKNOWN" or empty, ECHO the
  prior ms from PRIOR_STATE for that number (so ms is the last-known value). Do NOT emit
  a merge-state notification into or out of UNKNOWN.

NOTIFICATIONS — author ONE per changed item, each with a concise human summary, only for
OPEN PRs whose facts differ from PRIOR_STATE (the CLI will independently confirm the change
and stay silent otherwise, and adds merged/closed itself — you do NOT handle merged/closed):
- SELF: 🆕 new PR (not in PRIOR_STATE); review-decision flip (✅ approved / 🔴 changes
  requested / 👀 review required); merge-state change (🟢 clean / ⛔ blocked / 💥 conflict /
  🟡 unstable); ❌ CI failing (check newly red); 🕒 went stale (stale false->true);
  💬 reply from a human after your last comment/review.
- OTHERS: 🔁 new commit(s) since your last review/comment.
message examples: "approved by <user>", "new reply from <user>", "merge conflict",
"CI failing: <check>", "went stale", "2 new commits by <user>". If nothing changed,
notifications = [].

OUTPUT — STRICT JSON, exactly this schema (no other keys, no fences):
{
  "generatedAt": "<ISO8601 Z>",
  "prs": [
    { "number":<int>, "authoredByMe":true,  "title":"<str>", "url":"<str>", "isDraft":<bool>,
      "rd":"<reviewDecision or \"\">", "ms":"<mergeStateStatus or \"\">", "c":<int>, "r":<int>,
      "lastReview":<ISO|null>, "fails":[<check names>], "stale":<bool>,
      "myLastActivityAt":<ISO|null>, "latestOthersActivityAt":<ISO|null> },
    { "number":<int>, "authoredByMe":false, "title":"<str>", "url":"<str>",
      "myLastActivityAt":<ISO|null>, "lastCommitAt":<ISO|null> }
  ],
  "notifications": [ {"emoji":"<emoji>","number":<int>,"title":"<short title>","url":"<str>","message":"<one line>"} ]
}
`prs` = ONE record per currently-open PR, both populations (authoredByMe true=SELF,
false=OTHERS). Do NOT emit table1/responses/commits/state/mergedClosed — the CLI derives
those. Print ONLY the JSON object; ensure every { and [ is closed and the FINAL character
is }. Do not stop until the top-level object is closed.
RULES
}

strip_fences() { sed -E '/^[[:space:]]*```/d'; }   # drop any ``` or ```json fence line
slice_braces() {                                    # keep first '{' .. last '}' (trim prose)
  awk 'BEGIN{RS="\0"} {
    s=index($0,"{"); if(s==0){printf "%s",$0; next}
    e=0; for(i=length($0);i>=1;i--){ if(substr($0,i,1)=="}"){e=i;break} }
    if(e==0){printf "%s",substr($0,s)} else {printf "%s",substr($0,s,e-s+1)}
  }'
}
# Bounded balance-repair scanner: read a JSON payload, track string state
# (respecting \\ escapes), and — if the ONLY defect is unclosed {/[ at EOF —
# print the matching closers in reverse-stack order (innermost first). Exit 1
# (print nothing) if there is any unmatched/mismatched closer or an unterminated
# string (those are NOT a simple trailing-bracket drop, so we refuse to "repair").
# Byte-based scan is safe: {}[]"\ are all ASCII and never appear as UTF-8
# continuation bytes.
needed_closers() {
  awk '
    { buf = buf $0 "\n" }
    END{
      n = length(buf); instr = 0; esc = 0; bad = 0; stack = "";
      for (i = 1; i <= n; i++) {
        c = substr(buf, i, 1);
        if (instr) {
          if (esc) { esc = 0; continue }
          if (c == "\\") { esc = 1; continue }
          if (c == "\"") { instr = 0 }
          continue
        }
        if (c == "\"") { instr = 1; continue }
        if (c == "{" || c == "[") { stack = stack c; continue }
        if (c == "}" || c == "]") {
          L = length(stack);
          if (L == 0) { bad = 1; break }
          t = substr(stack, L, 1);
          if ((c == "}" && t == "{") || (c == "]" && t == "[")) { stack = substr(stack, 1, L - 1) }
          else { bad = 1; break }
        }
      }
      if (bad || instr) { exit 1 }          # unmatched closer / mismatched nest / open string
      out = "";
      for (i = length(stack); i >= 1; i--) { t = substr(stack, i, 1); out = out ((t == "{") ? "}" : "]") }
      printf "%s", out                       # empty if already balanced (caller treats as no-repair)
    }'
}

# Always-on failure capture: stash a diagnosable record even when debug is off.
# args: ts reason cmd_desc raw payload
_collect_fail() {
  mkdir -p "$PANOPTICON_DIR" 2>/dev/null
  { printf 'panopticon collector failure @ %s\n' "$1"
    printf 'reason : %s%s\n'  "${COLLECT_ATTEMPT_LABEL:+[$COLLECT_ATTEMPT_LABEL] }" "$2"
    printf 'command: %s\n\n' "$3"
    printf -- '--- raw collector stdout (untruncated) ---\n%s\n\n' "${4:-<none>}"
    printf -- '--- parsed payload (first 500 chars) ---\n%s\n' "$(printf '%s' "${5:-}" | head -c 500)"
  } > "$LAST_ERROR_FILE" 2>/dev/null
  if [ "${PANOPTICON_DEBUG:-0}" = "1" ]; then
    printf -- '--- VALIDATION FAILED: %s ---\n' "$2" >> "$DEBUG_LOG" 2>/dev/null
  fi
}

# Run the collector; echo validated collector JSON on stdout, or "COLLECT_ERR:<msg>".
collect() {
  local prompt="$1" raw payload cmd_desc ts missing
  ts="$(date -u +%FT%TZ)"
  # Guard: never spawn a collector (claude or stub) with an unresolved repo.
  if ! valid_repo "${REPO:-}"; then
    _collect_fail "$ts" "no repo configured (refusing to spawn collector)" "guard: repo='${REPO:-}'" "" ""
    echo "COLLECT_ERR:no repo configured"; return 1
  fi
  if [ -n "${PANOPTICON_COLLECT_CMD:-}" ]; then
    cmd_desc="PANOPTICON_COLLECT_CMD: $PANOPTICON_COLLECT_CMD"
    raw=$(printf '%s' "$prompt" | PANOPTICON_PROMPT="$prompt" bash -c "$PANOPTICON_COLLECT_CMD" 2>/dev/null)
  else
    if ! command -v claude >/dev/null 2>&1; then
      _collect_fail "$ts" "claude binary not found" "claude -p … (binary absent from PATH)" "" ""
      echo "COLLECT_ERR:claude binary not found"; return 1
    fi
    cmd_desc="claude -p <prompt> --output-format json --model ${PANOPTICON_COLLECT_MODEL:-haiku} --allowedTools Bash --append-system-prompt <no-fences-no-prose>"
    raw=$(claude -p "$prompt" \
            --output-format json \
            --model "${PANOPTICON_COLLECT_MODEL:-haiku}" \
            --allowedTools "Bash" \
            --append-system-prompt "You are a headless data collector. Output the raw JSON object ONLY — no \`\`\` code fences, no markdown, no prose before or after. Output ONE complete object: ensure every { and [ is closed and the FINAL character is } — do not stop until the top-level object is closed. Never render tables, never write files, never schedule anything." \
            2>/dev/null)
  fi

  if [ "${PANOPTICON_DEBUG:-0}" = "1" ]; then
    mkdir -p "$PANOPTICON_DIR" 2>/dev/null
    { printf '\n===== tick %s =====\n' "$ts"
      printf -- '--- collector command ---\n%s\n' "$cmd_desc"
      printf -- '--- raw collector stdout (untruncated) ---\n%s\n' "$raw"
    } >> "$DEBUG_LOG"
  fi

  if [ -z "$raw" ]; then
    _collect_fail "$ts" "empty collector output" "$cmd_desc" "" ""
    echo "COLLECT_ERR:empty collector output"; return 1
  fi

  # 1) Unwrap a `claude -p --output-format json` envelope ({..,"result":"<json str>"}).
  if printf '%s' "$raw" | jq -e 'type=="object" and has("result") and (has("prs")|not)' >/dev/null 2>&1; then
    payload=$(printf '%s' "$raw" | jq -r '.result')
  else
    payload="$raw"
  fi
  # 2) Strip markdown code fences the model may have wrapped the JSON in.
  payload=$(printf '%s' "$payload" | strip_fences)
  # 3) Trim leading prose / trailing junk: keep first '{' .. last '}'.
  payload=$(printf '%s' "$payload" | slice_braces)

  if [ "${PANOPTICON_DEBUG:-0}" = "1" ]; then
    printf -- '--- unwrapped payload (post .result, post-fence, post-slice) ---\n%s\n' "$payload" >> "$DEBUG_LOG"
  fi

  # 4) Bounded balance-repair: if it does not parse, and the ONLY defect is
  #    unclosed {/[ at EOF (the classic dropped-trailing-bracket LLM failure),
  #    append the matching closers (max 5) and re-validate. Never deletes/alters
  #    existing bytes; never inserts commas/quotes. Mid-payload corruption or an
  #    unmatched closer yields no closers -> still fails the schema guard below.
  local repaired=0 closers=""
  if ! printf '%s' "$payload" | jq -e '.' >/dev/null 2>&1; then
    closers=$(printf '%s' "$payload" | needed_closers 2>/dev/null) || closers=""
    if [ -n "$closers" ] && [ "${#closers}" -le 5 ]; then
      payload="${payload}${closers}"
      repaired="${#closers}"
    fi
    if [ "${PANOPTICON_DEBUG:-0}" = "1" ] && [ "$repaired" -gt 0 ]; then
      printf -- '--- balance-repair: appended %s closer(s) [%s] ---\n' "$repaired" "$closers" >> "$DEBUG_LOG"
    fi
  fi

  # 5) Schema guard — new facts contract: require `prs` (array) and `notifications`.
  missing=""
  if ! printf '%s' "$payload" | jq -e '.' >/dev/null 2>&1; then
    missing="payload-not-valid-json"
  else
    printf '%s' "$payload" | jq -e '(.prs|type)=="array"'          >/dev/null 2>&1 || missing="prs"
    [ -z "$missing" ] && { printf '%s' "$payload" | jq -e 'has("notifications")' >/dev/null 2>&1 || missing="notifications"; }
  fi
  if [ -n "$missing" ]; then
    local note=""; [ "$repaired" -gt 0 ] && note=" (repaired $repaired brackets, still off-schema)"
    _collect_fail "$ts" "invalid collector JSON (missing/invalid: $missing)$note" "$cmd_desc" "$raw" "$payload"
    echo "COLLECT_ERR:invalid collector JSON (missing $missing)$note"; return 1
  fi

  printf '%s' "$payload"
}

# Layer 3: one bounded self-correcting retry (HARD cap; PANOPTICON_MAX_RETRIES,
# default 1, 0 disables). Attempt 1 → on schema failure, re-spawn ONCE more with
# the failure reason appended to the prompt. Never a 3rd attempt.
collect_with_retry() {
  local base="$1" max="${PANOPTICON_MAX_RETRIES:-1}" attempt=0 out reason cur="$1"
  [ "$max" -ge 0 ] 2>/dev/null || max=1
  while :; do
    if [ "$attempt" -eq 0 ]; then COLLECT_ATTEMPT_LABEL="attempt 1"; else COLLECT_ATTEMPT_LABEL="retry $attempt/$max"; fi
    if out="$(collect "$cur")"; then printf '%s' "$out"; COLLECT_ATTEMPT_LABEL=""; return 0; fi
    reason="${out#COLLECT_ERR:}"
    if [ "$attempt" -ge "$max" ]; then
      COLLECT_ATTEMPT_LABEL=""
      if [ "$max" -gt 0 ]; then echo "COLLECT_ERR:${reason} (after ${max} retr$([ "$max" -eq 1 ] && echo y || echo ies))"
      else echo "COLLECT_ERR:${reason}"; fi
      return 1
    fi
    attempt=$((attempt + 1))
    cur="${base}

YOUR PREVIOUS OUTPUT WAS INVALID: ${reason}. Return ONLY the corrected JSON object matching the schema — one complete object, final character }, no prose, no code fences, no extra keys."
  done
}

write_state() {
  local json="$1"
  printf '%s' "$json" | jq '.state' > "$WORK/state.new" 2>/dev/null && mv "$WORK/state.new" "$STATE"
}

# ---- CLI-side derivation (facts `prs` -> render model + persisted state) ----
# Disposition of a dropped PR (merged vs closed). Stubbable via
# PANOPTICON_DISPOSITION_CMD (receives the number in $PANOPTICON_PR_NUMBER) so the
# merged/closed path is testable without real gh.
disposition_of() {
  local n="$1"
  if [ -n "${PANOPTICON_DISPOSITION_CMD:-}" ]; then
    PANOPTICON_PR_NUMBER="$n" bash -c "$PANOPTICON_DISPOSITION_CMD" 2>/dev/null
  else
    gh pr view "$n" --repo "$REPO" --json state,mergedAt,title,url 2>/dev/null \
      | jq --arg n "$n" '{number:($n|tonumber),title:.title,url:.url,disposition:(if (.mergedAt!=null or .state=="MERGED") then "merged" else "closed" end)}'
  fi
}
# merged/closed = stored PR numbers no longer in the live `prs` set. One
# disposition call each; emits a JSON array.
compute_merged_closed() {
  local prs="$1" stored="$2" n
  local nums; nums=$(jq -rn --argjson prs "$prs" --argjson stored "$stored" \
    '(($stored|keys_unsorted) - ($prs|map(.number|tostring)))[]' 2>/dev/null)
  : > "$WORK/mc.parts"
  for n in $nums; do disposition_of "$n" >> "$WORK/mc.parts"; done
  jq -s '.' "$WORK/mc.parts" 2>/dev/null || echo '[]'
}

write_derive_program() {
  [ -f "$WORK/derive.jq" ] && return 0
  cat > "$WORK/derive.jq" <<'JQ'
def isKnown(m): (m!=null) and (m!="") and (m!="UNKNOWN");
def revEmoji(rd): {"APPROVED":"✅","CHANGES_REQUESTED":"🔴","REVIEW_REQUIRED":"👀"}[rd] // "⚪";
def mrgEmoji(m): {"CLEAN":"🟢","BLOCKED":"⛔","DIRTY":"💥","UNSTABLE":"🟡"}[m] // "❔";
def revText(rd): {"APPROVED":"approved","CHANGES_REQUESTED":"changes requested","REVIEW_REQUIRED":"review required"}[rd] // "review updated";
def mrgText(m): {"CLEAN":"merge-clean","BLOCKED":"blocked","DIRTY":"merge conflict","UNSTABLE":"unstable"}[m] // "merge state changed";

($c.prs // [])           as $prs |
($c.notifications // []) as $modelNotifs |
($stored // {})          as $S |
($mc // [])              as $MC |
(reduce $modelNotifs[] as $x ({}; .[($x.number|tostring)] = $x.message)) as $mmsg |

($prs | map(
  . as $p | ($p.number|tostring) as $k | ($S[$k]) as $s |
  ($p.authoredByMe == true) as $isSelf |
  ($s == null) as $isNew |
  (if $isSelf then (if isKnown($p.ms) then $p.ms else (if $s!=null then ($s.ms) else ($p.ms) end) end) else null end) as $effMs |
  (if $isSelf then ((($p.myLastActivityAt)!=null) and (($p.latestOthersActivityAt)!=null) and (($p.latestOthersActivityAt) > ($p.myLastActivityAt))) else false end) as $resp |
  (if ($isSelf|not) then ((($p.myLastActivityAt)!=null) and (($p.lastCommitAt)!=null) and (($p.lastCommitAt) > ($p.myLastActivityAt))) else false end) as $comm |
  (if ($isSelf and ($isNew|not)) then ((($p.c) > ($s.c//0)) or (($p.r) > ($s.r//0)) or ((($p.lastReview)!=null) and ((($s.lastReview)==null) or (($p.lastReview) > ($s.lastReview))))) else false end) as $newFeedback |
  (if ($isSelf and ($isNew|not)) then (($p.rd // "") != ($s.rd // "")) else false end) as $rdFlip |
  (if ($isSelf and ($isNew|not)) then (isKnown($s.ms) and isKnown($effMs) and (($s.ms) != $effMs)) else false end) as $msChange |
  (if ($isSelf and ($isNew|not)) then ((((($p.fails)//[]) - (($s.fails)//[]))) | length > 0) else false end) as $ciFail |
  (if ($isSelf and ($isNew|not)) then ((($p.stale)==true) and ((($s.stale)//false)==false)) else false end) as $wentStale |
  ($isSelf and ($resp==true) and ($isNew or (($s.responseSinceMyComment)!=true))) as $replyNew |
  (($isSelf|not) and ($comm==true) and ($isNew or (($s.commitsSinceMyComment)!=true))) as $commitNew |
  ($isSelf and ($isNew or $newFeedback or $rdFlip or $msChange or $ciFail or $wentStale or $replyNew)) as $changed |
  # Deterministic, CLI-owned notification signal — ONE per changed item, NOT gated
  # on the model's notifications array. Model per-PR message text is used as the
  # body when present ($mmsg), else a synthesized concise message.
  (if ($isSelf and $changed) then
       (if $isNew then {e:"🆕",m:"opened"}
        elif $rdFlip then {e:revEmoji($p.rd//""),m:revText($p.rd//"")}
        elif $msChange then {e:mrgEmoji($effMs),m:mrgText($effMs)}
        elif $ciFail then {e:"❌",m:"CI failing"}
        elif $wentStale then {e:"🕒",m:"went stale"}
        elif $replyNew then {e:"💬",m:"new reply"}
        elif $newFeedback then {e:"💬",m:"new feedback"}
        else {e:"•",m:"updated"} end)
   elif (($isSelf|not) and $commitNew) then {e:"🔁",m:"new commit"}
   else null end) as $sig |
  {
    k:$k, isSelf:$isSelf, changed:$changed, replyNew:$replyNew, commitNew:$commitNew,
    resp:$resp, comm:$comm, effMs:$effMs, p:$p,
    notif: (if $sig == null then null else {emoji:$sig.e, number:($p.number), title:($p.title), url:($p.url), message:(($mmsg[$k]) // $sig.m)} end),
    stateRec: (if $isSelf then
        {authoredByMe:true, isDraft:(($p.isDraft)//false), rd:($p.rd//""), ms:$effMs, c:($p.c//0), r:($p.r//0), lastReview:($p.lastReview), fails:(($p.fails)//[]), stale:(($p.stale)//false), myLastActivityAt:($p.myLastActivityAt), latestOthersActivityAt:($p.latestOthersActivityAt), responseSinceMyComment:$resp}
      else
        {authoredByMe:false, myLastActivityAt:($p.myLastActivityAt), lastCommitAt:($p.lastCommitAt), commitsSinceMyComment:$comm}
      end)
  }
)) as $A |

{
  generatedAt: ($c.generatedAt // "—"),
  state: ($A | sort_by(.k|tonumber) | reverse | map({key:.k, value:.stateRec}) | from_entries),
  mergedClosed: ($MC | map({emoji:(if .disposition=="merged" then "🔀" else "🚪" end), number:.number, title:(.title // ""), url:(.url // "")})),
  table1: ($A | map(select(.isSelf)) | sort_by(.k|tonumber) | reverse | map(
     .p as $p | .effMs as $m | .changed as $ch |
     {number:($p.number), changed:$ch, draft:(($p.isDraft)//false), title:($p.title), url:($p.url),
      review:revEmoji($p.rd // ""), merge:mrgEmoji($m),
      flags: ((if (($p.stale)//false) then "🕒" else "" end) + (if ((($p.fails)//[])|length)>0 then (if (($p.stale)//false) then " ❌" else "❌" end) else "" end))}
  )),
  responses: ($A | map(select(.isSelf and (.resp==true))) | sort_by(.k|tonumber) | reverse | map(
     .p as $p | {number:($p.number), new:.replyNew, title:($p.title), url:($p.url)}
  )),
  commits: ($A | map(select((.isSelf|not) and (.comm==true))) | sort_by(.k|tonumber) | reverse | map(
     .p as $p | {number:($p.number), new:.commitNew, title:($p.title), url:($p.url)}
  )),
  notifications: (
     ([ $A[] | .notif | select(. != null) ])
     + ($MC | map({emoji:(if .disposition=="merged" then "🔀" else "🚪" end), number:.number, title:(.title // ""), url:(.url // ""), message:(if .disposition=="merged" then "merged" else "closed" end)}))
  )
}
JQ
}

# derive: collected facts JSON + prior state + merged/closed -> internal render model
# (identical shape to what render_stdout/render_frame/fire_notifications/write_state expect).
derive() {
  local collected="$1" stored="$2" mc="$3"
  write_derive_program
  jq -n --argjson c "$collected" --argjson stored "$stored" --argjson mc "$mc" -f "$WORK/derive.jq"
}

# ---- helpers: text ---------------------------------------------------------
asciiize() {
  printf '%s' "$1" \
    | sed $'s/\xe2\x80\x94/-/g; s/\xe2\x80\x93/-/g; s/\xe2\x80\x99/\x27/g; s/\xe2\x80\x98/\x27/g; s/\xe2\x80\x9c/"/g; s/\xe2\x80\x9d/"/g' \
    | LC_ALL=C tr -cd '\40-\176'
}
trunc() { local s="$1" n="$2"; if [ "${#s}" -gt "$n" ]; then printf '%s' "${s:0:$((n-2))}.."; else printf '%s' "$s"; fi; }
shortts() {  # ISO -> "MM-DD HH:MM", or "—"
  local t="$1"
  if [ -z "$t" ] || [ "$t" = "null" ]; then echo "—"; return; fi
  printf '%s-%s %s' "${t:5:2}" "${t:8:2}" "${t:11:5}"
}
hr() { printf '%*s' "$1" '' | tr ' ' '-'; }

# OSC 8 hyperlink: wrap already-sized VISIBLE text ($2) in a link to $1. The
# escapes are ZERO-WIDTH, so callers must size/pad/truncate the visible text
# FIRST, then pass it here — column math is unaffected. No-op (returns the plain
# visible text) unless hyperlinks are enabled, so non-supporting terminals and
# piped/redirected output degrade gracefully.
hyperlink() {
  if [ "${_PANOPTICON_HYPERLINKS:-0}" = "1" ]; then
    printf '\033]8;;%s\033\\%s\033]8;;\033\\' "$1" "$2"
  else
    printf '%s' "$2"
  fi
}
# Bright-green (SGR 92) wrap of an already-sized VISIBLE line; zero-width, so it
# never shifts columns. No-op unless color is enabled. Composes with OSC 8: the
# green wraps the whole line, any hyperlink escapes sit inside untouched.
green() {
  if [ "${_PANOPTICON_COLOR:-0}" = "1" ]; then
    printf '\033[92m%s\033[0m' "$1"
  else
    printf '%s' "$1"
  fi
}
# Gate render escapes. Hyperlinks/color are AUTO (on) only on a TTY;
# PANOPTICON_HYPERLINKS/PANOPTICON_COLOR = 1 forces on (test seam / user override),
# = 0 hard-disables. Piped/cron output (no TTY, unset) stays plain so log files
# carry no escape bytes.
set_hyperlinks() {
  case "${PANOPTICON_HYPERLINKS:-}" in
    0) _PANOPTICON_HYPERLINKS=0 ;;
    1) _PANOPTICON_HYPERLINKS=1 ;;
    *) if [ -t 1 ]; then _PANOPTICON_HYPERLINKS=1; else _PANOPTICON_HYPERLINKS=0; fi ;;
  esac
  case "${PANOPTICON_COLOR:-}" in
    0) _PANOPTICON_COLOR=0 ;;
    1) _PANOPTICON_COLOR=1 ;;
    *) if [ -t 1 ]; then _PANOPTICON_COLOR=1; else _PANOPTICON_COLOR=0; fi ;;
  esac
}

# ---- TUI: alt-screen -------------------------------------------------------
enter_alt() { tput smcup 2>/dev/null || printf '\033[?1049h'; tput civis 2>/dev/null || true; }
leave_alt() { tput cnorm 2>/dev/null || true; tput rmcup 2>/dev/null || printf '\033[?1049l'; }

# Build the frame into the global array FRAME (compact, column-aligned, ASCII cells).
build_frame() {
  local json="$1" countdown="$2" status="$3" cols="$4"
  local titlew row num changed title rev mrg flags nw
  FRAME=()
  FRAME+=(" PANOPTICON    repo ${REPO_DISP}    @${ME_DISP}")
  FRAME+=(" updated $(printf '%s' "$json" | jq -r '.generatedAt // "—"')    collector: ${status}    next tick in ${countdown}s    interval ${INTERVAL}s")
  FRAME+=("$(hr "$cols")")

  # merged/closed
  while IFS= read -r row; do
    [ -z "$row" ] && continue
    local e n t u nlink
    e=$(printf '%s' "$row" | jq -r '.emoji'); n=$(printf '%s' "$row" | jq -r '.number'); t=$(asciiize "$(printf '%s' "$row" | jq -r '.title')"); u=$(printf '%s' "$row" | jq -r '.url')
    nlink="$(hyperlink "$u" "#${n}")"
    FRAME+=(" ${e} ${nlink} $(trunc "$t" $((cols-12))) (dropped)")
  done < <(printf '%s' "$json" | jq -c '.mergedClosed[]?' 2>/dev/null)
  [ "$(printf '%s' "$json" | jq '.mergedClosed | length' 2>/dev/null || echo 0)" -gt 0 ] && FRAME+=("")

  # Table 1 — SELF (num, title, then trailing status cluster). A changed-this-cycle
  # row is rendered entirely bright-green (no ★). Draft PRs get a 📝 in the cluster.
  titlew=$((cols - 26)); [ "$titlew" -lt 16 ] && titlew=16
  FRAME+=("SELF PRs")
  FRAME+=("$(printf ' %-6s  %-*s  %s' '#' "$titlew" 'Title' 'Status')")
  while IFS= read -r row; do
    [ -z "$row" ] && continue
    num=$(printf '%s' "$row" | jq -r '.number')
    changed=$(printf '%s' "$row" | jq -r '.changed')
    title=$(asciiize "$(printf '%s' "$row" | jq -r '.title')")
    rev=$(printf '%s' "$row" | jq -r '.review'); mrg=$(printf '%s' "$row" | jq -r '.merge'); flags=$(printf '%s' "$row" | jq -r '.flags')
    local draft dglyph url numcell line
    draft=$(printf '%s' "$row" | jq -r '.draft'); dglyph=""; [ "$draft" = "true" ] && dglyph="📝 "
    url=$(printf '%s' "$row" | jq -r '.url'); numcell="$(hyperlink "$url" "$(printf '%-6s' "$num")")"
    line="$(printf ' %s  %-*s  %s%s %s %s' "$numcell" "$titlew" "$(trunc "$title" "$titlew")" "$dglyph" "$rev" "$mrg" "$flags")"
    [ "$changed" = "true" ] && line="$(green "$line")"
    FRAME+=("$line")
  done < <(printf '%s' "$json" | jq -c '.table1[]?' 2>/dev/null)
  [ "$(printf '%s' "$json" | jq '.table1 | length' 2>/dev/null || echo 0)" -eq 0 ] && FRAME+=(" (no open SELF PRs)")
  FRAME+=("")

  # 💬 responses — # + title only (clickable); newly-entered row is bright-green.
  titlew=$((cols - 12)); [ "$titlew" -lt 14 ] && titlew=14
  FRAME+=("💬 Responses to your comments (your PRs)")
  FRAME+=("$(printf ' %-6s  %-*s' '#' "$titlew" 'Title')")
  local any=0
  while IFS= read -r row; do
    [ -z "$row" ] && continue; any=1
    num=$(printf '%s' "$row" | jq -r '.number'); nw=$(printf '%s' "$row" | jq -r '.new')
    title=$(asciiize "$(printf '%s' "$row" | jq -r '.title')")
    local url numcell line; url=$(printf '%s' "$row" | jq -r '.url'); numcell="$(hyperlink "$url" "$(printf '%-6s' "$num")")"
    line="$(printf ' %s  %-*s' "$numcell" "$titlew" "$(trunc "$title" "$titlew")")"
    [ "$nw" = "true" ] && line="$(green "$line")"
    FRAME+=("$line")
  done < <(printf '%s' "$json" | jq -c '.responses[]?' 2>/dev/null)
  [ "$any" -eq 0 ] && FRAME+=(" (none)")
  FRAME+=("")

  # 🔁 commits on others' PRs — # + title only (clickable); newly-entered green.
  FRAME+=("🔁 Your review may be addressed — new commits (others' PRs)")
  FRAME+=("$(printf ' %-6s  %-*s' '#' "$titlew" 'Title')")
  any=0
  while IFS= read -r row; do
    [ -z "$row" ] && continue; any=1
    num=$(printf '%s' "$row" | jq -r '.number'); nw=$(printf '%s' "$row" | jq -r '.new')
    title=$(asciiize "$(printf '%s' "$row" | jq -r '.title')")
    local url numcell line; url=$(printf '%s' "$row" | jq -r '.url'); numcell="$(hyperlink "$url" "$(printf '%-6s' "$num")")"
    line="$(printf ' %s  %-*s' "$numcell" "$titlew" "$(trunc "$title" "$titlew")")"
    [ "$nw" = "true" ] && line="$(green "$line")"
    FRAME+=("$line")
  done < <(printf '%s' "$json" | jq -c '.commits[]?' 2>/dev/null)
  [ "$any" -eq 0 ] && FRAME+=(" (none)")
  FRAME+=("")
  FRAME+=("Key:")
  FRAME+=("review  ✅ approved · 🔴 changes requested · 👀 awaiting review · ⚪ no decision yet")
  FRAME+=("merge   🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown")
  FRAME+=("flags   🕒 stale (≥18h) · ❌ failing CI · 📝 draft")
  FRAME+=("marks   bright green = changed this cycle · 🔀 merged (dropped) · 🚪 closed/unmerged (dropped)")
}

# Alt-screen paint: cursor-home + per-line clear-to-EOL, clipped to terminal height.
paint_frame() {
  local n=0 max="$1"
  printf '\033[H'
  for line in "${FRAME[@]}"; do
    n=$((n + 1)); [ "$n" -ge "$max" ] && { printf ' … (frame clipped — enlarge terminal)\033[K'; break; }
    printf '%s\033[K\n' "$line"
  done
  printf '\033[J'
}

# Plain paint (Warp / non-alt terminals): clear screen+scrollback, print the WHOLE
# frame, let the terminal scroll. No cursor addressing, no height clipping, no
# smcup/rmcup — sidesteps partial alt-screen support.
paint_plain() {
  printf '\033[3J\033[2J\033[H'
  local line
  for line in "${FRAME[@]}"; do printf '%s\n' "$line"; done
}

# Robust terminal-height read: tput lines, else $LINES, else 50 — never trust a
# missing/tiny value (some terminals, e.g. Warp, under-report and over-clip).
term_lines() {
  local L; L=$(tput lines 2>/dev/null || echo "")
  case "$L" in ''|*[!0-9]*) L=0 ;; esac
  if [ "$L" -lt 10 ]; then
    L="${LINES:-0}"; case "$L" in ''|*[!0-9]*) L=0 ;; esac
  fi
  [ "$L" -lt 10 ] && L=50
  echo "$L"
}

repaint() {  # json countdown status — dispatches on RENDER_PLAIN
  local cols; cols=$(tput cols 2>/dev/null || echo 100)
  case "$cols" in ''|*[!0-9]*) cols=100 ;; esac
  [ "$cols" -lt 60 ] && cols=60
  build_frame "$1" "$2" "$3" "$cols"
  if [ "${RENDER_PLAIN:-0}" = "1" ]; then paint_plain; else paint_frame "$(term_lines)"; fi
}

# ---- non-TUI stdout render (poll) — markdown tables WITH full URLs ---------
# The visible URL token is OSC 8-wrapped (clickable) when hyperlinks are on; a
# changed/newly-entered row is wrapped bright-green when color is on. Both escapes
# are built in bash and passed to jq via --arg, so piped/redirected output carries
# no escape bytes and columns are unchanged.
render_stdout() {
  local json="$1" tmp
  local ESC O8 ST GRN RST hl co
  ESC=$(printf '\033'); O8="${ESC}]8;;"; ST="${ESC}\\"; GRN="${ESC}[92m"; RST="${ESC}[0m"
  hl="${_PANOPTICON_HYPERLINKS:-0}"; co="${_PANOPTICON_COLOR:-0}"
  local DEFS='def link(u): if $hl=="1" then $o8+u+$st+u+$o8+$st else u end; def col(s;ch): if ($co=="1" and ch) then $grn+s+$rst else s end;'
  local JQA=(--arg hl "$hl" --arg co "$co" --arg o8 "$O8" --arg st "$ST" --arg grn "$GRN" --arg rst "$RST")

  tmp=$(printf '%s' "$json" | jq -r "${JQA[@]}" "$DEFS"' .mergedClosed[]? | "\(.emoji) \(.title) — " + link(.url)')
  if [ -n "$tmp" ]; then
    echo "🔀 Merged/closed since last poll (dropped from tracking):"; printf '%s\n' "$tmp"; echo
  fi
  echo "| PR | Status |"; echo "|---|---|"
  printf '%s' "$json" | jq -r "${JQA[@]}" "$DEFS"' .table1[]? | col( "| " + .title + " | " + (if .draft then "📝 " else "" end) + .review + " " + .merge + (if (.flags|length)>0 then " " + .flags else "" end) + " — " + link(.url) + " |" ; .changed )'
  cat <<'KEY'
Key:
review  ✅ approved · 🔴 changes requested · 👀 awaiting review · ⚪ no decision yet
merge   🟢 clean · ⛔ blocked · 💥 conflict · 🟡 unstable · ❔ unknown
flags   🕒 stale (≥18h) · ❌ failing CI · 📝 draft
marks   bright green = changed this cycle · 🔀 merged (dropped) · 🚪 closed/unmerged (dropped)
KEY
  echo; echo "💬 Responses to your comments (your PRs):"
  echo "| PR |"; echo "|---|"
  tmp=$(printf '%s' "$json" | jq -r "${JQA[@]}" "$DEFS"' .responses[]? | col( "| " + .title + " — " + link(.url) + " |" ; .new )')
  if [ -n "$tmp" ]; then printf '%s\n' "$tmp"; echo "(bright green = newly entered this list since the previous poll)"; else echo "_(none)_"; fi
  echo; echo "🔁 Your review may be addressed — new commits (others' PRs):"
  echo "| PR |"; echo "|---|"
  tmp=$(printf '%s' "$json" | jq -r "${JQA[@]}" "$DEFS"' .commits[]? | col( "| " + .title + " — " + link(.url) + " |" ; .new )')
  if [ -n "$tmp" ]; then printf '%s\n' "$tmp"; echo "(bright green = newly entered this list since the previous poll)"; else echo "_(none)_"; fi
  echo
}

# ---- context & repo resolution --------------------------------------------
# A valid repo is a non-empty owner/name (with both halves), and never "?".
valid_repo() {
  case "${1:-}" in
    ?*/?*) [ "$1" != "?" ] && [ "${1%%/*}" != "" ] && [ "${1##*/}" != "" ] ;;
    *) return 1 ;;
  esac
}
read_config_repo() { jq -r '.repo // ""' "$CONFIG" 2>/dev/null || echo ""; }
# start: --repo arg > PANOPTICON_REPO > gh repo view (cwd).
resolve_repo_start() {
  local r="${1:-}"
  [ -z "$r" ] && r="${PANOPTICON_REPO:-}"
  [ -z "$r" ] && r="$(gh repo view --json nameWithOwner --jq '.nameWithOwner' 2>/dev/null || true)"
  printf '%s' "$r"
}
# watch/poll: --repo arg > PANOPTICON_REPO > config.json .repo. NEVER cwd.
resolve_repo_pinned() {
  local r="${1:-}"
  [ -z "$r" ] && r="${PANOPTICON_REPO:-}"
  [ -z "$r" ] && r="$(read_config_repo)"
  printf '%s' "$r"
}
# Pin REPO/REPO_DISP to the resolved repo; ME_DISP is cwd-independent (user login).
resolve_context() {
  REPO="${1:-}"
  REPO_DISP="${REPO:-?}"
  ME_DISP="$(gh api user --jq .login 2>/dev/null || echo '?')"
}
read_stored() { [ -f "$STATE" ] && jq -c '.' "$STATE" 2>/dev/null || echo '{}'; }

# ---- subcommands -----------------------------------------------------------
cmd_start() {
  local interval_arg="" repo_arg=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --repo)   shift; repo_arg="${1:-}" ;;
      --repo=*) repo_arg="${1#*=}" ;;
      --debug)  PANOPTICON_DEBUG=1 ;;
      -*)       die "start: unknown option '$1'" ;;
      *)        interval_arg="$1" ;;
    esac
    shift || true
  done
  local interval; interval="$(parse_interval "$interval_arg")"
  mkdir -p "$PANOPTICON_DIR"
  local repo; repo="$(resolve_repo_start "$repo_arg")"
  if ! valid_repo "$repo"; then
    echo "panopticon start: could not determine the repo — run from inside the target git repo, or pass --repo owner/name" >&2
    exit 1
  fi
  resolve_context "$repo"
  set_hyperlinks
  INTERVAL="$interval"
  jq -n --argjson i "$interval" --arg r "$repo" '{intervalSeconds:$i, repo:$r}' > "$CONFIG"
  echo "panopticon start — repo ${REPO_DISP}, @${ME_DISP}, interval ${interval}s (dir: $PANOPTICON_DIR)"
  echo
  local stored collected json baseline_state; stored="$(read_stored)"
  if collected="$(collect_with_retry "$(build_prompt "$stored" "$REPO")")"; then
    # Baseline = self-diff: derive the state from the facts, then re-derive against
    # that same state so nothing is flagged ★ and no notification is generated.
    baseline_state="$(derive "$collected" '{}' '[]' | jq -c '.state')"
    json="$(derive "$collected" "$baseline_state" '[]')"
    render_stdout "$json"
    write_state "$json"
    echo "Baseline snapshot written to $STATE (no notifications on baseline)."
  else
    echo "panopticon: baseline collection failed — ${collected#COLLECT_ERR:}" >&2
    echo "Config written; run 'watch' or 'poll' once the collector ($([ -n "${PANOPTICON_COLLECT_CMD:-}" ] && echo custom || echo claude)) is available. Diagnostics: $LAST_ERROR_FILE"
  fi
  echo
  print_cron_hint "$interval"
}

cmd_poll() {
  local repo_arg=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --repo)   shift; repo_arg="${1:-}" ;;
      --repo=*) repo_arg="${1#*=}" ;;
      --debug)  PANOPTICON_DEBUG=1 ;;
      *) die "poll: unknown option '$1'" ;;
    esac
    shift || true
  done
  mkdir -p "$PANOPTICON_DIR"
  local repo; repo="$(resolve_repo_pinned "$repo_arg")"
  if ! valid_repo "$repo"; then
    echo "panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first" >&2
    exit 1
  fi
  resolve_context "$repo"
  set_hyperlinks
  INTERVAL="$(read_interval)"
  local stored collected mc json; stored="$(read_stored)"
  echo "panopticon poll — repo ${REPO_DISP}, @${ME_DISP}, $(date -u +%FT%TZ) (dir: $PANOPTICON_DIR)"
  echo
  if ! collected="$(collect_with_retry "$(build_prompt "$stored" "$REPO")")"; then
    echo "panopticon: collection failed — ${collected#COLLECT_ERR:}" >&2
    echo "panopticon: diagnostics stashed at $LAST_ERROR_FILE" >&2
    exit 1
  fi
  mc="$(compute_merged_closed "$(printf '%s' "$collected" | jq -c '.prs')" "$stored")"
  json="$(derive "$collected" "$stored" "$mc")"
  render_stdout "$json"
  local n; n=$(printf '%s' "$json" | jq '.notifications | length')
  if [ "$n" -eq 0 ]; then echo "Steady-state: no changes this cycle — no notifications fired."
  else echo "Changes this cycle ($n) — one notification per changed item:"
    printf '%s' "$json" | jq -r '.notifications[] | "  - \(.emoji) #\(.number) \(.message) — \(.title) (\(.url))"'
    fire_notifications "$json"
  fi
  write_state "$json"
}

cmd_watch() {
  local ticks="" interval_override="" repo_arg="" force_plain=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --once)      ticks=1 ;;
      --ticks)     shift; ticks="${1:-1}" ;;
      --ticks=*)   ticks="${1#*=}" ;;
      --interval)  shift; interval_override="${1:-}" ;;
      --interval=*) interval_override="${1#*=}" ;;
      --repo)      shift; repo_arg="${1:-}" ;;
      --repo=*)    repo_arg="${1#*=}" ;;
      --plain)     force_plain=1 ;;
      --alt)       force_plain=0 ;;
      --debug)     PANOPTICON_DEBUG=1 ;;
      *) die "watch: unknown option '$1'" ;;
    esac
    shift || true
  done
  # Render-mode selection. Precedence: explicit flag > PANOPTICON_PLAIN env >
  # Warp auto-detect > default (alt-screen). RENDER_PLAIN: 1=plain, 0=alt.
  if   [ -n "$force_plain" ];                          then RENDER_PLAIN="$force_plain"
  elif [ -n "${PANOPTICON_PLAIN:-}" ];                 then RENDER_PLAIN=$([ "$PANOPTICON_PLAIN" = "1" ] && echo 1 || echo 0)
  elif [ "${TERM_PROGRAM:-}" = "WarpTerminal" ];       then RENDER_PLAIN=1
  else                                                      RENDER_PLAIN=0
  fi
  mkdir -p "$PANOPTICON_DIR"
  local repo; repo="$(resolve_repo_pinned "$repo_arg")"
  if ! valid_repo "$repo"; then
    # Fail fast BEFORE any screen setup so we never spawn a collector with no repo.
    echo "panopticon: no repo configured — run 'panopticon start [--repo owner/name]' first" >&2
    exit 1
  fi
  resolve_context "$repo"
  set_hyperlinks   # watch is a TTY -> hyperlinks on by default (both plain & alt)
  INTERVAL="${interval_override:-$(read_interval)}"
  [ "$INTERVAL" -ge 1 ] 2>/dev/null || INTERVAL=600

  # Alt-screen only in alt mode; plain mode never enters alt / sets IN_TUI (so the
  # EXIT trap performs no rmcup — Ctrl-C just exits).
  if [ "$RENDER_PLAIN" = "1" ]; then IN_TUI=0; else enter_alt; IN_TUI=1; fi
  local stored collected mc json status tick=0 remaining
  stored="$(read_stored)"
  local cached='{"generatedAt":"starting","mergedClosed":[],"table1":[],"responses":[],"commits":[],"notifications":[]}'

  while :; do
    repaint "$cached" "$INTERVAL" "running…"
    if collected="$(collect_with_retry "$(build_prompt "$stored" "$REPO")")"; then
      mc="$(compute_merged_closed "$(printf '%s' "$collected" | jq -c '.prs')" "$stored")"
      json="$(derive "$collected" "$stored" "$mc")"
      status="ok"; cached="$json"
      fire_notifications "$json"
      write_state "$json"
      stored="$(printf '%s' "$json" | jq -c '.state')"
    else
      status="ERROR: ${collected#COLLECT_ERR:} (see panopticon-last-error.txt)"
    fi
    tick=$((tick + 1))
    repaint "$cached" "$INTERVAL" "$status"
    { [ -n "$ticks" ] && [ "$tick" -ge "$ticks" ]; } && break
    remaining="$INTERVAL"
    while [ "$remaining" -gt 0 ]; do
      repaint "$cached" "$remaining" "$status"
      sleep 1
      remaining=$((remaining - 1))
    done
  done
  # EXIT trap restores the screen.
}

CRON_MARKER="# panopticon-watch"
print_cron_hint() {
  local interval="$1" mins; mins=$((interval / 60)); [ "$mins" -lt 1 ] && mins=1
  local self; self="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
  echo "Foreground dashboard:  $self watch"
  echo "Hands-off via cron (one-shot poll; cron granularity is minutes):"
  if [ "$mins" -ge 60 ]; then
    echo "  0 * * * * $self poll >> $PANOPTICON_DIR/panopticon.log 2>&1 $CRON_MARKER"
  else
    echo "  */$mins * * * * $self poll >> $PANOPTICON_DIR/panopticon.log 2>&1 $CRON_MARKER"
  fi
  echo "  (crontab -e ; the '$CRON_MARKER' marker lets 'panopticon stop' remove it.)"
}

cmd_stop() {
  local current; current="$(crontab -l 2>/dev/null)"
  if [ -n "$current" ] && printf '%s\n' "$current" | grep -qF "$CRON_MARKER"; then
    printf '%s\n' "$current" | grep -vF "$CRON_MARKER" | crontab -
    echo "panopticon stop — removed panopticon cron entr(ies):"
    printf '%s\n' "$current" | grep -F "$CRON_MARKER" | sed 's/^/  /'
  else
    echo "panopticon stop — no panopticon cron entry found. A foreground 'watch' is stopped with Ctrl-C."
    echo "If you scheduled polling another way (launchd, external scheduler), remove that entry manually."
  fi
}

# ---- dispatch --------------------------------------------------------------
mode="${1:-start}"
case "$mode" in
  start) shift || true; cmd_start "$@" ;;
  watch) shift || true; cmd_watch "$@" ;;
  poll)  shift || true; cmd_poll "$@" ;;
  stop)  cmd_stop ;;
  *)     die "unknown mode '$mode' (expected: start [interval] | watch [--ticks N|--once|--interval S|--plain|--alt|--debug] | poll [--debug] | stop)" ;;
esac
