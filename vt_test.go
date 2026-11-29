package main

import (
	"strings"
	"testing"
)

func feedVT(t *testing.T, w, h int, input string) *VT {
	t.Helper()
	v := NewVT(w, h, 100)
	v.Feed([]byte(input))
	return v
}

func capturePlain(v *VT) string {
	p := &Pane{vt: v}
	return p.capture(captureOpts{})
}

func TestVTPlainText(t *testing.T) {
	v := feedVT(t, 20, 5, "hello\r\nworld")
	if got := capturePlain(v); got != "hello\nworld" {
		t.Errorf("capture = %q", got)
	}
	if v.cx != 5 || v.cy != 1 {
		t.Errorf("cursor = %d,%d", v.cx, v.cy)
	}
}

func TestVTWrap(t *testing.T) {
	v := feedVT(t, 10, 5, "abcdefghijKLM")
	if got := capturePlain(v); got != "abcdefghij\nKLM" {
		t.Errorf("capture = %q", got)
	}
	// -J joins the soft-wrapped line back together.
	p := &Pane{vt: v}
	if got := p.capture(captureOpts{join: true}); got != "abcdefghijKLM" {
		t.Errorf("joined capture = %q", got)
	}
}

func TestVTScrollbackAndRange(t *testing.T) {
	v := NewVT(10, 3, 100)
	v.Feed([]byte("1\r\n2\r\n3\r\n4\r\n5"))
	// Screen now shows 3,4,5; history has 1,2.
	if got := capturePlain(v); got != "3\n4\n5" {
		t.Errorf("visible = %q", got)
	}
	p := &Pane{vt: v}
	got := p.capture(captureOpts{haveStart: true, start: -2})
	if got != "1\n2\n3\n4\n5" {
		t.Errorf("with history = %q", got)
	}
	// -S clamps below the available history.
	got = p.capture(captureOpts{haveStart: true, start: -10000000})
	if got != "1\n2\n3\n4\n5" {
		t.Errorf("clamped = %q", got)
	}
}

func TestVTCarriageReturnOverwrite(t *testing.T) {
	v := feedVT(t, 20, 5, "aaaa\rbb")
	if got := capturePlain(v); got != "bbaa" {
		t.Errorf("capture = %q", got)
	}
}

func TestVTEraseAndCursorMoves(t *testing.T) {
	// Write two lines, move home, erase to end of line.
	v := feedVT(t, 20, 5, "hello world\x1b[1;6H\x1b[K")
	if got := capturePlain(v); got != "hello" {
		t.Errorf("capture = %q", got)
	}
	// ED 2: clear screen.
	v = feedVT(t, 20, 5, "junk\x1b[2Jclean\r\n")
	if got := capturePlain(v); !strings.Contains(got, "clean") || strings.Contains(got, "junk") {
		t.Errorf("capture = %q", got)
	}
}

func TestVTSGRCapture(t *testing.T) {
	v := feedVT(t, 40, 5, "\x1b[1;32mgreen\x1b[0m plain")
	p := &Pane{vt: v}
	got := p.capture(captureOpts{escapes: true})
	if !strings.Contains(got, "green") || !strings.Contains(got, "plain") {
		t.Fatalf("capture = %q", got)
	}
	if !strings.Contains(got, "\x1b[0;1;32m") {
		t.Errorf("missing bold-green SGR: %q", got)
	}
	if !strings.HasSuffix(got, "plain") {
		t.Errorf("attrs should reset before plain text: %q", got)
	}
	// 256-color and truecolor round-trip.
	v = feedVT(t, 40, 5, "\x1b[38;5;196mred\x1b[48;2;1;2;3mbg")
	got = (&Pane{vt: v}).capture(captureOpts{escapes: true})
	if !strings.Contains(got, "38;5;196") || !strings.Contains(got, "48;2;1;2;3") {
		t.Errorf("extended colors: %q", got)
	}
}

func TestVTAltScreen(t *testing.T) {
	v := feedVT(t, 20, 5, "primary\x1b[?1049halternate")
	if !v.onAlt {
		t.Fatal("should be on alt screen")
	}
	if got := capturePlain(v); got != "alternate" {
		t.Errorf("visible = %q", got)
	}
	p := &Pane{vt: v}
	if got := p.capture(captureOpts{alt: true}); got != "primary" {
		t.Errorf("saved screen = %q", got)
	}
	v.Feed([]byte("\x1b[?1049l"))
	if v.onAlt {
		t.Fatal("should be back on primary")
	}
	if got := capturePlain(v); got != "primary" {
		t.Errorf("restored = %q", got)
	}
}

func TestVTWideChars(t *testing.T) {
	v := feedVT(t, 10, 3, "中文abc")
	if got := capturePlain(v); got != "中文abc" {
		t.Errorf("capture = %q", got)
	}
	if v.cx != 7 { // 2+2+3
		t.Errorf("cx = %d", v.cx)
	}
}

