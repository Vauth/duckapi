// Package tui provides the terminal dashboard for the duckapi server and a
// plain log mode for non-terminal use.
package tui

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"duckapi/internal/openai"
)

var (
	colAccent  = lipgloss.Color("#34C759")
	colRed     = lipgloss.Color("#FF453A")
	colYellow  = lipgloss.Color("#FFD60A")
	colMuted   = lipgloss.Color("#8E8E93")
	colBorder  = lipgloss.Color("#3A3A3C")
	colText    = lipgloss.Color("#F2F2F7")
	styleTitle = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styleMuted = lipgloss.NewStyle().Foreground(colMuted)
	styleBox   = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colBorder).
			Padding(0, 2)
	styleLog = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colBorder).
			Padding(0, 1)
)

// EventMsg carries one API event into the dashboard.
type EventMsg struct{ Event openai.Event }

type tickMsg struct{}

type resetMsg struct{ err error }

type model struct {
	addr      string
	modelName string
	version   string
	started   time.Time
	events    []openai.Event
	total     int
	ok        int
	failed    int
	tools     int
	latency   time.Duration
	width     int
	height    int
	onReset   func(context.Context) (int, error)
	notice    string
	noticeAt  time.Time
	resetting bool
}

func (m model) Init() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "Q", "ctrl+c":
			return m, tea.Quit
		case "c", "C":
			m.events = nil
		case "r", "R":
			if m.onReset != nil && !m.resetting {
				m.resetting = true
				m.notice = "resetting session…"
				m.noticeAt = time.Now()
				reset := m.onReset
				return m, func() tea.Msg {
					_, err := reset(context.Background())
					return resetMsg{err: err}
				}
			}
		}
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case EventMsg:
		e := msg.Event
		m.total++
		m.latency += e.Latency
		if e.Status >= 200 && e.Status < 300 {
			m.ok++
		} else {
			m.failed++
		}
		if e.ToolCall {
			m.tools++
		}
		m.events = append(m.events, e)
		if len(m.events) > 14 {
			m.events = m.events[len(m.events)-14:]
		}
	case resetMsg:
		m.resetting = false
		m.noticeAt = time.Now()
		if msg.err != nil {
			m.notice = "session reset failed"
		} else {
			m.notice = "session reset at " + time.Now().Format("15:04:05")
		}
	case tickMsg:
		if m.notice != "" && !m.resetting && time.Since(m.noticeAt) > 5*time.Second {
			m.notice = ""
		}
		return m, tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
	}
	return m, nil
}

func statusStyle(status int) lipgloss.Style {
	switch {
	case status >= 200 && status < 300:
		return lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	case status == 429:
		return lipgloss.NewStyle().Foreground(colYellow).Bold(true)
	default:
		return lipgloss.NewStyle().Foreground(colRed).Bold(true)
	}
}

// View renders the dashboard sized to the terminal: the stat boxes are
// used on wide terminals and collapse to a one-line summary on narrow
// ones (a phone in Termux), and the log area grows or shrinks with the
// terminal height. Content is capped at 120 columns so a large desktop
// terminal does not stretch it thin.
func (m model) View() string {
	w := m.width
	if w <= 0 {
		w = 100
	}
	effW := w
	if effW > 120 {
		effW = 120
	}
	h := m.height
	if h <= 0 {
		h = 24
	}
	compact := effW < 92
	tiny := h < 12
	wrap := lipgloss.NewStyle().Foreground(colMuted).Width(effW)

	var sections []string
	title := styleTitle.Render("◆ DUCKAPI") + styleMuted.Render(
		fmt.Sprintf("  v%s · uptime %s", m.version, time.Since(m.started).Round(time.Second)))
	sections = append(sections, ansi.Truncate(title, effW, "…"))
	subtitle := fmt.Sprintf("OpenAI-compatible gateway for Duck.ai · listening on http://%s/v1 · default model %s",
		cleanText(m.addr), cleanText(m.modelName))
	if !tiny {
		sections = append(sections, wrap.Render(subtitle))
	}

	avg := time.Duration(0)
	if m.total > 0 {
		avg = m.latency / time.Duration(m.total)
	}
	if compact {
		sections = append(sections, wrap.Render(fmt.Sprintf(
			"%d requests · %d ok · %d failed · %d tool calls · avg %s",
			m.total, m.ok, m.failed, m.tools, avg.Round(time.Millisecond))))
	} else {
		stat := func(label, value string) string {
			return styleBox.Render(styleMuted.Render(label) + "\n" +
				lipgloss.NewStyle().Bold(true).Foreground(colText).Render(value))
		}
		sections = append(sections, lipgloss.JoinHorizontal(lipgloss.Top,
			stat("REQUESTS", fmt.Sprint(m.total)), " ",
			stat("SUCCEEDED", fmt.Sprint(m.ok)), " ",
			stat("FAILED", fmt.Sprint(m.failed)), " ",
			stat("TOOL CALLS", fmt.Sprint(m.tools)), " ",
			stat("AVG LATENCY", avg.Round(time.Millisecond).String()),
		))
	}

	// Total height: the header sections at their real line counts, the
	// log box (logLines + 2 border lines) and the footer.
	headerLines := 0
	for _, s := range sections {
		headerLines += strings.Count(s, "\n") + 1
	}
	logLines := h - (headerLines + 2 + 1)
	if logLines > 14 {
		logLines = 14
	}
	if logLines < 1 {
		logLines = 1
	}
	events := m.events
	if len(events) > logLines {
		events = events[len(events)-logLines:]
	}

	var lines []string
	if len(events) == 0 {
		lines = append(lines, styleMuted.Render("waiting for requests…"))
	}
	for _, e := range events {
		lines = append(lines, formatEvent(e, compact, effW-8))
	}
	logW := effW - 6
	if logW < 4 {
		logW = 4
	}
	sections = append(sections, styleLog.Width(logW).Render(strings.Join(lines, "\n")))
	footer := "q quit · c clear log · r reset session"
	if m.notice != "" {
		footer += " — " + m.notice
	}
	sections = append(sections, ansi.Truncate(styleMuted.Render(footer), effW, "…"))

	out := lipgloss.JoinVertical(lipgloss.Left, sections...)
	outLines := strings.Split(out, "\n")
	for i := range outLines {
		line := ansi.Truncate(outLines[i], effW, "")
		plain := strings.TrimRight(ansi.Strip(line), " ")
		outLines[i] = ansi.Truncate(line, lipgloss.Width(plain), "")
	}
	return strings.Join(outLines, "\n")
}

