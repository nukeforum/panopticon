package core

import "sort"

func isKnownMS(m string) bool { return m != "" && m != "UNKNOWN" }

// revEmoji maps a review decision to its notification emoji. A cleared/empty
// decision falls back to 👀 (there is no longer a ⚪ "no decision yet" state).
func revEmoji(rd string) string {
	switch rd {
	case "APPROVED":
		return "✅"
	case "CHANGES_REQUESTED":
		return "🔴"
	default:
		return "👀"
	}
}

// reviewGlyph is the Table 1 review-cluster glyph, with precedence: a decision
// (✅ approved / 🔴 changes requested) outranks everything; otherwise a pending
// PR shows ✉️ when feedback is waiting in the author's court, else 👀 awaiting
// review. ✉️ is the "waiting feedback" glyph — distinct from 👀 and from the
// 💬 Responses-section header.
func reviewGlyph(rd string, waitingFeedback bool) string {
	switch rd {
	case "APPROVED":
		return "✅"
	case "CHANGES_REQUESTED":
		return "🔴"
	}
	if waitingFeedback {
		return "✉️"
	}
	return "👀"
}

func mrgEmoji(m string) string {
	switch m {
	case "CLEAN":
		return "🟢"
	case "BLOCKED":
		return "⛔"
	case "DIRTY":
		return "💥"
	case "UNSTABLE":
		return "🟡"
	default:
		return "❔"
	}
}

func revText(rd string) string {
	switch rd {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes requested"
	case "REVIEW_REQUIRED":
		return "review required"
	default:
		return "review updated"
	}
}

func mrgText(m string) string {
	switch m {
	case "CLEAN":
		return "merge-clean"
	case "BLOCKED":
		return "blocked"
	case "DIRTY":
		return "merge conflict"
	case "UNSTABLE":
		return "unstable"
	default:
		return "merge state changed"
	}
}

// gt reports whether both timestamps are non-nil and a > b lexicographically
// (ISO8601 Z compares correctly as strings).
func gt(a, b *string) bool { return a != nil && b != nil && *a > *b }

// latestActivity returns the later of a PR's two activity timestamps — my last
// review/comment and the latest non-me/non-bot review/comment — or "" if
// neither is set. ISO8601 Z strings compare correctly lexicographically. Used
// to order the SELF (Table 1) rows by most-recent activity.
func latestActivity(p PRFact) string {
	latest := ""
	if p.MyLastActivityAt != nil {
		latest = *p.MyLastActivityAt
	}
	if p.LatestOthersActivityAt != nil && *p.LatestOthersActivityAt > latest {
		latest = *p.LatestOthersActivityAt
	}
	return latest
}

// failsDiffNonEmpty reports whether p.fails contains any element not in s.fails.
func failsDiffNonEmpty(p, s []string) bool {
	set := make(map[string]bool, len(s))
	for _, f := range s {
		set[f] = true
	}
	for _, f := range p {
		if !set[f] {
			return true
		}
	}
	return false
}

// aggRec holds the per-PR computed fields (the bash $A entries).
type aggRec struct {
	num       int
	isSelf    bool
	changed   bool
	replyNew  bool
	commitNew bool
	resp      bool
	comm      bool
	effMs     string
	p         PRFact
	notif     *Notif
	state     interface{}
}

