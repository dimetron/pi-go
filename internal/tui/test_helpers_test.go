package tui

func lastNotice(m *model) string {
	return m.chatModel.Messages[len(m.chatModel.Messages)-1].content
}
