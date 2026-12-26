package cli

import (
	"io"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type stepMsg string
type doneMsg struct{ err error }

type progressModel struct {
	spinner spinner.Model
	title   string
	step    string
	err     error
	done    bool
}

func (m progressModel) Init() tea.Cmd { return m.spinner.Tick }

func (m progressModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case stepMsg:
		m.step = string(msg)
		return m, nil
	case doneMsg:
		m.err = msg.err
		m.done = true
		return m, tea.Quit
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			m.done = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m progressModel) View() string {
	if m.done {
		return ""
	}
	head := m.spinner.View() + " " + lipgloss.NewStyle().Bold(true).Render(m.title)
	if m.step != "" {
		head += "\n  " + lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Render(m.step)
	}
	return head + "\n"
}

// runWithProgress runs fn while rendering a Bubble Tea spinner on w when w is a
// terminal. When w is not a terminal fn runs with a no-op progress callback.
func runWithProgress(w io.Writer, title string, fn func(onStep func(string)) error) error {
	if !isTTY(w) {
		return fn(func(string) {})
	}
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("212"))
	m := progressModel{spinner: sp, title: title, step: "starting…"}
	p := tea.NewProgram(m, tea.WithOutput(w))
	go func() {
		err := fn(func(step string) { p.Send(stepMsg(step)) })
		p.Send(doneMsg{err: err})
	}()
	final, err := p.Run()
	if err != nil {
		return err
	}
	if fm, ok := final.(progressModel); ok {
		return fm.err
	}
	return nil
}
