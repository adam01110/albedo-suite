package folder

import (
	"cmp"
	"context"
	"os/exec"
	"strings"
	"time"

	"albedo/cli/internal/terminalclient/chrome"

	"albedo/cli/internal/tui/screens/screenstate"

	"albedo/cli/internal/daemon"

	tea "charm.land/bubbletea/v2"
)

// Source is what the folder picker asks the daemon.
type Source interface {
	List(ctx context.Context, path string) (daemon.FolderList, error)
	Repo(ctx context.Context, path string) (*daemon.Repo, error)
	Preview(ctx context.Context, path string) (daemon.FolderPreview, error)
	Sessions(ctx context.Context) ([]daemon.Session, error)
	Move(ctx context.Context, id, workspace string) (daemon.Session, error)
	Hosts(ctx context.Context) ([]daemon.KnownHost, error)
	Host(ctx context.Context, host string) (daemon.HostStatus, error)
	Warm(ctx context.Context, host string) (daemon.HostStatus, error)
	// Local says the daemon shares this machine, so an ssh master opened
	// here is one it rides.
	Local() bool
}

// FromDaemon builds a folder source for a connected daemon. A move reads the
// current session condition when dispatched.
func FromDaemon(conn *daemon.Connection, condition func() daemon.SessionCondition) Source {
	return daemonFolders{conn: conn, condition: condition}
}

// daemonFolders is a Source over a daemon connection.
type daemonFolders struct {
	conn *daemon.Connection
	// condition is read when a move is dispatched: a family can change while
	// the picker is open.
	condition func() daemon.SessionCondition
}

func (d daemonFolders) List(ctx context.Context, p string) (daemon.FolderList, error) {
	return daemon.ListFolders(ctx, d.conn, p)
}

func (d daemonFolders) Repo(ctx context.Context, p string) (*daemon.Repo, error) {
	return daemon.FolderRepo(ctx, d.conn, p)
}

func (d daemonFolders) Preview(ctx context.Context, p string) (daemon.FolderPreview, error) {
	return daemon.PreviewFolder(ctx, d.conn, p)
}

func (d daemonFolders) Sessions(ctx context.Context) ([]daemon.Session, error) {
	return daemon.ListSessions(ctx, d.conn)
}

func (d daemonFolders) Move(ctx context.Context, id, workspace string) (daemon.Session, error) {
	var condition daemon.SessionCondition
	if d.condition != nil {
		condition = d.condition()
	}
	return daemon.MoveSession(ctx, d.conn, id, workspace, condition)
}

func (d daemonFolders) Hosts(ctx context.Context) ([]daemon.KnownHost, error) {
	return daemon.ListHosts(ctx, d.conn)
}

func (d daemonFolders) Host(ctx context.Context, h string) (daemon.HostStatus, error) {
	return daemon.GetHost(ctx, d.conn, h)
}

func (d daemonFolders) Warm(ctx context.Context, h string) (daemon.HostStatus, error) {
	return daemon.WarmHost(ctx, d.conn, h)
}

func (d daemonFolders) Local() bool { return d.conn.Local() }

// Move moves session id to input: absolute, under ~, or relative to
// the folder it is in now. The daemon names the folder a ~ or relative
// path is, and whether it exists.
func Move(src Source, id, workspace, input string, retry *Retry) tea.Cmd {
	return func() tea.Msg {
		if src.Local() {
			input = zoxideTarget(workspace, input)
		}
		target := ResolveInput(workspace, input)
		if _, _, remote := SplitHost(target); !remote && !strings.HasPrefix(target, "/") {
			list, err := src.List(context.Background(), target)
			if err != nil {
				return MovedMsg{SessionID: id, Retry: retry, Err: err}
			}
			target = list.Path
		}
		s, err := src.Move(context.Background(), id, target)
		if err == nil && src.Local() {
			recordZoxide(cmp.Or(s.Workspace, target))
		}
		return MovedMsg{SessionID: id, Workspace: cmp.Or(s.Workspace, target), Location: s.Location, Session: &s, Retry: retry, Err: err}
	}
}

func (m *Picker) loadHostsCmd() tea.Cmd {
	src, ctx, gen := m.src, m.readCtx, m.sessionsGeneration
	return func() tea.Msg {
		hosts, err := src.Hosts(ctx)
		return hostsMsg{Gen: gen, Hosts: hosts, Err: err}
	}
}

func (m *Picker) loadSessionsCmd() tea.Cmd {
	src, ctx, gen := m.src, m.readCtx, m.sessionsGeneration
	return func() tea.Msg {
		sessions, err := src.Sessions(ctx)
		return folderSessionsMsg{Sessions: sessions, Err: err, Gen: gen}
	}
}

// warmShown warms the host of the highlighted row, and the host a remote
// listing is typed for, once each.
func (m *Picker) warmShown() tea.Cmd {
	var cmds []tea.Cmd
	if row, ok := m.highlighted(); ok {
		cmds = append(cmds, m.warm(row.hostKey))
	}
	if host, _, remote := SplitHost(m.listed); remote {
		cmds = append(cmds, m.warm(m.canonical(host)))
	}
	return tea.Batch(cmds...)
}

