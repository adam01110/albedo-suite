package app

import "albedo/cli/internal/daemon"

// latestSessionIn is the session with the newest observed activity in
// workspace, which is what `resume` reopens without an ID. The daemon lists
// sessions newest first, so an earlier entry wins a tie, including the all-nil
// activity of sessions with no reply yet.
func latestSessionIn(sessions []daemon.Session, workspace string) (daemon.Session, bool) {
	var latest daemon.Session
	found := false
	for _, session := range sessions {
		if session.Archived || session.Workspace != workspace {
			continue
		}
		if !found || activityAt(session) > activityAt(latest) {
			latest, found = session, true
		}
	}
	return latest, found
}

func activityAt(session daemon.Session) int64 {
	if session.LastAssistantAt == nil {
		return 0
	}
	return *session.LastAssistantAt
}
