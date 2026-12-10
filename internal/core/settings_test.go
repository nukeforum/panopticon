package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"panopticon/ticketing"
)

// TestConfigFullRoundTrip: the extended settings schema survives write→read.
func TestConfigFullRoundTrip(t *testing.T) {
	dir := t.TempDir()
	yes := true
	pad := 4
	in := Config{
		IntervalSeconds: 900, Repo: "acme/widgets", ClonePath: "/tmp/c",
		AutoFix: "auto", BegSend: "draft", MaxJobs: 5,
		Color: &yes, Notify: &yes, Padding: &pad,
	}
	if err := newTestApp(dir).WriteFullConfig(in); err != nil {
		t.Fatal(err)
	}
	got := newTestApp(dir).ReadFullConfig()
	if got.IntervalSeconds != 900 || got.Repo != "acme/widgets" || got.ClonePath != "/tmp/c" {
		t.Errorf("base fields lost: %+v", got)
	}
	if got.AutoFix != "auto" || got.BegSend != "draft" || got.MaxJobs != 5 {
		t.Errorf("enum/numeric fields lost: %+v", got)
	}
	if got.Color == nil || !*got.Color || got.Notify == nil || !*got.Notify || got.Padding == nil || *got.Padding != 4 {
		t.Errorf("pointer fields lost: %+v", got)
	}
	// The legacy 3-arg accessor still reads through the extended schema.
	iv, repo, clone := newTestApp(dir).ReadConfig()
	if iv != 900 || repo != "acme/widgets" || clone != "/tmp/c" {
		t.Errorf("legacy ReadConfig mismatch: iv=%d repo=%q clone=%q", iv, repo, clone)
	}
}

// TestWriteConfigPreservesExtendedFields: the legacy WriteConfig (used by `start`)
// must not wipe settings-screen fields already persisted to config.json.
func TestWriteConfigPreservesExtendedFields(t *testing.T) {
	dir := t.TempDir()
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, Repo: "acme/widgets", AutoFix: "auto", MaxJobs: 9})
	// `start` writes only interval/repo/clone.
	if err := newTestApp(dir).WriteConfig(1200, "acme/widgets", "/tmp/clone"); err != nil {
		t.Fatal(err)
	}
	got := newTestApp(dir).ReadFullConfig()
	if got.IntervalSeconds != 1200 || got.ClonePath != "/tmp/clone" {
		t.Errorf("legacy write did not update base fields: %+v", got)
	}
	if got.AutoFix != "auto" || got.MaxJobs != 9 {
		t.Errorf("legacy write clobbered extended settings: %+v", got)
	}
}

// TestNewAppPrecedence: startup precedence is env > config.json > built-in default.
func TestNewAppPrecedence(t *testing.T) {
	// (a) built-in defaults when neither env nor config set anything.
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("PANOPTICON_DIR", t.TempDir())
		for _, k := range []string{"PANOPTICON_AUTOFIX", "PANOPTICON_MAX_JOBS", "PANOPTICON_BEG_SEND", "PANOPTICON_PADDING"} {
			t.Setenv(k, "")
		}
		a := NewApp(false, false)
		if a.AutoFix != "confirm" || a.MaxJobs != 2 || a.BegSend != "direct" || a.Padding != 2 {
			t.Errorf("defaults wrong: autofix=%q max=%d beg=%q pad=%d", a.AutoFix, a.MaxJobs, a.BegSend, a.Padding)
		}
	})

	// (b) config.json wins over defaults when env is unset.
	t.Run("config-over-default", func(t *testing.T) {
		dir := t.TempDir()
		pad := 5
		_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoFix: "auto", MaxJobs: 7, BegSend: "draft", Padding: &pad})
		t.Setenv("PANOPTICON_DIR", dir)
		for _, k := range []string{"PANOPTICON_AUTOFIX", "PANOPTICON_MAX_JOBS", "PANOPTICON_BEG_SEND", "PANOPTICON_PADDING"} {
			t.Setenv(k, "")
		}
		a := NewApp(false, false)
		if a.AutoFix != "auto" || a.MaxJobs != 7 || a.BegSend != "draft" || a.Padding != 5 {
			t.Errorf("config did not win over defaults: autofix=%q max=%d beg=%q pad=%d", a.AutoFix, a.MaxJobs, a.BegSend, a.Padding)
		}
	})

	// (c) env wins over config.json.
	t.Run("env-over-config", func(t *testing.T) {
		dir := t.TempDir()
		pad := 5
		_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, AutoFix: "auto", MaxJobs: 7, BegSend: "draft", Padding: &pad})
		t.Setenv("PANOPTICON_DIR", dir)
		t.Setenv("PANOPTICON_AUTOFIX", "off")
		t.Setenv("PANOPTICON_MAX_JOBS", "3")
		t.Setenv("PANOPTICON_BEG_SEND", "direct")
		t.Setenv("PANOPTICON_PADDING", "1")
		a := NewApp(false, false)
		if a.AutoFix != "off" || a.MaxJobs != 3 || a.BegSend != "direct" || a.Padding != 1 {
			t.Errorf("env did not win over config: autofix=%q max=%d beg=%q pad=%d", a.AutoFix, a.MaxJobs, a.BegSend, a.Padding)
		}
	})

	// (d) color/notify: env > config > default; config shifts the default the env
	// gating falls back to.
	t.Run("color-notify", func(t *testing.T) {
		dir := t.TempDir()
		no := false
		_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, Color: &no, Notify: &no})
		t.Setenv("PANOPTICON_DIR", dir)
		t.Setenv("PANOPTICON_COLOR", "")
		t.Setenv("PANOPTICON_NOTIFY", "")
		// env unset → config (both false) wins even though isTTY=true would default on.
		a := NewApp(true, false)
		if a.Color || a.NotifyEnabled {
			t.Errorf("config false should win when env unset: color=%v notify=%v", a.Color, a.NotifyEnabled)
		}
		// env set → env wins over the config false.
		t.Setenv("PANOPTICON_COLOR", "1")
		t.Setenv("PANOPTICON_NOTIFY", "1")
		a2 := NewApp(false, false)
		if !a2.Color || !a2.NotifyEnabled {
			t.Errorf("env should win over config: color=%v notify=%v", a2.Color, a2.NotifyEnabled)
		}
	})
}

