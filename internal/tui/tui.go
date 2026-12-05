// Package tui provides the terminal dashboard for the duckapi server and a
// plain log mode for non-terminal use.
package tui

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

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
}

func (m model) Init() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "c":
			m.events = nil
		}
	case tea.WindowSizeMsg:
		m.width = msg.Width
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
	case tickMsg:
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

func (m model) View() string {
	var b strings.Builder
	uptime := time.Since(m.started).Round(time.Second)
	b.WriteString(styleTitle.Render("◆ DUCKAPI") + styleMuted.Render(
		fmt.Sprintf("  v%s · uptime %s", m.version, uptime)))
	b.WriteString("\n")
	b.WriteString(styleMuted.Render(fmt.Sprintf(
		"OpenAI-compatible gateway for Duck.ai · listening on http://%s/v1 · default model %s",
		m.addr, m.modelName)))
	b.WriteString("\n\n")

	avg := time.Duration(0)
	if m.total > 0 {
		avg = m.latency / time.Duration(m.total)
	}
	stat := func(label, value string) string {
		return styleBox.Render(styleMuted.Render(label) + "\n" +
			lipgloss.NewStyle().Bold(true).Foreground(colText).Render(value))
	}
	stats := lipgloss.JoinHorizontal(lipgloss.Top,
		stat("REQUESTS", fmt.Sprint(m.total)),
		" ",
		stat("SUCCEEDED", fmt.Sprint(m.ok)),
		" ",
		stat("FAILED", fmt.Sprint(m.failed)),
		" ",
		stat("TOOL CALLS", fmt.Sprint(m.tools)),
		" ",
		stat("AVG LATENCY", avg.Round(time.Millisecond).String()),
	)
	b.WriteString(stats)
	b.WriteString("\n")

	var lines []string
	if len(m.events) == 0 {
		lines = append(lines, styleMuted.Render("waiting for requests…"))
	}
	for _, e := range m.events {
		marks := ""
		if e.Stream {
			marks += " stream"
		}
		if e.ToolCall {
			marks += " tools"
		}
		line := fmt.Sprintf("%s  %-4s %-24s %-18s %s  %s%s",
			e.Time.Format("15:04:05"),
			e.Method,
			e.Path,
			e.Model,
			statusStyle(e.Status).Render(fmt.Sprintf("%d", e.Status)),
			e.Latency.Round(time.Millisecond),
			styleMuted.Render(marks),
		)
		if e.Err != "" {
			line += styleMuted.Render("  " + truncate(e.Err, 60))
		}
		lines = append(lines, line)
	}
	b.WriteString(styleLog.Render(strings.Join(lines, "\n")))
	b.WriteString("\n")
	b.WriteString(styleMuted.Render("q quit · c clear log"))
	b.WriteString("\n")
	out := b.String()
	if m.width > 0 {
		out = lipgloss.NewStyle().MaxWidth(m.width).Render(out)
	}
	return out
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
	m := model{addr: addr, modelName: modelName, version: version, started: time.Now(), width: 100}
	p := tea.NewProgram(m, tea.WithAltScreen())
	srv.OnEvent = func(e openai.Event) { p.Send(EventMsg{Event: e}) }
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	if _, err := p.Run(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if err := <-errCh; err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// RunHeadless starts the HTTP server with plain log output and blocks until
// an interrupt signal arrives.
func RunHeadless(addr, modelName, version string, srv *openai.Server, httpSrv *http.Server) error {
	srv.OnEvent = func(e openai.Event) {
		line := fmt.Sprintf("%s %-4s %-24s %-18s %d %s",
			e.Time.Format("15:04:05"), e.Method, e.Path, e.Model, e.Status,
			e.Latency.Round(time.Millisecond))
		if e.Err != "" {
			line += "  " + e.Err
		}
		fmt.Println(line)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	fmt.Printf("duckapi v%s listening on http://%s/v1 (model %s)\n", version, addr, modelName)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		fmt.Printf("received %s, shutting down\n", sig)
	case err := <-errCh:
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return httpSrv.Shutdown(ctx)
}
