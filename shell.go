package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"os"
	"strconv"

	"golang.org/x/term"
	jinn "usejinn.com/go"
)

// shell opens an end-to-end encrypted login shell in a run or running machine
// as jinn (or --user) through Jinn's blind relay. It exits with the shell's status.
func shell(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("shell", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	var target string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		target = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	if target == "" && fs.NArg() == 1 {
		target = fs.Arg(0)
	} else if target != "" && fs.NArg() > 0 {
		target = ""
	}
	if target == "" {
		return usageError("usage: jinn shell [--user USER] run_…|MACHINE")
	}
	if asJSON {
		return usageError("jinn shell is interactive; use jinn exec for JSON")
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return usageError("jinn shell needs a terminal; use jinn exec for scripts")
	}
	c, err := client()
	if err != nil {
		return err
	}
	priv, pub, err := jinn.NewE2EKeyPair()
	if err != nil {
		return err
	}
	rows, cols := termSize()
	var ticket jinn.TerminalTicket
	req := jinn.TerminalRequest{User: *user, ClientPublicKey: pub, Rows: rows, Cols: cols}
	if jinnRun(target) {
		ticket, err = c.OpenTerminalWith(ctx, target, req)
	} else {
		ticket, err = c.OpenMachineTerminalWith(ctx, target, req)
	}
	if err != nil {
		return err
	}
	pipe, err := jinn.DialE2E(ctx, ticket.RelayURL, "terminal", ticket.Run, ticket.Ticket, ticket.HostPublicKey, priv)
	if err != nil {
		return err
	}
	defer pipe.Close()

	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, old)

	// Each change of size goes to the shell as an encrypted resize frame.
	resized := make(chan struct{}, 1)
	stopResize := notifyResize(resized)
	defer stopResize()
	go func() {
		for range resized {
			r, c := termSize()
			if r == rows && c == cols {
				continue
			}
			rows, cols = r, c
			_ = pipe.Send(jinn.FrameResize, jinn.EncodeResizePayload(rows, cols))
		}
	}()
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 && pipe.Send(jinn.FrameInput, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		kind, data, err := pipe.Recv()
		if err != nil {
			return errors.New("the terminal closed before its shell exited")
		}
		switch kind {
		case jinn.FrameOutput:
			_, _ = os.Stdout.Write(data)
		case jinn.FrameExit:
			if len(data) >= 4 {
				if code := int32(binary.BigEndian.Uint32(data)); code != 0 {
					term.Restore(fd, old)
					return exitStatus(code)
				}
			}
			return nil
		}
	}
}

func jinnRun(s string) bool { return len(s) == 28 && s[:4] == "run_" }

// termSize is the terminal's size, as the run's shell gets it: stdin's, else
// stdout's, else $LINES and $COLUMNS, else 24 by 80. A terminal takes at most
// 1,000 a side.
func termSize() (rows, cols int) {
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		if c, r, err := term.GetSize(int(f.Fd())); err == nil && r > 0 && c > 0 {
			return min(r, 1000), min(c, 1000)
		}
	}
	r, _ := strconv.Atoi(os.Getenv("LINES"))
	c, _ := strconv.Atoi(os.Getenv("COLUMNS"))
	if r > 0 && c > 0 {
		return min(r, 1000), min(c, 1000)
	}
	return 24, 80
}
