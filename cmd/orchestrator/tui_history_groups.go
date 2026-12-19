package main

import tea "github.com/charmbracelet/bubbletea"

func (m *conversation) focusedGroupIndex() int {
	if m.focusedGroup != nil {
		for i, group := range m.operationGroups {
			if group.id == *m.focusedGroup {
				return i
			}
		}
	}
	return -1
}

func (m *conversation) focusedGroupRow() int {
	if i := m.focusedGroupIndex(); i >= 0 {
		return m.operationGroups[i].row
	}
	return -1
}

func (m *conversation) leaveOperationGroups() {
	if m.focusedGroup != nil {
		m.focusedGroup = nil
		m.contentDirty = true
		m.conversationFollowing = m.history.AtBottom()
	}
}

func (m *conversation) operationGroupKey(msg tea.KeyMsg) bool {
	if m.panel != "" || m.paletteVisible() || msg.Paste {
		m.leaveOperationGroups()
		return false
	}
	key := msg.String()
	if key == "ctrl+g" {
		if m.focusedGroup != nil {
			m.leaveOperationGroups()
		} else if len(m.operationGroups) > 0 {
			// Start near the visible history rather than jumping to the first
			// operation of a long conversation.
			i := 0
			for i+1 < len(m.operationGroups) && m.operationGroups[i].end <= m.history.YOffset {
				i++
			}
			if i > 0 && m.operationGroups[i].row >= m.history.YOffset+m.history.Height {
				i--
			}
			m.focusedGroup = &m.operationGroups[i].id
			m.draftSelected = false
			m.conversationFollowing = false
			m.contentDirty = true
		}
		return true
	}
	i := m.focusedGroupIndex()
	if i < 0 {
		return false
	}
	switch key {
	case "up":
		m.focusedGroup = &m.operationGroups[max(0, i-1)].id
	case "down":
		m.focusedGroup = &m.operationGroups[min(len(m.operationGroups)-1, i+1)].id
	case "enter":
		if m.expandedGroups == nil {
			m.expandedGroups = make(map[operationGroupID]bool)
		}
		id := *m.focusedGroup
		m.expandedGroups[id] = !m.expandedGroups[id]
	case "esc":
		m.leaveOperationGroups()
		return true
	case "ctrl+l":
		return false
	default:
		// Typing, paging, clipboard and command shortcuts return to normal
		// input handling. The focused group's Enter never submits a draft.
		m.leaveOperationGroups()
		return false
	}
	m.contentDirty = true
	return true
}
