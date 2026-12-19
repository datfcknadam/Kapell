package main

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

// Positions are rune offsets in the displayed text, including newlines.
type pastedBlock struct {
	start, end int
	text       string
}

type composerDraft struct {
	display string
	blocks  []pastedBlock
}

func (d composerDraft) Value() string {
	if len(d.blocks) == 0 {
		return d.display
	}
	runes := []rune(d.display)
	var result strings.Builder
	pos := 0
	for _, block := range d.blocks {
		result.WriteString(string(runes[pos:block.start]))
		result.WriteString(block.text)
		pos = block.end
	}
	result.WriteString(string(runes[pos:]))
	return result.String()
}

// Keep the familiar textarea editor, with large pastes represented by atomic
// spans. Literal text that looks like a marker remains ordinary editable text.
type composer struct {
	textarea.Model
	blocks []pastedBlock
}

func (c composer) snapshot() composerDraft {
	return composerDraft{c.Model.Value(), c.blocks}
}

func (c composer) Value() string { return c.snapshot().Value() }

func (c *composer) SetValue(value string) {
	c.Model.SetValue(value)
	c.blocks = nil
}

func (c *composer) Reset() {
	c.Model.Reset()
	c.blocks = nil
}

func (c *composer) restore(d composerDraft) {
	c.Model.SetValue(d.display)
	c.blocks = d.blocks
}

func (c *composer) position() int {
	pos := 0
	for _, line := range strings.Split(c.Model.Value(), "\n")[:c.Line()] {
		pos += utf8.RuneCountInString(line) + 1
	}
	info := c.LineInfo()
	return pos + info.StartColumn + info.ColumnOffset
}

func (c *composer) setPosition(pos int) {
	prefix := string([]rune(c.Model.Value())[:pos])
	row := strings.Count(prefix, "\n")
	for c.Line() > row {
		c.CursorStart()
		c.CursorUp()
	}
	c.SetCursor(utf8.RuneCountInString(prefix[strings.LastIndex(prefix, "\n")+1:]))
	c.Model, _ = c.Model.Update(nil)
}

func (c *composer) insert(value string, compact bool) {
	pos := c.position()
	before := utf8.RuneCountInString(c.Model.Value())
	label := value
	if compact {
		label = fmt.Sprintf("[%d chars]", utf8.RuneCountInString(value))
	}
	c.Model.InsertString(label)
	size := utf8.RuneCountInString(c.Model.Value()) - before
	if size == 0 {
		return
	}
	c.shiftForInsertion(pos, size)
	if compact {
		block := pastedBlock{pos, pos + size, value}
		i := 0
		for i < len(c.blocks) && c.blocks[i].start < pos {
			i++
		}
		c.blocks = append(c.blocks, pastedBlock{})
		copy(c.blocks[i+1:], c.blocks[i:])
		c.blocks[i] = block
	}
}

func (c *composer) InsertString(value string) { c.insert(value, false) }

func (c *composer) paste(value string) {
	c.insert(value, utf8.RuneCountInString(value) >= 1000 || strings.Count(value, "\n") >= 8)
}

func (c *composer) shiftForInsertion(pos, size int) {
	for i := range c.blocks {
		if c.blocks[i].start >= pos {
			c.blocks[i].start += size
			c.blocks[i].end += size
		}
	}
}

func (c composer) Update(msg tea.Msg) (composer, tea.Cmd) {
	if len(c.blocks) == 0 {
		var cmd tea.Cmd
		c.Model, cmd = c.Model.Update(msg)
		return c, cmd
	}
	before := []rune(c.Model.Value())
	oldPos := c.position()
	var cmd tea.Cmd
	c.Model, cmd = c.Model.Update(msg)
	after := []rune(c.Model.Value())
	pos := c.position()
	switch delta := len(after) - len(before); {
	case delta > 0:
		c.shiftForInsertion(oldPos, delta)
	case delta < 0:
		// Textarea deletions remove a contiguous range on either side of
		// the old cursor. Expand any partially deleted marker to its bounds.
		start, end := min(oldPos, pos), min(oldPos, pos)-delta
		for _, block := range c.blocks {
			if start < block.end && end > block.start {
				start, end = min(start, block.start), max(end, block.end)
			}
		}
		blocks := c.blocks[:0]
		for _, block := range c.blocks {
			if block.start >= end {
				block.start -= end - start
				block.end -= end - start
			} else if block.end > start {
				continue
			}
			blocks = append(blocks, block)
		}
		c.blocks = blocks
		if end-start != -delta {
			c.Model.SetValue(string(before[:start]) + string(before[end:]))
			c.setPosition(start)
		}
	default:
		// Word case conversion and transpose must not mutate markers.
		for _, block := range c.blocks {
			if string(before[block.start:block.end]) != string(after[block.start:block.end]) {
				c.Model.SetValue(string(before))
				c.setPosition(oldPos)
				return c, cmd
			}
			if pos > block.start && pos < block.end {
				edge := block.start
				if pos > oldPos {
					edge = block.end
				}
				info := c.LineInfo()
				c.SetCursor(info.StartColumn + info.ColumnOffset + edge - pos)
				c.Model, _ = c.Model.Update(nil)
			}
		}
	}
	return c, cmd
}
