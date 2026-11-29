package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestIncompleteUTF8Suffix(t *testing.T) {
	cases := []struct {
		name string
		data string
		want int
	}{
		{"empty", "", 0},
		{"ascii", "plain", 0},
		{"complete two-byte", "caf\xc3\xa9", 0},
		{"complete three-byte", "\xe2\x94\x80", 0},
		{"complete four-byte", "\xf0\x9f\x98\x80", 0},
		{"two-byte lead alone", "x\xc3", 1},
		{"three-byte lead alone", "x\xe2", 1},
		{"three-byte, one byte short", "x\xe2\x94", 2},
		{"four-byte lead alone", "x\xf0", 1},
		{"four-byte, two bytes short", "x\xf0\x9f", 2},
		{"four-byte, one byte short", "x\xf0\x9f\x98", 3},
		{"only the last character counts", "\xe2\x94\x80\xe2\x94", 2},
		// Bytes that can never be finished are not worth waiting on.
		{"stray continuation bytes", "x\x80\x80\x80", 0},
		{"byte that starts nothing", "x\xff", 0},
	}
	for _, c := range cases {
		if got := incompleteUTF8Suffix([]byte(c.data)); got != c.want {
			t.Errorf("%s: incompleteUTF8Suffix(%q) = %d, want %d", c.name, c.data, got, c.want)
		}
	}
}

// A PTY read ends wherever the kernel's buffer did, which for a program that
// writes a screenful of box-drawing at once is regularly the middle of a
// character. Each read used to become one %output line, so the character
// arrived as two halves on two lines -- and a client that decodes a line at a
// time (dispatcher: its transport is text before the protocol is parsed)
// shows U+FFFD where it was, until the program next repaints that row.
func TestOutputNeverSplitsACharacter(t *testing.T) {
	_, sock := startTestServer(t)
	it := dialControl(t, sock, "new")
	defer it.close()
	it.attach()

	// Eleven bytes a repeat, mixing two-, three- and four-byte characters:
	// eleven shares no factor with any PTY read size in use (4095 on Linux,
	// 1024 on macOS), so read boundaries walk through every offset in it.
	const unit = "é─😀xy"
	const repeats = 6000
	dir := t.TempDir()
	script := filepath.Join(dir, "gen.sh")
	body := fmt.Sprintf("yes '%s' | head -n %d | tr -d '\\n'\necho\necho SPLIT-DONE\n", unit, repeats)
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	it.send(`send -t %0 -l "sh ` + script + `" ; send -t %0 0xd`)
	it.readBlock()
	it.readBlock()

	var all []byte
	lines := 0
	deadline := time.Now().Add(30 * time.Second)
	for !bytes.Contains(all, []byte("SPLIT-DONE")) {
		if time.Now().After(deadline) {
			t.Fatalf("never saw the end of the output; got %d bytes", len(all))
		}
		l, err := it.readLineTimeout(time.Second)
		if err != nil || !strings.HasPrefix(l, "%output %0 ") {
			continue
		}
		payload := it.decodeOutput(strings.TrimPrefix(l, "%output %0 "))
		lines++
		if !utf8.Valid(payload) {
			head, tail := payload, payload
			if len(head) > 8 {
				head = head[:8]
			}
			if len(tail) > 8 {
				tail = tail[len(tail)-8:]
			}
			t.Fatalf("%%output line %d is not whole characters: starts %q, ends %q", lines, head, tail)
		}
		all = append(all, payload...)
	}

	if got := strings.Count(string(all), unit); got != repeats {
		t.Errorf("saw %d repeats of %q in the output, want %d", got, unit, repeats)
	}
	if lines < 2 {
		t.Errorf("output arrived on %d %%output line(s); the test needs it split to mean anything", lines)
	}
}
