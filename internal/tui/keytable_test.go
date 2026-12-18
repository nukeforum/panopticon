package tui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

// handlerCtx maps each key handler to the places (keyCtx) whose keys it reads. Every
// function named handle…Key must be listed (TestKeyHandlersAreMapped).
var handlerCtx = map[string]keyCtx{
	"handleKey":            ctxTracker,
	"handleSectionKey":     ctxSections,
	"handleRowKey":         ctxRows,
	"handleSelfRowKey":     ctxSelfRow,
	"handleListRowKey":     ctxRespRow | ctxCommitRow,
	"handleHelpKey":        ctxHelp,
	"handleErrorKey":       ctxError,
	"handleSettingsKey":    ctxSettings,
	"handleClonePromptKey": ctxClone,
	"handleBegReviewKey":   ctxBegReview,
	"handleBegPromptKey":   ctxBegPrompt,
	"handleTicketsKey":     ctxTickets,
	"handleMuxKey":         ctxJobsList | ctxJobsTerm,
	"handleMuxListKey":     ctxJobsList,
	"handleATCKey":         ctxATC | ctxATCFilter,
	// Every tab's handler hands it the key; while an ATC filter is typed only the keys
	// that type nothing (tab, shift+tab) reach it.
	"tabSwitchKey": ctxTabs | ctxATCFilter,
}

// inertKeys are keys a handler names only to do nothing with them: no binding is owed.
var inertKeys = map[string][]string{
	"handleSectionKey": {"left", "esc"}, // explicit no-op at section level (q quits)
}

// handlerKeys reads the package's source and returns, per key handler, the keys its code
// compares against: case "x" labels, key == "x" tests, msg.Code == 'x' / uv.KeyUp tests,
// and ctrl+x for a Code test joined with ModCtrl.
func handlerKeys(t *testing.T) (map[string]map[string]bool, []string) {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]bool{}
	var handlers []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			name := fn.Name.Name
			if strings.HasPrefix(name, "handle") && strings.HasSuffix(name, "Key") {
				handlers = append(handlers, name)
			}
			if _, ok := handlerCtx[name]; !ok {
				continue
			}
			keys := map[string]bool{}
			out[name] = keys
			consumed := map[ast.Node]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CaseClause:
					for _, e := range n.List {
						if s, ok := stringLit(e); ok {
							keys[s] = true
						}
					}
				case *ast.BinaryExpr:
					if n.Op == token.LAND && mentions(n.X, "ModCtrl") {
						if c, lit, ok := codeTest(n.Y); ok {
							keys["ctrl+"+c] = true
							consumed[lit] = true
						}
						return true
					}
					if n.Op != token.EQL {
						return true
					}
					for _, side := range []ast.Expr{n.X, n.Y} {
						if consumed[side] {
							continue
						}
						if s, ok := stringLit(side); ok {
							keys[s] = true
						}
					}
					if c, lit, ok := codeTest(n); ok && !consumed[lit] {
						keys[c] = true
					}
				}
				return true
			})
		}
	}
	return out, handlers
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil && s != ""
}

// codeTest reads `msg.Code == 'x'` (→ "x") or `msg.Code == uv.KeyUp` (→ "up").
func codeTest(e ast.Expr) (string, ast.Node, bool) {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.EQL {
		return "", nil, false
	}
	sel, ok := b.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Code" {
		return "", nil, false
	}
	switch y := b.Y.(type) {
	case *ast.BasicLit:
		if y.Kind == token.CHAR {
			r, _, _, err := strconv.UnquoteChar(strings.Trim(y.Value, "'"), '\'')
			if err == nil {
				return string(r), y, true
			}
		}
	case *ast.SelectorExpr:
		if strings.HasPrefix(y.Sel.Name, "Key") {
			return strings.ToLower(strings.TrimPrefix(y.Sel.Name, "Key")), y, true
		}
	}
	return "", nil, false
}

func mentions(e ast.Expr, ident string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == ident {
			found = true
		}
		return !found
	})
	return found
}