// cleanText strips control characters (including ANSI escape sequences)
// from request-derived strings before they reach the terminal or the log,
// so a crafted model name or error cannot inject terminal controls.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r <= 0x9f ||
			r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
			return -1
		}
		return r
	}, s)
}

func formatEvent(e openai.Event, compact bool, budget int) string {
	e.Method = cleanText(e.Method)
	e.Path = cleanText(e.Path)
	e.Model = cleanText(e.Model)
	e.Err = cleanText(e.Err)
	status := statusStyle(e.Status).Render(fmt.Sprintf("%d", e.Status))
	lat := e.Latency.Round(time.Millisecond).String()
	var line string
	if compact {
		line = fmt.Sprintf("%s %-4s %s %s %s",
			e.Time.Format("15:04:05"), e.Method, status, lat, e.Model)
		if e.Err != "" {
			line += styleMuted.Render("  " + truncate(e.Err, 40))
		}
	} else {
		marks := ""
		if e.Stream {
			marks += " stream"
		}
		if e.ToolCall {
			marks += " tools"
		}
		line = fmt.Sprintf("%s  %-4s %-24s %-18s %s  %s%s",
			e.Time.Format("15:04:05"), e.Method, e.Path, e.Model, status, lat,
			styleMuted.Render(marks))
		if e.Err != "" {
			line += styleMuted.Render("  " + truncate(e.Err, 60))
		}
	}
	if budget < 10 {
		budget = 10
	}
	return ansi.Truncate(line, budget, "…")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// IsTerminal reports whether stdout is an interactive terminal.
func IsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// Run starts the HTTP server with the terminal dashboard and blocks until
// the user quits.
func Run(addr, modelName, version string, srv *openai.Server, httpSrv *http.Server) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	m := model{addr: addr, modelName: modelName, version: version, started: time.Now(), width: 100, onReset: srv.Client.Reset}
	p := tea.NewProgram(m, tea.WithAltScreen())
	srv.OnEvent = func(e openai.Event) { p.Send(EventMsg{Event: e}) }
	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		errCh <- err
		if err != nil && err != http.ErrServerClosed {
			p.Quit()
		}
	}()
	if _, err := p.Run(); err != nil {
		_ = httpSrv.Close()
		return err
	}
	shutdown(httpSrv)
	if err := <-errCh; err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// shutdown drains the server for up to five seconds, then forces the
// remaining connections closed. A stream still running at the deadline
// is the operator's shutdown working as asked, not an error exit.
func shutdown(httpSrv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		_ = httpSrv.Close()
	}
}

// RunHeadless starts the HTTP server with plain log output and blocks until
// an interrupt signal arrives.
func RunHeadless(addr, modelName, version string, srv *openai.Server, httpSrv *http.Server) error {
	srv.OnEvent = func(e openai.Event) {
		line := fmt.Sprintf("%s %-4s %-24s %-18s %d %s",
			e.Time.Format("15:04:05"), cleanText(e.Method), cleanText(e.Path), cleanText(e.Model), e.Status,
			e.Latency.Round(time.Millisecond))
		if e.Err != "" {
			line += "  " + cleanText(e.Err)
		}
		fmt.Println(line)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()
	fmt.Printf("duckapi v%s listening on http://%s/v1 (model %s)\n", version, cleanText(addr), cleanText(modelName))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		fmt.Printf("received %s, shutting down\n", sig)
	case err := <-errCh:
		return err
	}
	// A second signal during the drain forces connections closed.
	go func() {
		<-sigCh
		_ = httpSrv.Close()
	}()
	shutdown(httpSrv)
	return nil
}
