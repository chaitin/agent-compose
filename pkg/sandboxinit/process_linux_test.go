//go:build linux

package sandboxinit

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestProcessFinishDrainsAndClosesPTY(t *testing.T) {
	master, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	t.Cleanup(func() { _ = terminal.Close() })
	if _, err := terminal.WriteString("final output"); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}

	p := &process{
		master: master, stdin: master, tty: true,
		frames: make(chan Frame, 8), discard: make(chan struct{}),
		stopOut: make(chan struct{}), done: make(chan struct{}),
	}
	p.output.Add(1)
	p.finish(0, nil)
	go p.copyPTY(master, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-p.done:
	case <-ctx.Done():
		t.Fatal("process did not finish after the PTY drained")
	}
	var output string
	for len(p.frames) > 0 {
		frame := <-p.frames
		switch frame.Type {
		case FrameStdout:
			output += string(frame.Data)
		case FrameExit:
			if output != "final output" || frame.Code != 0 {
				t.Fatalf("exit frame code=%d after output %q, want 0 after final output", frame.Code, output)
			}
			if _, err := master.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("PTY master not closed at exit: %v", err)
			}
			return
		}
	}
	t.Fatal("no exit frame")
}