// TestKeyHandlersAreMapped: every key handler in the package is in handlerCtx, so the
// coverage test below reads it; and the reader finds keys in each.
func TestKeyHandlersAreMapped(t *testing.T) {
	keys, handlers := handlerKeys(t)
	for _, h := range handlers {
		if _, ok := handlerCtx[h]; !ok {
			t.Errorf("%s handles keys but is not in handlerCtx: add it with the places it serves", h)
		}
	}
	for h := range handlerCtx {
		if len(keys[h]) == 0 {
			t.Errorf("no keys read from %s: renamed, or the source reader is broken", h)
		}
	}
}

// TestKeyTableCoversHandlers: every key a handler's code reads has a binding for one of
// the places that handler serves, so the help overlay and the tip line know it.
func TestKeyTableCoversHandlers(t *testing.T) {
	keys, _ := handlerKeys(t)
	for h, ks := range keys {
		inert := map[string]bool{}
		for _, k := range inertKeys[h] {
			inert[k] = true
		}
		for k := range ks {
			if inert[k] {
				continue
			}
			if !tableHas(k, handlerCtx[h]) {
				t.Errorf("%s reads %q, but no binding has it for those places: add it to bindings", h, k)
			}
		}
	}
}

func tableHas(key string, ctx keyCtx) bool {
	for _, b := range bindings {
		if b.ctx&ctx == 0 {
			continue
		}
		for _, k := range b.keys {
			if k == key {
				return true
			}
		}
	}
	return false
}

// TestKeyTableHasNoStaleKeys: every key of every binding is read by a handler serving
// each place the binding claims, so the table can't promise a key that does nothing.
func TestKeyTableHasNoStaleKeys(t *testing.T) {
	keys, _ := handlerKeys(t)
	for _, b := range bindings {
		for bit := keyCtx(1); bit <= ctxTickets; bit <<= 1 {
			if b.ctx&bit == 0 {
				continue
			}
			for _, k := range b.keys {
				read := false
				for h, ks := range keys {
					if handlerCtx[h]&bit != 0 && ks[k] {
						read = true
					}
				}
				if !read {
					t.Errorf("binding %q claims %q at place %b, but no handler there reads it", b.label, k, bit)
				}
			}
		}
	}
}

// TestKeyTableWellFormed: each binding has a label, help text, a place and a help
// section; its keys are ones a key press can produce.
func TestKeyTableWellFormed(t *testing.T) {
	groups := map[helpGroup]bool{}
	for _, s := range helpSections {
		groups[s.group] = true
	}
	for _, b := range bindings {
		if b.label == "" || b.help == "" || b.ctx == 0 || !groups[b.group] {
			t.Errorf("binding %+v needs a label, help, a place and a known help group", b)
		}
		for _, k := range b.keys {
			if _, ok := pressFor(k); !ok && k != "pgdn" {
				t.Errorf("binding %q: %q is not a key press", b.label, k)
			}
		}
	}
}

// pressFor builds the key press whose String() is k. "pgdn" is an alias some handlers
// accept that no press produces.
func pressFor(k string) (tea.KeyPressMsg, bool) {
	named := map[string]rune{
		"up": uv.KeyUp, "down": uv.KeyDown, "left": uv.KeyLeft, "right": uv.KeyRight,
		"enter": uv.KeyEnter, "esc": uv.KeyEscape, "tab": uv.KeyTab, "backspace": uv.KeyBackspace,
		"pgup": uv.KeyPgUp, "pgdown": uv.KeyPgDown, "home": uv.KeyHome, "end": uv.KeyEnd,
	}
	var msg tea.KeyPressMsg
	switch {
	case k == "space":
		msg = tea.KeyPressMsg{Code: uv.KeySpace, Text: " "}
	case k == "shift+tab":
		msg = tea.KeyPressMsg{Code: uv.KeyTab, Mod: uv.ModShift}
	case strings.HasPrefix(k, "ctrl+") && utf8.RuneCountInString(k) == 6:
		r, _ := utf8.DecodeRuneInString(k[5:])
		msg = tea.KeyPressMsg{Code: r, Mod: uv.ModCtrl}
	case named[k] != 0:
		msg = tea.KeyPressMsg{Code: named[k]}
	case utf8.RuneCountInString(k) == 1:
		r, _ := utf8.DecodeRuneInString(k)
		msg = tea.KeyPressMsg{Code: r, Text: k}
	default:
		return msg, false
	}
	return msg, msg.String() == k
}
