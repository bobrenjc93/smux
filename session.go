package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
)

const (
	defaultWidth  = 80
	defaultHeight = 24
	// scrollbackLines is how much history each pane keeps for capture-pane
	// (content restore on reattach). tmux's default history-limit is 2000.
	scrollbackLines = 2000
)

// Session is a named collection of windows. It outlives clients.
type Session struct {
	id       int
	name     string
	windows  []*Window // ordered by window index
	active   *Window   // current window
	last     *Window   // previously current window (window_flags "-")
	created  time.Time
	activity time.Time
	// clientWidth/Height is the size reported by refresh-client -C; new
	// windows are created at this size, and windows that have not been
	// individually resized follow it (tmux window-size=latest behavior).
	clientWidth, clientHeight int
	// options holds session-scoped user options (@foo) set by iTerm2 to
	// persist its window arrangement across detach/attach.
	options map[string]string
}

// Window holds exactly one pane (smux does not support splits).
type Window struct {
	id      int
	name    string
	session *Session
	pane    *Pane
	// width/height are the window's dimensions; panes match exactly.
	width, height int
	// manualSize is set once resize-window targets this window; after
	// that, client size changes no longer affect it (tmux 3.x behavior
	// that iTerm2's per-window sizing depends on).
	manualSize bool
}

// Pane wraps a PTY running the user's shell plus a screen model used to
// answer capture-pane on reattach.
type Pane struct {
	id      int
	window  *Window
	ptmx    *os.File
	cmd     *exec.Cmd
	vt      *VT
	dead    bool
	options map[string]string // pane-scoped user options (@uservars)
}

func (s *Server) newSessionLocked() (*Session, error) {
	// smux is deliberately single-session: one session per server, always
	// reattached, never forked. (Also closes the pre-flight race of two
	// simultaneous `smux -CC` invocations.)
	if len(s.sessions) > 0 {
		return nil, fmt.Errorf("a session already exists; attach with: smux -CC a")
	}
	sess := &Session{
		id:       s.nextSessionID,
		name:     fmt.Sprintf("%d", s.nextSessionID),
		created:  time.Now(),
		activity: time.Now(),
		options:  make(map[string]string),
	}
	s.nextSessionID++
	if _, err := s.newWindowLocked(sess, ""); err != nil {
		return nil, err
	}
	s.sessions = append(s.sessions, sess)
	return sess, nil
}

func (s *Server) newWindowLocked(sess *Session, dir string) (*Window, error) {
	w := &Window{
		id:      s.nextWindowID,
		session: sess,
		width:   defaultWidth,
		height:  defaultHeight,
	}
	// Size new windows to the attached client (refresh-client -C),
	// falling back to the current window's size.
	if sess.clientWidth > 0 {
		w.width, w.height = sess.clientWidth, sess.clientHeight
	} else if sess.active != nil {
		w.width, w.height = sess.active.width, sess.active.height
	}
	s.nextWindowID++

	p := &Pane{id: s.nextPaneID, window: w, options: make(map[string]string)}
	s.nextPaneID++

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell)
	// The server may itself have been started from inside a tmux or smux
	// pane (guard overridden); pane shells must not inherit the outer
	// multiplexer's markers — fresh SMUX values are appended below.
	env := envWithout(os.Environ(),
		"TMUX", "TMUX_PANE", "SMUX", "SMUX_PANE", "STY", "WINDOW",
		"TERM_PROGRAM", "TERM_PROGRAM_VERSION")
	cmd.Env = append(env,
		"TERM=xterm-256color",
		fmt.Sprintf("SMUX=%s,%d", s.sock, sess.id),
		fmt.Sprintf("SMUX_PANE=%%%d", p.id),
		// Some tools change behavior when they think they are inside tmux;
		// we intentionally do NOT set TMUX to avoid claiming full tmux
		// compatibility inside the shell. SMUX marks the nesting instead.
	)
	if dir == "" {
		dir = homeDir()
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		dir = homeDir()
	}
	cmd.Dir = dir
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(w.width), Rows: uint16(w.height),
	})
	if err != nil {
		return nil, fmt.Errorf("spawning shell: %w", err)
	}
	p.ptmx = ptmx
	p.cmd = cmd
	p.vt = NewVT(w.width, w.height, scrollbackLines)
	w.pane = p
	w.name = shellBase(shell)

	sess.windows = append(sess.windows, w)
	sess.active = w
	s.logger.Printf("window @%d pane %%%d created (pid %d) in session $%d",
		w.id, p.id, cmd.Process.Pid, sess.id)

	go s.paneReadLoop(p)
	go s.paneWaitLoop(p)
	return w, nil
}

