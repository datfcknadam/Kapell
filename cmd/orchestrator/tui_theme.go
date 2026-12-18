package main

import (
	"os"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/lipgloss"
)

// Colors are foreground-only so the terminal background remains visible.
type conversationTheme struct {
	accent, text, muted, success, warning, failure, divider, heading lipgloss.Style
}

func tuiTheme() conversationTheme {
	color := func(light, dark string) lipgloss.Style {
		s := lipgloss.NewStyle()
		if _, disabled := os.LookupEnv("NO_COLOR"); disabled {
			return s
		}
		return s.Foreground(lipgloss.AdaptiveColor{Light: light, Dark: dark})
	}
	accent := color("#6D28D9", "#A78BFA")
	return conversationTheme{
		accent: accent, text: color("#1F2937", "#E5E7EB"), muted: color("#4B5563", "#9CA3AF"),
		success: color("#166534", "#4ADE80"), warning: color("#92400E", "#FBBF24"),
		failure: color("#B91C1C", "#F87171"), divider: color("#9CA3AF", "#374151"), heading: accent.Bold(true),
	}
}

func (t conversationTheme) styleEditor(a *textarea.Model) {
	empty := lipgloss.NewStyle()
	a.FocusedStyle = textarea.Style{Base: empty, CursorLine: t.text, Text: t.text, Prompt: t.accent, Placeholder: t.muted, EndOfBuffer: empty}
	a.BlurredStyle = a.FocusedStyle
	a.EndOfBufferCharacter = ' '
	a.Cursor.Style = t.accent
}