func TestVTUTF8SplitAcrossFeeds(t *testing.T) {
	v := NewVT(10, 3, 10)
	b := []byte("é") // 0xc3 0xa9
	v.Feed(b[:1])
	v.Feed(b[1:])
	if got := capturePlain(v); got != "é" {
		t.Errorf("capture = %q", got)
	}
}

func TestVTScrollRegion(t *testing.T) {
	// Set region lines 1-2 (of 4), fill, and verify line 3 stays put.
	v := feedVT(t, 10, 4, "top\r\nA\r\nB\x1b[1;2r\x1b[2;1HX\r\nY\r\nZ")
	got := capturePlain(v)
	if !strings.Contains(got, "B") {
		t.Errorf("line outside region was scrolled: %q", got)
	}
}

func TestVTResize(t *testing.T) {
	v := feedVT(t, 20, 5, "one\r\ntwo\r\nthree")
	v.Resize(30, 3)
	if v.height != 3 || v.width != 30 || len(v.screen) != 3 {
		t.Fatalf("resize failed: %dx%d", v.width, v.height)
	}
	p := &Pane{vt: v}
	got := p.capture(captureOpts{haveStart: true, start: -10})
	if !strings.Contains(got, "one") || !strings.Contains(got, "three") {
		t.Errorf("content lost on resize: %q", got)
	}
}

func TestVTTitle(t *testing.T) {
	v := feedVT(t, 20, 5, "\x1b]2;my title\x07text")
	if v.title != "my title" {
		t.Errorf("title = %q", v.title)
	}
	// screen-style ESC k ... ESC \ title, as emitted by zsh setups.
	v = feedVT(t, 20, 5, "\x1bkzsh-title\x1b\\more")
	if v.title != "zsh-title" {
		t.Errorf("title = %q", v.title)
	}
	if got := capturePlain(v); got != "textmore" && got != "more" {
		// only "more" printed after the title in this feed
		if got != "more" {
			t.Errorf("capture = %q", got)
		}
	}
}

func TestVTIgnoresUnknownSequences(t *testing.T) {
	// OSC with ST, DCS, unknown CSI, mouse modes: parsed and dropped.
	v := feedVT(t, 20, 5, "\x1b]0;t\x1b\\\x1bP+q544e\x1b\\\x1b[>4;2m\x1b[?1000hok")
	if got := capturePlain(v); got != "ok" {
		t.Errorf("capture = %q", got)
	}
}

// Autowrap off (CSI ? 7 l) is how a full-screen program makes sure a line it
// overruns stays one line. Every expectation here is what tmux 3.6a does with
// the same bytes.
func TestVTAutowrapOff(t *testing.T) {
	cases := []struct {
		name, input, want string
		cx, cy            int
	}{
		{
			"text past the margin replaces the last column",
			"\x1b[?7labcdefghijKLM\r\nnext",
			"abcdefghiM\nnext", 4, 1,
		},
		{
			"a full line leaves the cursor on it",
			"\x1b[?7labcdefghij\x1b[5GQ",
			"abcdQfghij", 5, 0,
		},
		{
			"a wide character with no room is dropped",
			"\x1b[?7labcdefghi\uff21Z",
			"abcdefghiZ", 9, 0,
		},
		{
			"turning it back on wraps again",
			"\x1b[?7labcdefghijK\x1b[?7h\r\nabcdefghijKLM",
			"abcdefghiK\nabcdefghij\nKLM", 3, 2,
		},
		{
			"a wrap pending from before survives, and text meanwhile is dropped",
			"abcdefghij\x1b[?7lXY\x1b[?7hZW",
			"abcdefghij\nZW", 2, 1,
		},
	}
	for _, c := range cases {
		v := feedVT(t, 10, 5, c.input)
		if got := capturePlain(v); got != c.want {
			t.Errorf("%s: capture = %q, want %q", c.name, got, c.want)
		}
		if v.cx != c.cx || v.cy != c.cy {
			t.Errorf("%s: cursor = %d,%d, want %d,%d", c.name, v.cx, v.cy, c.cx, c.cy)
		}
	}
}

func TestVTAutowrapResetByRIS(t *testing.T) {
	v := feedVT(t, 10, 5, "\x1b[?7l\x1bcabcdefghijKLM")
	if got := capturePlain(v); got != "abcdefghij\nKLM" {
		t.Errorf("capture after reset = %q", got)
	}
}

func TestVTCursorAppMode(t *testing.T) {
	v := feedVT(t, 20, 5, "\x1b[?1h")
	if !v.cursorApp {
		t.Error("DECCKM not tracked")
	}
	v.Feed([]byte("\x1b[?1l"))
	if v.cursorApp {
		t.Error("DECCKM not cleared")
	}
}

func TestVTDefaultTrimsTrailingBlanks(t *testing.T) {
	v := feedVT(t, 10, 5, "x   ")
	if got := capturePlain(v); got != "x" {
		t.Errorf("capture = %q", got)
	}
}

