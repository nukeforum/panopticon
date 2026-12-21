// Package agentbus is the stall-ticket store (core.StallTicketStore) for agentbus, the
// local agent message bus, reached only through its command line. It keeps the tickets
// agentbus's own prstall used to keep, as the same service ("prstall"), so the tickets
// it already filed carry over and the agents that work them see no difference.
//
// It needs agentbus's service commands, which act as a local service rather than a
// session identity:
//
//	agentbus --json service tickets <service> --component C      the service's tickets (JSON array)
//	agentbus --json service file <service> --kind K --component C [--label L]... -
//	                                                              file; the body is stdin; prints the ticket
//	agentbus service label <service> <id> [L...]                 replace the labels (none clears them)
//	agentbus service comment <service> <id> -                    the text is stdin
//	agentbus service close <service> <id> -                      resolve; the resolution is stdin
//	agentbus service announce <#channel> -                       post from "bus"; the text is stdin
//
// They map one to one onto agentbus's bus.Service* and bus.Announce calls. A full ticket
// store is exit status 4, or "backlog is full" on stderr. Every call that fails returns
// its stderr, and the upkeep reads before it writes, so an agentbus without these
// commands changes nothing.
package agentbus

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"panopticon/internal/core"
)

// Service is the agentbus service name the tickets are filed and kept under: prstall's,
// so its open tickets are adopted rather than duplicated.
const Service = "prstall"

// ExitFull is the agentbus exit status for a full ticket store.
const ExitFull = 4

// Runner runs the agentbus CLI with args, feeding it stdin, and returns its stdout,
// stderr and exit status (0 on success; -1 when it could not be started, with err set).
// Tests replace it; the real one is Exec.
type Runner func(stdin string, args ...string) (stdout []byte, stderr string, code int, err error)

// Exec returns the Runner that runs the agentbus binary at bin.
func Exec(bin string) Runner {
	return func(stdin string, args ...string) ([]byte, string, int, error) {
		c := exec.Command(bin, args...)
		c.Stdin = strings.NewReader(stdin)
		var so, se bytes.Buffer
		c.Stdout, c.Stderr = &so, &se
		err := c.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return so.Bytes(), se.String(), 0, nil
		case errors.As(err, &exit):
			return so.Bytes(), se.String(), exit.ExitCode(), nil
		default:
			return nil, "", -1, err
		}
	}
}

// Bin is the agentbus binary: PANOPTICON_AGENTBUS, else "agentbus" on PATH.
func Bin() string {
	if v := os.Getenv("PANOPTICON_AGENTBUS"); v != "" {
		return v
	}
	return "agentbus"
}

// Store is a core.StallTicketStore over the agentbus CLI.
type Store struct {
	Run Runner
}

// New returns the store that runs the agentbus binary at bin.
func New(bin string) *Store { return &Store{Run: Exec(bin)} }

var _ core.StallTicketStore = (*Store)(nil)

func (s *Store) Service() string { return Service }

// call runs one agentbus command and fails on a non-zero exit, with its stderr.
func (s *Store) call(stdin string, args ...string) ([]byte, error) {
	out, se, code, err := s.Run(stdin, args...)
	what := strings.Join(args[:min(4, len(args))], " ")
	if err != nil {
		return nil, fmt.Errorf("agentbus %s: %v", what, err)
	}
	if code != 0 {
		msg := strings.TrimSpace(se)
		if code == ExitFull || strings.Contains(msg, "backlog is full") {
			return nil, fmt.Errorf("%w: %s", core.ErrStallStoreFull, msg)
		}
		return nil, fmt.Errorf("agentbus %s: exit %d: %s", what, code, msg)
	}
	return out, nil
}

// ticket is the part of agentbus's ticket JSON the upkeep reads.
type ticket struct {
	ID         int64      `json:"id"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	Status     string     `json:"status"`
	Closed     *time.Time `json:"closed"`
	ClosedBy   string     `json:"closed_by"`
	Resolution string     `json:"resolution"`
	Labels     []string   `json:"labels"`
	Assignee   string     `json:"assignee"`
	History    []struct {
		By   string `json:"by"`
		Note string `json:"note"`
	} `json:"history"`
}

// closedStatuses are agentbus's closed ticket statuses.
var closedStatuses = map[string]bool{"resolved": true, "wontfix": true, "duplicate": true}

func (s *Store) Tickets() ([]core.StallTicket, error) {
	out, err := s.call("", "--json", "service", "tickets", Service, "--component", core.StallComponent)
	if err != nil {
		return nil, err
	}
	var ts []ticket
	if err := json.Unmarshal(out, &ts); err != nil {
		return nil, fmt.Errorf("agentbus service tickets: bad JSON: %v", err)
	}
	res := make([]core.StallTicket, 0, len(ts))
	for _, t := range ts {
		c := core.StallTicket{ID: t.ID, Title: t.Title, Body: t.Body, Open: !closedStatuses[t.Status], ClosedBy: t.ClosedBy,
			Resolution: t.Resolution, Labels: t.Labels, Assignee: t.Assignee}
		if t.Closed != nil {
			c.Closed = *t.Closed
		}
		for _, e := range t.History {
			c.History = append(c.History, core.StallTicketEvent{By: e.By, Note: e.Note})
		}
		res = append(res, c)
	}
	return res, nil
}

func (s *Store) File(n core.NewStallTicket) (int64, error) {
	args := []string{"--json", "service", "file", Service, "--kind", n.Kind, "--component", n.Component}
	for _, l := range n.Labels {
		args = append(args, "--label", l)
	}
	out, err := s.call(n.Body, append(args, "-")...)
	if err != nil {
		return 0, err
	}
	var t ticket
	if err := json.Unmarshal(out, &t); err != nil || t.ID == 0 {
		return 0, fmt.Errorf("agentbus service file: no ticket id in %q", strings.TrimSpace(string(out)))
	}
	return t.ID, nil
}

func (s *Store) Label(id int64, labels []string) error {
	_, err := s.call("", append([]string{"service", "label", Service, strconv.FormatInt(id, 10)}, labels...)...)
	return err
}

func (s *Store) Comment(id int64, text string) error {
	_, err := s.call(text, "service", "comment", Service, strconv.FormatInt(id, 10), "-")
	return err
}

func (s *Store) Close(id int64, resolution string) error {
	_, err := s.call(resolution, "service", "close", Service, strconv.FormatInt(id, 10), "-")
	return err
}

func (s *Store) Announce(channel, text string) error {
	_, err := s.call(text, "service", "announce", channel, "-")
	return err
}