// TestNewAppFixModelPrecedence: the job-session model follows env > config.json >
// "" (claude's default), and the settings field round-trips through config.json.
func TestNewAppFixModelPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	t.Setenv("PANOPTICON_FIX_MODEL", "")
	if a := NewApp(false, false); a.FixModel != "" {
		t.Errorf("default should be empty (claude's default), got %q", a.FixModel)
	}
	_ = newTestApp(dir).WriteFullConfig(Config{IntervalSeconds: 600, FixModel: "sonnet"})
	if got := newTestApp(dir).ReadFullConfig().FixModel; got != "sonnet" {
		t.Errorf("fixModel did not round-trip config.json: %q", got)
	}
	if a := NewApp(false, false); a.FixModel != "sonnet" {
		t.Errorf("config should win over default, got %q", a.FixModel)
	}
	t.Setenv("PANOPTICON_FIX_MODEL", "claude-opus-5-5")
	if a := NewApp(false, false); a.FixModel != "claude-opus-5-5" {
		t.Errorf("env should win over config, got %q", a.FixModel)
	}
}

// TestNewAppWorkflowSettings: baseBranch, begChannel and ticketing come from
// config.json, with neutral defaults (main, no channel, no ticketing configured), and the
// settings screen's read-modify-write keeps them.
func TestNewAppWorkflowSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PANOPTICON_DIR", dir)
	a := NewApp(false, false)
	if a.BaseBranch != DefaultBaseBranch || DefaultBaseBranch != "main" || a.BegChannel != "" ||
		a.Ticketing.Provider != "" || len(a.Ticketing.Exec) != 0 || a.ConfigErr != nil {
		t.Errorf("defaults: base=%q chan=%q ticketing=%+v err=%v", a.BaseBranch, a.BegChannel, a.Ticketing, a.ConfigErr)
	}

	spec := ticketing.Spec{Provider: "exec", Exec: []string{"~/bin/plugin", "--x"},
		Options: map[string]json.RawMessage{"jira": json.RawMessage(`{"site":"acme.atlassian.net"}`)}}
	in := Config{IntervalSeconds: 600, BaseBranch: "develop", BegChannel: "#reviews", Ticketing: &spec}
	if err := newTestApp(dir).WriteFullConfig(in); err != nil {
		t.Fatal(err)
	}
	a = NewApp(false, false)
	if a.BaseBranch != "develop" || a.BegChannel != "#reviews" || a.ConfigErr != nil || !reflect.DeepEqual(a.Ticketing, spec) {
		t.Errorf("from config: base=%q chan=%q ticketing=%+v err=%v", a.BaseBranch, a.BegChannel, a.Ticketing, a.ConfigErr)
	}

	c := newTestApp(dir).ReadFullConfig()
	c.MaxJobs = 3
	_ = newTestApp(dir).WriteFullConfig(c)
	if got := newTestApp(dir).ReadFullConfig(); got.BaseBranch != in.BaseBranch ||
		got.BegChannel != in.BegChannel || got.Ticketing == nil || !reflect.DeepEqual(*got.Ticketing, spec) {
		t.Errorf("workflow settings lost on rewrite: %+v", got)
	}
}

// TestLegacyTicketKeysRefused: a config.json still carrying a key panopticon read before
// ticketing moved to a provider is a startup error that names it, not silently ignored.
func TestLegacyTicketKeysRefused(t *testing.T) {
	for _, key := range legacyConfigKeys {
		dir := t.TempDir()
		t.Setenv("PANOPTICON_DIR", dir)
		_ = os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"intervalSeconds":600,"`+key+`":"x"}`), 0o600)
		a := NewApp(false, false)
		if a.ConfigErr == nil || !strings.Contains(a.ConfigErr.Error(), key) {
			t.Errorf("%s: ConfigErr = %v", key, a.ConfigErr)
		}
	}
}

// sanity: normalizers reject garbage so it falls through to the built-in default.
func TestNormalizers(t *testing.T) {
	if normAutofix("wat") != "" || normAutofix("auto") != "auto" {
		t.Errorf("normAutofix mishandled values")
	}
	if normBegSend("wat") != "" || normBegSend("draft") != "draft" {
		t.Errorf("normBegSend mishandled values")
	}
}