// paneReadLoop pumps PTY output into the screen model and to attached
// control clients.
//
// Output goes on in whole characters. A read ends wherever the kernel's PTY
// buffer did (every 4095 bytes on Linux), which for a program repainting a
// screen of box-drawing is regularly the middle of a character, and each
// read becomes its own %output line. tmux sends the two halves on two lines
// and leaves the client to join them; a client that turns a line into text
// before it has the next one cannot, and shows U+FFFD where the character
// was. So the unfinished tail of a read waits for the read that finishes it.
// Nothing is lost or reordered, only the line boundaries move, by at most
// three bytes.
func (s *Server) paneReadLoop(p *Pane) {
	buf := make([]byte, 32*1024)
	held := 0 // bytes at the front of buf kept back from the last read
	for {
		n, err := p.ptmx.Read(buf[held:])
		if n > 0 {
			total := held + n
			whole := total - incompleteUTF8Suffix(buf[:total])
			if whole > 0 {
				s.paneOutput(p, buf[:whole])
			}
			held = copy(buf, buf[whole:total])
		}
		if err != nil {
			// EIO when the child exits; paneWaitLoop cleans up. A tail
			// still waiting will never be finished: send it as it is,
			// unless the window has already been reported closed.
			if held > 0 {
				s.mu.Lock()
				if !p.dead {
					s.paneOutputLocked(p, buf[:held])
				}
				s.mu.Unlock()
			}
			return
		}
	}
}

// paneOutput takes one piece of a pane's output: into its screen model, and
// out to every attached client as a %output line.
func (s *Server) paneOutput(p *Pane, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paneOutputLocked(p, data)
}

func (s *Server) paneOutputLocked(p *Pane, data []byte) {
	p.vt.Feed(data)
	// A query in that output is owed an answer typed back at the
	// program. Written before the %output notification goes out so a
	// program that blocks on the reply is never waiting on a client.
	if replies := p.vt.TakeReplies(); len(replies) > 0 {
		if _, err := p.ptmx.Write(replies); err != nil {
			s.logger.Printf("pane %%%d: writing terminal query reply: %v", p.id, err)
		}
	}
	p.window.session.activity = time.Now()
	line := fmt.Sprintf("%%output %%%d %s", p.id, escapeOutput(data))
	for c := range s.clients {
		if c.session == p.window.session {
			c.notify(line)
		}
	}
}

// incompleteUTF8Suffix reports how many bytes at the end of data begin a
// UTF-8 character that data stops short of finishing: 0 when it ends on a
// whole character, or on bytes that no continuation could complete.
func incompleteUTF8Suffix(data []byte) int {
	for back := 1; back <= 3 && back <= len(data); back++ {
		c := data[len(data)-back]
		if c&0xC0 == 0x80 {
			continue // a continuation byte; its lead is further back
		}
		need := 0
		switch {
		case c&0xE0 == 0xC0:
			need = 2
		case c&0xF0 == 0xE0:
			need = 3
		case c&0xF8 == 0xF0:
			need = 4
		}
		if need > back {
			return back
		}
		return 0
	}
	return 0
}

// paneWaitLoop reaps the shell process and closes the window when it exits.
func (s *Server) paneWaitLoop(p *Pane) {
	p.cmd.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.dead {
		return
	}
	s.logger.Printf("pane %%%d process exited", p.id)
	s.destroyWindowLocked(p.window, true)
}

