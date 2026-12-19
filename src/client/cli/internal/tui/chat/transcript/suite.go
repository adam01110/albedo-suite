package transcript

// FenceAfter and OpensBlock expose the Markdown scanners to the context
// reader (albedo-suite).
func FenceAfter(open, line string) string { return fenceAfter(open, line) }

func OpensBlock(line string) bool { return opensBlock(line) }

// TurnOpen reports a turn in progress, which a user message joins rather
// than opens.
func (t *State) TurnOpen() bool { return t.turn != nil }