// A pane's program identifies its terminal by writing a query and waiting for
// the answer to be typed back. Unanswered, capable programs downgrade
// themselves: Claude Code stops emitting italics and underlines everything
// instead, which is what these queries going unanswered actually looked like.
func TestVTAnswersTerminalQueries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{"DA1", "\x1b[c", "\x1b[?1;2c"},
		{"DA2", "\x1b[>c", "\x1b[>84;0;0c"},
		{"XTVERSION", "\x1b[>q", "\x1bP>|smux dev\x1b\\"},
		{"OSC 11 background", "\x1b]11;?\x1b\\", "\x1b]11;rgb:0000/0000/0000\x1b\\"},
		{"OSC 11 background, BEL", "\x1b]11;?\x07", "\x1b]11;rgb:0000/0000/0000\x07"},
		{"OSC 10 foreground", "\x1b]10;?\x1b\\", "\x1b]10;rgb:ffff/ffff/ffff\x1b\\"},
		{"OSC 10 foreground, BEL", "\x1b]10;?\x07", "\x1b]10;rgb:ffff/ffff/ffff\x07"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := feedVT(t, 20, 5, tc.query)
			if got := string(v.TakeReplies()); got != tc.want {
				t.Errorf("reply = %q, want %q", got, tc.want)
			}
			if got := v.TakeReplies(); got != nil {
				t.Errorf("reply was not drained: %q", got)
			}
		})
	}
}

func TestVTCursorPositionReport(t *testing.T) {
	// CPR is 1-based on the wire and must describe the pane's own cursor, not
	// wherever the client happens to be drawing.
	v := feedVT(t, 20, 5, "hello\r\nworld\x1b[6n")
	if got, want := string(v.TakeReplies()), "\x1b[2;6R"; got != want {
		t.Errorf("CPR = %q, want %q", got, want)
	}
}

func TestVTIgnoresQueriesItDoesNotAnswer(t *testing.T) {
	// Answering a query with the wrong shape is worse than silence: the
	// program would read it as input. Only the forms above get a reply.
	for _, q := range []string{"\x1b[5n", "\x1b[?1;2c", "\x1b]11;rgb:1/2/3\x1b\\", "\x1b[q"} {
		v := feedVT(t, 20, 5, q)
		if got := v.TakeReplies(); got != nil {
			t.Errorf("%q unexpectedly answered with %q", q, got)
		}
	}
}

func TestVTReplyBufferIsBounded(t *testing.T) {
	// A program that queries faster than the reader drains must not be able
	// to grow this without limit.
	v := NewVT(20, 5, 100)
	v.Feed([]byte(strings.Repeat("\x1b[c", 50000)))
	if n := len(v.TakeReplies()); n > 128*1024 {
		t.Errorf("reply buffer grew to %d bytes", n)
	}
}

// A private-prefixed `m` is not SGR. Claude Code sends `\033[>4;2m`
// (XTMODKEYS, "encode modified keys this way") the moment it starts, and
// reading its parameters as attributes set underline and dim on the pane —
// so every cell written from then on was stored, and captured, underlined.
// The same session under tmux looked right, because tmux ignores these.
func TestVTIgnoresPrivateCSIm(t *testing.T) {
	for _, seq := range []string{"\033[>4;2m", "\033[>4m", "\033[?4m", "\033[<4;2m"} {
		v := feedVT(t, 20, 3, seq+"plain")
		if v.attr.under || v.attr.dim {
			t.Errorf("%q set attributes: under=%v dim=%v", seq, v.attr.under, v.attr.dim)
		}
		if got := captureEscapes(v); strings.Contains(got, "4m") {
			t.Errorf("%q left the capture underlined: %q", seq, got)
		}
	}
}

// The ordinary form still works, or the fix would have cost underline itself.
func TestVTStillTracksUnderline(t *testing.T) {
	v := feedVT(t, 20, 3, "\033[4mab\033[24mcd")
	got := captureEscapes(v)
	if !strings.Contains(got, "4mab") {
		t.Errorf("underline lost: %q", got)
	}
	if strings.Contains(got, "4mcd") {
		t.Errorf("underline outlived its reset: %q", got)
	}
}

func captureEscapes(v *VT) string {
	p := &Pane{vt: v}
	return p.capture(captureOpts{escapes: true})
}

func TestVTCursorPaddingKeepsDefaultAttrs(t *testing.T) {
	// A TUI that jumps the cursor rather than writing spaces: move to column
	// 11 on an empty line and print there. The skipped cells are padding, and
	// padding is blank -- it must not carry a colour.
	//
	// Getting this wrong is invisible on a terminal whose background really is
	// black and obvious on one whose background is anything else: the capture
	// paints every gap with an explicit black, so the padding shows up as
	// black rectangles between the words.
	v := feedVT(t, 40, 5, "\x1b[11Gtext")
	got := (&Pane{vt: v}).capture(captureOpts{escapes: true})
	if strings.Contains(got, "30") || strings.Contains(got, "40") {
		t.Errorf("padding was given an explicit colour: %q", got)
	}
	if got != "          text" {
		t.Errorf("capture = %q", got)
	}
}