// destroyWindowLocked removes a window, kills its process, notifies clients,
// and destroys the session when its last window closes. When the window is
// killed by a command (rather than its process exiting) tmux unlinks it
// first and reports %unlinked-window-close; we mirror that.
func (s *Server) destroyWindowLocked(w *Window, processExited bool) {
	sess := w.session
	idx := -1
	for i, ww := range sess.windows {
		if ww == w {
			idx = i
			break
		}
	}
	if idx < 0 {
		return // already destroyed
	}
	sess.windows = append(sess.windows[:idx], sess.windows[idx+1:]...)

	if !processExited {
		killPane(w.pane)
		// paneWaitLoop reaps it; dead=true stops double destruction.
	} else {
		w.pane.dead = true
		w.pane.ptmx.Close()
	}

	if sess.last == w {
		sess.last = nil
	}
	if sess.active == w {
		switch {
		case sess.last != nil:
			sess.active = sess.last
			sess.last = nil
		case idx < len(sess.windows):
			sess.active = sess.windows[idx]
		case len(sess.windows) > 0:
			sess.active = sess.windows[len(sess.windows)-1]
		default:
			sess.active = nil
		}
		if sess.active != nil {
			s.broadcastLocked(sess, "%%session-window-changed $%d @%d",
				sess.id, sess.active.id)
		}
	}
	if processExited {
		s.broadcastLocked(sess, "%%window-close @%d", w.id)
	} else {
		s.broadcastLocked(sess, "%%unlinked-window-close @%d", w.id)
	}
	s.logger.Printf("window @%d closed", w.id)

	if len(sess.windows) == 0 {
		s.destroySessionLocked(sess)
	}
}

// destroySessionLocked tears down a session, detaching its clients.
func (s *Server) destroySessionLocked(sess *Session) {
	idx := -1
	for i, ss := range s.sessions {
		if ss == sess {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	s.sessions = append(s.sessions[:idx], s.sessions[idx+1:]...)

	for _, w := range append([]*Window(nil), sess.windows...) {
		killPane(w.pane)
	}
	sess.windows = nil
	s.logger.Printf("session $%d destroyed", sess.id)

	for c := range s.clients {
		if c.session == sess {
			c.exit("")
		}
	}
	s.broadcastLocked(nil, "%%sessions-changed")
	s.maybeExitLocked()
}

func (s *Server) findSessionLocked(target string) *Session {
	for _, sess := range s.sessions {
		if target == fmt.Sprintf("$%d", sess.id) || target == sess.name {
			return sess
		}
	}
	return nil
}

func (s *Server) findWindowLocked(target string) *Window {
	for _, sess := range s.sessions {
		for _, w := range sess.windows {
			if target == fmt.Sprintf("@%d", w.id) {
				return w
			}
		}
	}
	return nil
}

func (s *Server) findPaneLocked(target string) *Pane {
	for _, sess := range s.sessions {
		for _, w := range sess.windows {
			if target == fmt.Sprintf("%%%d", w.pane.id) {
				return w.pane
			}
		}
	}
	return nil
}

// mostRecentSessionLocked picks the session for `smux -CC a`.
func (s *Server) mostRecentSessionLocked() *Session {
	var best *Session
	for _, sess := range s.sessions {
		if best == nil || sess.activity.After(best.activity) {
			best = sess
		}
	}
	return best
}

func (w *Window) index() int {
	for i, ww := range w.session.windows {
		if ww == w {
			return i
		}
	}
	return 0
}

func (s *Server) resizeWindowLocked(w *Window, width, height int) {
	if width < 1 || height < 1 || (width == w.width && height == w.height) {
		return
	}
	w.width, w.height = width, height
	pty.Setsize(w.pane.ptmx, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
	w.pane.vt.Resize(width, height)
	s.broadcastLocked(w.session, "%%layout-change @%d %s %s %s",
		w.id, w.layout(), w.layout(), w.flags())
}

// killPane terminates a pane's process the way tmux does: SIGHUP to the
// process group (the shell is a session leader via the pty), with closing
// the pty master as backstop. The exited process is reaped by paneWaitLoop.
func killPane(p *Pane) {
	p.dead = true
	p.ptmx.Close()
	if p.cmd.Process != nil {
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGHUP)
	}
}

// envWithout returns env minus the named variables.
func envWithout(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		drop := false
		for _, name := range names {
			if len(kv) > len(name) && kv[len(name)] == '=' && kv[:len(name)] == name {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "/"
}

func shellBase(path string) string {
	base := path
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			base = path[i+1:]
			break
		}
	}
	return base
}
