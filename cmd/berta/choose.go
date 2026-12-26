package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// choose asks for one of options; the first is the default.
// In a terminal, Tab and the arrow keys switch and Enter picks. Piped input is read as a typed answer.
func choose(in *bufio.Reader, q string, options ...string) string {
	saved, err := stty("-g") // fails when stdin is not a terminal
	if err == nil {
		_, err = stty("-icanon", "-echo", "-isig", "min", "1", "time", "0")
	}
	if err != nil {
		for {
			a := prompt(in, q+" ("+strings.Join(options, ", ")+")", options[0])
			if slices.Contains(options, a) {
				return a
			}
			fmt.Printf("%q is not an option\n", a)
		}
	}
	defer stty(saved)
	i := 0
	for {
		fmt.Printf("\r\x1b[K%s ", q)
		for n, o := range options {
			if n == i {
				fmt.Printf(" \x1b[7m[%s]\x1b[0m", o)
			} else {
				fmt.Printf("  %s ", o)
			}
		}
		fmt.Print("  (Tab, Enter)")
		step, done := readKey(in)
		if done {
			fmt.Printf("\r\x1b[K%s %s\n", q, options[i])
			return options[i]
		}
		if step == cancel {
			stty(saved)
			fmt.Println()
			os.Exit(130)
		}
		i = (i + step + len(options)) % len(options)
	}
}

const cancel = -100

// readKey returns how far to move the selection, or done on Enter.
func readKey(in *bufio.Reader) (step int, done bool) {
	b, err := in.ReadByte()
	if err != nil {
		return cancel, false
	}
	switch b {
	case '\r', '\n':
		return 0, true
	case 3, 4: // Ctrl-C, Ctrl-D: signals are off while choosing, so the terminal is always restored
		return cancel, false
	case '\t':
		return 1, false
	case 0x1b:
		if b, _ = in.ReadByte(); b != '[' && b != 'O' {
			return 0, false
		}
		switch b, _ = in.ReadByte(); b {
		case 'B', 'C': // down, right
			return 1, false
		case 'A', 'D', 'Z': // up, left, Shift-Tab
			return -1, false
		}
	}
	return 0, false
}