// warm probes host now and polls its state until the probe settles, once
// per picker, so a dead host shows before it is picked.
func (m *Picker) warm(host string) tea.Cmd {
	if host == "" || m.warmed[host] || m.warmed[m.canonical(host)] {
		return nil
	}
	m.warmed[host] = true
	m.probes[host] = daemon.HostStatus{Host: host, State: "warming"}
	src, ctx, gen := m.src, m.readCtx, m.sessionsGeneration
	return tea.Batch(func() tea.Msg {
		status, err := src.Warm(ctx, host)
		return hostStatusMsg{Gen: gen, Host: host, Status: status, Err: err, Warmed: true}
	}, pollHost(host, m.sessionsGeneration), m.tick())
}

func (m *Picker) warming() bool {
	for _, p := range m.probes {
		if p.State == "warming" {
			return true
		}
	}
	return false
}

// tick keeps the connecting face moving while any host still warms.
func (m *Picker) tick() tea.Cmd {
	if m.ticking || !m.warming() {
		return nil
	}
	m.ticking = true
	gen := m.sessionsGeneration
	return tea.Tick(chrome.FaceInterval, func(time.Time) tea.Msg { return connectTickMsg{Gen: gen} })
}

func pollHost(host string, gen int64) tea.Cmd {
	return tea.Tick(hostPollEvery, func(time.Time) tea.Msg { return hostPollMsg{Gen: gen, Host: host} })
}

// probed takes a host's state. A poll still warming asks again; one that
// lands after the probe settled is stale. A daemon that cannot say leaves
// the host unmarked, and its listing speaks for it.
func (m *Picker) probed(msg hostStatusMsg) tea.Cmd {
	current, ok := m.probes[msg.Host]
	if !ok || current.State != "warming" && !msg.Warmed {
		return nil
	}
	switch {
	case msg.Err != nil:
		if msg.Warmed {
			delete(m.probes, msg.Host)
		}
		return nil
	case msg.Status.State == "warming" || msg.Status.State == "probing":
		msg.Status.State = "warming"
		m.probes[msg.Host] = msg.Status // it may say what the probe is doing
		return pollHost(msg.Host, m.sessionsGeneration)
	}
	m.probes[msg.Host] = msg.Status
	if msg.Status.Home != "" {
		_, home := daemon.SplitLocation(msg.Status.Home)
		m.homes[m.canonical(msg.Host)] = home
	}
	return m.follow()
}

// signIn opens the daemon's ssh master for host in this terminal, the way
// a refused turn does, then warms the host again.
func (m *Picker) signIn(host string) tea.Cmd {
	probe := m.probe(host)
	if !m.src.Local() || probe.ControlPath == "" {
		m.notice = "Run `ssh " + host + "` on the machine albedo runs on, then try again"
		return nil
	}
	gen := m.sessionsGeneration
	return tea.ExecProcess(SignInCommand(host, probe.ControlPath), func(err error) tea.Msg {
		return hostSignedInMsg{Gen: gen, Host: host, Err: err}
	})
}

// fetch asks for the listing being typed and the repositories of the rows
// on screen, each once.
func (m *Picker) fetch() tea.Cmd {
	var cmds []tea.Cmd
	if p := m.listed; p != "" && !m.asked["list:"+p] {
		m.asked["list:"+p] = true
		src, ctx, gen := m.src, m.readCtx, m.sessionsGeneration
		cmds = append(cmds, func() tea.Msg {
			list, err := src.List(ctx, p)
			return folderListMsg{Gen: gen, Path: p, List: list, Err: err}
		})
	}
	first, last := m.visibleRows()
	for _, row := range m.rows[first:last] {
		if !row.repo || m.asked["repo:"+row.path] || !m.reachable(row) {
			continue
		}
		m.asked["repo:"+row.path] = true
		src, ctx, gen, p := m.src, m.readCtx, m.sessionsGeneration, row.path
		cmds = append(cmds, func() tea.Msg {
			repo, _ := src.Repo(ctx, p)
			return folderRepoMsg{Gen: gen, Path: p, Repo: repo}
		})
	}
	return tea.Batch(cmds...)
}

// previewCmd asks for the highlighted folder's preview after the same pause
// as the sessions view, so scrolling past a row does not fetch it.
func (m *Picker) previewCmd() tea.Cmd {
	row, ok := m.highlighted()
	if !ok || row.hostRow || m.previews[row.path] != nil || !m.reachable(row) {
		return nil
	}
	p, gen := row.path, m.sessionsGeneration
	return screenstate.After(m.schedule, screenstate.PreviewDebounce, func(time.Time) tea.Msg { return folderPreviewTickMsg{Gen: gen, Path: p} })
}

func (m *Picker) fetchPreview(p string) tea.Cmd {
	if m.previews[p] != nil {
		return nil
	}
	m.previews[p] = &cachedFolderPreview{loading: true}
	src, ctx, gen := m.src, m.readCtx, m.sessionsGeneration
	return func() tea.Msg {
		preview, err := src.Preview(ctx, p)
		return folderPreviewMsg{Gen: gen, Path: p, Preview: preview, Err: err}
	}
}

// SignInCommand opens the daemon's SSH master while the terminal accepts input.
func SignInCommand(host, controlPath string) *exec.Cmd {
	//nolint:gosec // G204: runs ssh with fixed flags to open a control master for the selected host.
	return exec.CommandContext(context.Background(), "ssh", "-M", "-fN", "-o", "ControlPath="+controlPath, "-o", "ControlPersist=600", host)
}