// Derive is the facts->render+persistence transform (the port of derive.jq).
// stored is the prior state keyed by PR-number string; mc is the merged/closed
// disposition set already computed by the caller.
func Derive(facts Facts, stored PriorState, mc []DispRec) RenderModel {
	mmsg := map[int]string{}
	for _, n := range facts.Notifications {
		if n.Message != "" {
			mmsg[n.Number] = n.Message
		}
	}

	agg := make([]aggRec, 0, len(facts.PRs))
	for _, p := range facts.PRs {
		k := itoa(p.Number)
		s, present := stored[k]
		isSelf := p.AuthoredByMe
		isNew := !present

		effMs := ""
		if isSelf {
			if isKnownMS(p.MS) {
				effMs = p.MS
			} else if present {
				effMs = s.MS
			} else {
				effMs = p.MS
			}
		}

		resp := isSelf && gt(p.LatestOthersActivityAt, p.MyLastActivityAt)
		comm := !isSelf && gt(p.LastCommitAt, p.MyLastActivityAt)

		var newFeedback, rdFlip, msChange, ciFail, wentStale bool
		if isSelf && !isNew {
			lastReviewNewer := p.LastReview != nil && (s.LastReview == nil || *p.LastReview > *s.LastReview)
			newFeedback = p.C > s.C || p.R > s.R || lastReviewNewer
			rdFlip = p.RD != s.RD
			msChange = isKnownMS(s.MS) && isKnownMS(effMs) && s.MS != effMs
			ciFail = failsDiffNonEmpty(p.Fails, s.Fails)
			wentStale = p.Stale && !s.Stale
		}

		replyNew := isSelf && resp && (isNew || !s.ResponseSinceMyComment)
		commitNew := !isSelf && comm && (isNew || !s.CommitsSinceMyComment)
		changed := isSelf && (isNew || newFeedback || rdFlip || msChange || ciFail || wentStale || replyNew)

		var sigE, sigM string
		haveSig := false
		if isSelf && changed {
			haveSig = true
			switch {
			case isNew:
				sigE, sigM = "🆕", "opened"
			case rdFlip:
				sigE, sigM = revEmoji(p.RD), revText(p.RD)
			case msChange:
				sigE, sigM = mrgEmoji(effMs), mrgText(effMs)
			case ciFail:
				sigE, sigM = "❌", "CI failing"
			case wentStale:
				sigE, sigM = "🕒", "went stale"
			case replyNew:
				sigE, sigM = "💬", "new reply"
			case newFeedback:
				sigE, sigM = "💬", "new feedback"
			default:
				sigE, sigM = "•", "updated"
			}
		} else if !isSelf && commitNew {
			haveSig = true
			sigE, sigM = "🔁", "new commit"
		}

		var notif *Notif
		if haveSig {
			msg := sigM
			if m, ok := mmsg[p.Number]; ok {
				msg = m
			}
			notif = &Notif{Emoji: sigE, Number: p.Number, Title: p.Title, URL: p.URL, Message: msg}
		}

		var st interface{}
		if isSelf {
			fails := p.Fails
			if fails == nil {
				fails = []string{}
			}
			st = selfState{
				AuthoredByMe: true, IsDraft: p.IsDraft, RD: p.RD, MS: effMs,
				C: p.C, R: p.R, LastReview: p.LastReview, Fails: fails, Stale: p.Stale,
				MyLastActivityAt: p.MyLastActivityAt, LatestOthersActivityAt: p.LatestOthersActivityAt,
				ResponseSinceMyComment: resp, WaitingFeedback: p.WaitingFeedback,
			}
		} else {
			st = otherState{
				AuthoredByMe: false, MyLastActivityAt: p.MyLastActivityAt,
				LastCommitAt: p.LastCommitAt, CommitsSinceMyComment: comm,
			}
		}

		agg = append(agg, aggRec{
			num: p.Number, isSelf: isSelf, changed: changed, replyNew: replyNew,
			commitNew: commitNew, resp: resp, comm: comm, effMs: effMs, p: p,
			notif: notif, state: st,
		})
	}

	// Sorted-descending views.
	descByNum := func(recs []aggRec) []aggRec {
		out := append([]aggRec(nil), recs...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].num > out[j].num })
		return out
	}

	rm := RenderModel{GeneratedAt: orElse(facts.GeneratedAt, "—")}

	// state (object keyed by number).
	rm.State = map[string]interface{}{}
	for _, a := range agg {
		rm.State[itoa(a.num)] = a.state
	}
	// Carry forward stored PRs that left the live set but whose disposition is not
	// yet known (no mc record: the lookup failed or the PR is still open). Pruning
	// them now would lose their merged/closed notification for good.
	resolved := make(map[string]bool, len(mc))
	for _, d := range mc {
		resolved[itoa(d.Number)] = true
	}
	for k, prior := range stored {
		if _, live := rm.State[k]; !live && !resolved[k] {
			rm.State[k] = prior
		}
	}

	// DirtySelf: SELF PRs whose effective (known) mergeState is DIRTY (desc order).
	for _, a := range descByNum(agg) {
		if a.isSelf && a.effMs == "DIRTY" {
			rm.DirtySelf = append(rm.DirtySelf, a.num)
		}
	}

	// CIFailures: SELF PRs with failing checks (CI-triage signal), desc order.
	for _, a := range descByNum(agg) {
		if !a.isSelf || len(a.p.Fails) == 0 {
			continue
		}
		var urls []string
		for _, d := range a.p.FailDetails {
			if d.URL != "" {
				urls = append(urls, d.URL)
			}
		}
		rm.CIFailures = append(rm.CIFailures, CIFailure{Number: a.num, Checks: a.p.Fails, URLs: urls})
	}

	// FeedbackSelf: SELF PRs with changes requested OR waiting feedback (the
	// address-PR-feedback dispatch signal), desc order. A PR may also appear in
	// DirtySelf/CIFailures — EligibleJobs de-dupes to one intent per PR.
	for _, a := range descByNum(agg) {
		if a.isSelf && (a.p.RD == "CHANGES_REQUESTED" || a.p.WaitingFeedback) {
			rm.FeedbackSelf = append(rm.FeedbackSelf, a.num)
		}
	}
	// QueueReady: SELF PRs approved with nothing blocking them, not yet queued (the
	// auto-enqueue signal), desc order.
	for _, a := range descByNum(agg) {
		if a.isSelf && queueReady(a.p) {
			rm.QueueReady = append(rm.QueueReady, QueueCandidate{
				Number: a.num, NodeID: a.p.NodeID, HeadOid: a.p.HeadOid, Base: a.p.Base, Title: a.p.Title, URL: a.p.URL,
			})
		}
	}
	// ReviewOthers: OTHERS PRs with a commit since my last review/comment (the 🔁
	// condition), minus drafts — the re-review dispatch signal, desc order.
	for _, a := range descByNum(agg) {
		if !a.isSelf && a.comm && !a.p.IsDraft {
			rm.ReviewOthers = append(rm.ReviewOthers, ReviewCandidate{
				Number: a.num, Branch: a.p.Branch, Base: a.p.Base, LastCommitAt: *a.p.LastCommitAt,
			})
		}
	}
	for _, a := range agg {
		if a.isSelf && a.p.LatestOthersActivityAt != nil {
			if rm.OthersActivityAt == nil {
				rm.OthersActivityAt = map[int]string{}
			}
			rm.OthersActivityAt[a.num] = *a.p.LatestOthersActivityAt
		}
	}

	// mergedClosed rows.
	for _, d := range mc {
		rm.MergedClosed = append(rm.MergedClosed, MCRow{
			Emoji: dispEmoji(d.Disposition), Number: d.Number, Title: d.Title, URL: d.URL,
		})
	}

	// table1 (SELF, desc by most-recent activity — ties broken by PR number desc).
	selfAgg := make([]aggRec, 0, len(agg))
	for _, a := range agg {
		if a.isSelf {
			selfAgg = append(selfAgg, a)
		}
	}
	sort.SliceStable(selfAgg, func(i, j int) bool {
		ai, aj := latestActivity(selfAgg[i].p), latestActivity(selfAgg[j].p)
		if ai != aj {
			return ai > aj
		}
		return selfAgg[i].num > selfAgg[j].num
	})
	for _, a := range selfAgg {
		flags := ""
		if a.p.Stale {
			flags = "🕒"
		}
		if len(a.p.Fails) > 0 {
			if a.p.Stale {
				flags += " ❌"
			} else {
				flags += "❌"
			}
		}
		rm.Table1 = append(rm.Table1, Row{
			Number: a.p.Number, Changed: a.changed, Draft: a.p.IsDraft,
			Title: a.p.Title, URL: a.p.URL, Branch: a.p.Branch, Base: a.p.Base,
			Review: reviewGlyph(a.p.RD, a.p.WaitingFeedback), Merge: mrgEmoji(a.effMs), Flags: flags,
			RD: a.p.RD, MS: a.effMs, Failing: len(a.p.Fails) > 0, InMergeQueue: a.p.InMergeQueue, HeadOid: a.p.HeadOid,
		})
	}

	// responses (SELF & resp, desc).
	for _, a := range descByNum(agg) {
		if a.isSelf && a.resp {
			rm.Responses = append(rm.Responses, ListRow{Number: a.p.Number, New: a.replyNew, Title: a.p.Title, URL: a.p.URL})
		}
	}
	// commits (OTHERS & comm, desc).
	for _, a := range descByNum(agg) {
		if !a.isSelf && a.comm {
			rm.Commits = append(rm.Commits, ListRow{Number: a.p.Number, New: a.commitNew, Title: a.p.Title, URL: a.p.URL})
		}
	}

	// notifications: A-order signals, then merged/closed.
	for _, a := range agg {
		if a.notif != nil {
			rm.Notifications = append(rm.Notifications, *a.notif)
		}
	}
	for _, d := range mc {
		msg := "closed"
		if d.Disposition == "merged" {
			msg = "merged"
		}
		rm.Notifications = append(rm.Notifications, Notif{
			Emoji: dispEmoji(d.Disposition), Number: d.Number, Title: d.Title, URL: d.URL, Message: msg,
		})
	}

	return rm
}

func dispEmoji(d string) string {
	if d == "merged" {
		return "🔀"
	}
	return "🚪"
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
