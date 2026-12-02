package core

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestRexMuxAgainstRealRex drives a real Rex server end to end: session, launch, push,
// liveness, exit event, close. The fake-rex unit tests can only check argv against what
// we believe rex accepts; this catches the cases where that belief is wrong (a flag after
// "--" once made every push fail). It creates and kills its own throwaway session.
//
// Opt-in: PANOPTICON_REX_INTEGRATION=1 go test ./internal/core -run AgainstRealRex
func TestRexMuxAgainstRealRex(t *testing.T) {
	if os.Getenv("PANOPTICON_REX_INTEGRATION") != "1" {
		t.Skip("set PANOPTICON_REX_INTEGRATION=1 to run against a real Rex server")
	}
	bin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("no rex on PATH")
	}
	r := &RexMux{Bin: bin}
	label := "panopticon-it-" + NewSessionID()[:8]
	if _, err := r.EnsureSession(label); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command(bin, "kill", r.Session).Run() })

	exits := make(chan RexExit, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = r.WatchExits(ctx, func(x RexExit) { exits <- x }) }()
	time.Sleep(300 * time.Millisecond) // let the event stream attach

	// A pane that echoes the first line it reads, then exits with code 4.
	c := exec.Command("sh", "-c", `read -r l; echo "got: $l"; sleep 0.5; exit 4`)
	c.Env = append(os.Environ(), "PANOPTICON_IT=1")
	id, err := r.Launch("it-job", c)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Alive(id); err != nil || !ok {
		t.Fatalf("launched block not listed: ok=%v err=%v", ok, err)
	}
	time.Sleep(300 * time.Millisecond)

	if err := r.Push(id, "hello\nfrom push"); err != nil {
		t.Fatalf("push: %v", err)
	}
	var screen string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out, _ := exec.Command(bin, "capture", "-s", r.Session, "-b", id, "--trim").Output()
		if screen = string(out); strings.Contains(screen, "got: hello from push") {
			break
		}
	}
	if !strings.Contains(screen, "got: hello from push") {
		t.Fatalf("pushed line never reached the program; screen:\n%s", screen)
	}

	select {
	case x := <-exits:
		if x.BlockID != id || x.ExitCode != 4 {
			t.Errorf("exit = %+v, want %s code 4", x, id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no child_exited event")
	}

	id2, err := r.Launch("it-close", exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(id2); err != nil {
		t.Fatalf("close: %v", err)
	}
	if ok, err := r.Alive(id2); err != nil || ok {
		t.Errorf("closed block still listed: ok=%v err=%v", ok, err)
	}
}
