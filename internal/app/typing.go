package app

func (a *App) emitTypingState(conversationID, senderName, senderNumber string, typing bool, media string) {
	if a == nil {
		return
	}
	if a.OnTypingState != nil {
		a.OnTypingState(conversationID, senderName, senderNumber, typing, media)
		return
	}
	if a.OnTypingChange != nil {
		a.OnTypingChange(conversationID, senderName, senderNumber, typing)
	}
}

func (a *App) emitLegacyTypingChange(conversationID, senderName, senderNumber string, typing bool) {
	a.emitTypingState(conversationID, senderName, senderNumber, typing, "")
}
