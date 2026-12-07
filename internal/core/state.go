package core

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
)

// ReadStored loads state.json into a map keyed by PR-number string. A missing file
// yields an empty map (matching read_stored's `{}` default); entry points refuse a
// present-but-invalid one before reaching here (CheckStores).
func (a *App) ReadStored() PriorState {
	out := PriorState{}
	b, err := os.ReadFile(a.StatePath)
	if err != nil {
		return out
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return out
	}
	for k, v := range raw {
		var pr priorRec
		_ = json.Unmarshal(v, &pr)
		out[k] = pr
	}
	return out
}

// WriteState atomically persists the derived state object (temp file + rename),
// mirroring write_state (`jq '.state' > tmp && mv tmp state`).
func (a *App) WriteState(rm RenderModel) error {
	b, err := json.MarshalIndent(rm.State, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWrite(a.StatePath, b)
}

func atomicWrite(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".panopticon-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// Config is the full persisted settings schema (config.json). The first three
// fields (interval/repo/clonePath) predate the settings screen and keep their JSON
// keys + struct order so a config written with only those set is byte-identical to
// the legacy format. The remaining fields back the runtime-preferences settings
// screen; each is omitempty so an unset preference falls through to the built-in
// default (and, for Color/Notify/Padding, is distinguishable from a zero value via
// a pointer). Startup precedence is env > config.json > built-in default (see
// NewApp).
type Config struct {
	IntervalSeconds int    `json:"intervalSeconds"`
	Repo            string `json:"repo"`
	ClonePath       string `json:"clonePath,omitempty"`
	AutoFix         string `json:"autofix,omitempty"`      // off | confirm | auto
	BegSend         string `json:"begSend,omitempty"`      // direct | draft
	MaxJobs         int    `json:"maxJobs,omitempty"`      // >=1
	Color           *bool  `json:"color,omitempty"`        // explicit color choice
	Notify          *bool  `json:"notify,omitempty"`       // explicit notifications choice
	Padding         *int   `json:"padding,omitempty"`      // outer gutter (>=0; 0 disables)
	FixModel        string `json:"fixModel,omitempty"`     // claude --model for SELF job/beg sessions ("" = claude's default)
	ReviewModel     string `json:"reviewModel,omitempty"`  // claude --model for re-review sessions (unset = DefaultReviewModel)
	JiraApproval    string `json:"jiraApproval,omitempty"` // auto | approve
	AutoQueue       *bool  `json:"autoQueue,omitempty"`    // explicit auto-queue choice
	AutoReview      *bool  `json:"autoReview,omitempty"`   // explicit auto-review choice

	// Workflow settings: no settings-screen row and no env var; set in config.json.
	JiraSite     string        `json:"jiraSite,omitempty"`     // Atlassian site Jira updates go to ("" = Jira updates off)
	BaseBranch   string        `json:"baseBranch,omitempty"`   // integration branch (default DefaultBaseBranch)
	VersionFiles []VersionFile `json:"versionFiles,omitempty"` // where the next release's version is read (none = no Fix Version prediction)
	BegChannel   string        `json:"begChannel,omitempty"`   // beg prompt's pre-filled channel before any target is used ("" = empty)
}

// VersionFile is one place the next release's version is read from: a file on the base
// branch and a regular expression whose first capture group is the version.
type VersionFile struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

// ReadFullConfig loads config.json into a Config (interval defaulted to 600). A
// missing or invalid file yields a defaulted Config so callers always get a usable
// base to merge onto.
func (a *App) ReadFullConfig() Config {
	c := Config{IntervalSeconds: DefaultInterval}
	b, err := os.ReadFile(a.ConfigPath)
	if err != nil {
		return c
	}
	if json.Unmarshal(b, &c) != nil {
		return Config{IntervalSeconds: DefaultInterval}
	}
	if c.IntervalSeconds == 0 {
		c.IntervalSeconds = DefaultInterval
	}
	return c
}

// WriteFullConfig atomically persists the full config (temp file + rename).
func (a *App) WriteFullConfig(c Config) error {
	if c.IntervalSeconds == 0 {
		c.IntervalSeconds = DefaultInterval
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return atomicWrite(a.ConfigPath, b)
}

// ReadConfig returns the pinned interval (default 600), repo, and local clone
// path (all "" / default if unset).
func (a *App) ReadConfig() (interval int, repo, clonePath string) {
	c := a.ReadFullConfig()
	return c.IntervalSeconds, c.Repo, c.ClonePath
}

// WriteConfig persists {intervalSeconds, repo, clonePath}, preserving any extended
// settings-screen fields already in config.json (read-modify-write).
func (a *App) WriteConfig(interval int, repo, clonePath string) error {
	c := a.ReadFullConfig()
	c.IntervalSeconds = interval
	c.Repo = repo
	c.ClonePath = clonePath
	return a.WriteFullConfig(c)
}

// ComputeMergedClosed returns disposition records for stored PR numbers that are
// no longer present in the live prs set. Dropped numbers are processed in
// ascending numeric order for deterministic output. A dropped PR whose lookup
// fails (or that is still OPEN) gets no record; Derive then carries its stored
// state forward so the lookup is retried next tick rather than the PR being
// pruned without a merged/closed notification.
func (a *App) ComputeMergedClosed(prs []PRFact, stored PriorState) []DispRec {
	live := make(map[string]bool, len(prs))
	for _, p := range prs {
		live[strconv.Itoa(p.Number)] = true
	}
	var dropped []int
	for k := range stored {
		if !live[k] {
			if n, err := strconv.Atoi(k); err == nil {
				dropped = append(dropped, n)
			}
		}
	}
	sort.Ints(dropped)
	var out []DispRec
	for _, n := range dropped {
		if d, ok := a.dispositionOf(n); ok {
			out = append(out, d)
		}
	}
	return out
}

func (a *App) dispositionOf(n int) (DispRec, bool) {
	if cmd := os.Getenv("PANOPTICON_DISPOSITION_CMD"); cmd != "" {
		c := exec.Command("bash", "-c", cmd)
		c.Env = append(os.Environ(), "PANOPTICON_PR_NUMBER="+strconv.Itoa(n))
		out, err := c.Output()
		if err != nil {
			return DispRec{}, false
		}
		var d DispRec
		if json.Unmarshal(out, &d) != nil {
			return DispRec{}, false
		}
		return d, true
	}
	out, _, err := a.runGh("pr", "view", strconv.Itoa(n), "--repo", a.Repo,
		"--json", "state,mergedAt,title,url,baseRefName,headRefName,headRefOid")
	if err != nil {
		return DispRec{}, false
	}
	var v struct {
		State    string  `json:"state"`
		MergedAt *string `json:"mergedAt"`
		Title    string  `json:"title"`
		URL      string  `json:"url"`
		Base     string  `json:"baseRefName"`
		Branch   string  `json:"headRefName"`
		Head     string  `json:"headRefOid"`
	}
	if json.Unmarshal(out, &v) != nil {
		return DispRec{}, false
	}
	if v.State == "OPEN" {
		// Still open — it merely fell out of this tick's live set (e.g. search-index
		// lag). Not a disposition: leave it unresolved so Derive keeps its state.
		return DispRec{}, false
	}
	disp := "closed"
	if v.MergedAt != nil || v.State == "MERGED" {
		disp = "merged"
	}
	return DispRec{Number: n, Title: v.Title, URL: v.URL, Disposition: disp, Base: v.Base,
		Branch: v.Branch, Head: v.Head}, true
}
