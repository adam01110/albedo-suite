// Package cli owns command parsing and rendering. Services do not print command output.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"albedo/cli/internal/acp"
	"albedo/cli/internal/app"
	"albedo/cli/internal/daemon"
	"albedo/cli/internal/localdaemon"
	"albedo/cli/internal/platform/component"
	"albedo/cli/internal/storage"
	"albedo/cli/internal/terminal"
	"albedo/cli/internal/terminalui/presentation"

	"github.com/spf13/cobra"
)

type DaemonLifecycle interface {
	Install(context.Context) (string, error)
	Uninstall(context.Context) (string, error)
	Status(context.Context) (localdaemon.ServiceStatus, error)
	Stop(context.Context, bool) error
	Serve(context.Context) error
}

type Dependencies struct {
	Lifecycle   DaemonLifecycle
	Application *app.Service
	Storage     *storage.Service
	Terminal    *terminal.Service
	Workspace   string
	// ProjectRoot is the albedo checkout, where the web client is built.
	ProjectRoot string
}
type Streams struct {
	In       io.Reader
	Out, Err io.Writer
}

// Execute uses a fresh command tree so flags never survive another invocation.
func Execute(ctx context.Context, args []string, deps Dependencies, streams Streams) error {
	return ExecuteComponent(ctx, NewRoot, args, deps, streams)
}

func ExecuteComponent(ctx context.Context, command func(Dependencies) *cobra.Command, args []string, deps Dependencies, streams Streams) error {
	output, errorOutput := &checkedWriter{Writer: streams.Out}, &checkedWriter{Writer: streams.Err}
	if deps.Terminal != nil {
		invocationTerminal := *deps.Terminal
		invocationTerminal.In, invocationTerminal.Out, invocationTerminal.Err = streams.In, preserveFile(output), preserveFile(errorOutput)
		deps.Terminal = &invocationTerminal
	}
	root := command(deps)
	applyDisplayNameAnnotation(root)
	root.SetFlagErrorFunc(commandUsageError)
	addArgumentHelp(root)
	root.SilenceUsage = true
	root.SilenceErrors = true
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetIn(streams.In)
	root.SetOut(output)
	root.SetErr(errorOutput)
	if forwarded, err := forwardCompanionCompletion(root, args); forwarded {
		return err
	}
	args = rewriteCompanionHelpArgs(root, args)
	root.SetArgs(args)
	return joinWriterErrors(root.ExecuteContext(ctx), output, errorOutput)
}

func applyDisplayNameAnnotation(root *cobra.Command) {
	name := os.Getenv("ALBEDO_CLI_DISPLAY_NAME")
	if name == "" {
		return
	}
	_ = os.Unsetenv("ALBEDO_CLI_DISPLAY_NAME")
	switch name {
	case "albedo", "albedo web", "albedo acp", "albedo tui":
		root.Annotations = map[string]string{cobra.CommandDisplayNameAnnotation: name}
	}
}

func forwardCompanionCompletion(root *cobra.Command, args []string) (bool, error) {
	if len(args) <= 2 || (args[0] != cobra.ShellCompRequestCmd && args[0] != cobra.ShellCompNoDescRequestCmd) {
		return false, nil
	}
	if topic, _, err := root.Find(args[1:2]); err == nil && topic.DisableFlagParsing {
		role, forwarded := companionArgs(topic.Name(), args[2:])
		return true, component.Exec(role, companionDisplayName(topic.Name(), role), append([]string{args[0]}, forwarded...))
	}
	return false, nil
}

func rewriteCompanionHelpArgs(root *cobra.Command, args []string) []string {
	// Let each companion render its own help for both Cobra help spellings.
	if len(args) > 1 && args[0] == "help" {
		if topic, _, err := root.Find(args[1:]); err == nil && topic.DisableFlagParsing {
			return append(slices.Clone(args[1:]), "--help")
		}
	}
	return args
}

func joinWriterErrors(err error, output, errorOutput *checkedWriter) error {
	if outputErr := output.Err(); outputErr != nil && !errors.Is(err, outputErr) {
		err = errors.Join(err, outputErr)
	}
	if stderrErr := errorOutput.Err(); stderrErr != nil && !errors.Is(err, stderrErr) {
		err = errors.Join(err, stderrErr)
	}
	return err
}

// Cobra's help callback cannot return an error. Remember write failures so Execute can.
type checkedWriter struct {
	io.Writer

	err error
	mu  sync.Mutex
}

func (w *checkedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	count, err := w.Writer.Write(data)
	if err == nil && count < len(data) {
		err = io.ErrShortWrite
	}
	w.err = err
	return count, err
}

func (w *checkedWriter) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Interactive children need the actual *os.File: os/exec connects any wrapper
// through a pipe, even one exposing Fd. Keep error tracking on Cobra output and
// injected writers, but pass terminal files directly to Bubble Tea.
func preserveFile(writer *checkedWriter) io.Writer {
	if file, ok := writer.Writer.(*os.File); ok {
		return file
	}
	return writer
}

func WebRoot(deps Dependencies) *cobra.Command {
	cmd := newWeb(deps)
	cmd.Use = "albedo-web"
	return cmd
}

func ACPRoot(deps Dependencies) *cobra.Command {
	cmd := acpCommand(deps.Application)
	cmd.Use = "albedo-acp"
	return cmd
}

func TUIRoot(deps Dependencies) *cobra.Command {
	cmd := &cobra.Command{Use: "albedo-tui", Short: "open the terminal client", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return open(cmd, deps, app.OpenOptions{Workspace: deps.Workspace})
	}}
	cmd.AddCommand(newOpen(deps), newResume(deps), newLogin(deps))
	return cmd
}

type rootPromptFlags struct {
	prompt      string
	session     string
	model       string
	rawWindow   string
	cyberAccess string
	persona     string
	timeout     time.Duration
}

func NewRoot(deps Dependencies) *cobra.Command {
	var flags rootPromptFlags
	root := &cobra.Command{Use: "albedo", Short: "open the terminal client or run a prompt from the command line", Args: cobra.NoArgs, SilenceErrors: true, SilenceUsage: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(newPair(deps))
	root.AddCommand(dispatch("acp", "serve Agent Client Protocol over stdio"), dispatch("web", "serve the browser client"), dispatch("tui", "open the terminal client"))
	root.Flags().StringVarP(&flags.prompt, "prompt", "p", "", "send a prompt and print the reply. Starts a session in the current folder unless you pass --session.")
	root.Flags().StringVarP(&flags.session, "session", "s", "", "send the prompt to an existing session")
	root.Flags().StringVarP(&flags.model, "model", "m", "", "model id or provider/model; requires --prompt")
	root.Flags().StringVar(&flags.persona, "persona", "", "persona id for a new session; requires --prompt")
	root.Flags().StringVar(&flags.cyberAccess, "cyber-access", "", "standard uses the normal session access mode. daybreak_blue requires an eligible account and model. Requires --prompt.")
	root.Flags().DurationVar(&flags.timeout, "timeout", 0, "stop the turn after this long (90s, 10m); unlimited when omitted")
	root.Flags().StringVarP(&flags.rawWindow, "context-window", "c", "", "context size used to decide when to compact, such as 100k or 150000. Requires --prompt.")
	root.RunE = func(cmd *cobra.Command, _ []string) error {
		return runRootCommand(cmd, deps, flags)
	}
	root.AddCommand(newPhoton(deps), newSessionCommand(deps), dispatch("resume", "reopen a session"), newSessions(deps), newModels(deps), newSend(deps), newStop(deps), newDaemon(deps), newStorage(deps), newWorktrees(deps), dispatch("login", "sign in or add an API key"), newPersonas(deps), newProxy(deps))
	return root
}

func runRootCommand(cmd *cobra.Command, deps Dependencies, flags rootPromptFlags) error {
	if !cmd.Flags().Changed("prompt") {
		if err := rejectPromptOnlyFlags(cmd); err != nil {
			return err
		}
		return component.Exec("tui", "albedo", nil)
	}
	access, err := parseCyberAccess(cmd, flags.cyberAccess)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("timeout") && flags.timeout <= 0 {
		return errors.New("--timeout must be positive, such as 90s or 10m")
	}
	var window int64
	if cmd.Flags().Changed("context-window") {
		parsed, parseErr := daemon.ParseTokenWindow(flags.rawWindow)
		if parseErr != nil {
			return errors.New("--context-window must be a positive token count, such as 100k or 150000")
		}
		window = parsed
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result, err := deps.Application.RunPrompt(ctx, app.PromptOptions{
		Prompt:        flags.prompt,
		SessionID:     flags.session,
		Workspace:     deps.Workspace,
		Model:         flags.model,
		Persona:       flags.persona,
		CyberAccess:   access.value,
		Timeout:       flags.timeout,
		ContextWindow: window,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Answer)
	return err
}

func rejectPromptOnlyFlags(cmd *cobra.Command) error {
	for _, name := range []string{"session", "model", "persona", "timeout", "context-window", "cyber-access"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s requires --prompt", name)
		}
	}
	return nil
}

func dispatch(name, description string) *cobra.Command {
	return &cobra.Command{Use: name, Short: description, DisableFlagParsing: true, RunE: func(_ *cobra.Command, args []string) error {
		role, args := companionArgs(name, args)
		return component.Exec(role, companionDisplayName(name, role), args)
	}}
}

func companionDisplayName(command, role string) string {
	if command == role {
		return "albedo " + command
	}
	return "albedo"
}

func commandUsageError(cmd *cobra.Command, err error) error {
	return fmt.Errorf("%w\nRun %s --help for usage", err, cmd.CommandPath())
}

func addArgumentHelp(cmd *cobra.Command) {
	if validate := cmd.Args; validate != nil {
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if err := validate(cmd, args); err != nil {
				return commandUsageError(cmd, err)
			}
			return nil
		}
	}
	for _, child := range cmd.Commands() {
		addArgumentHelp(child)
	}
}

func companionArgs(name string, args []string) (string, []string) {
	if name == "new" || name == "resume" || name == "login" {
		return "tui", append([]string{name}, args...)
	}
	return name, args
}

func open(cmd *cobra.Command, deps Dependencies, options app.OpenOptions) error {
	options.Terminal = deps.Terminal.Capable
	prepared, err := deps.Application.PrepareOpen(cmd.Context(), options)
	if err != nil {
		return err
	}
	if options.Terminal {
		return deps.Terminal.Open(cmd.Context(), prepared)
	}
	var id *string
	if prepared.Selected != nil {
		id = &prepared.Selected.ID
	}
	if prepared.Sessions == nil {
		prepared.Sessions = []daemon.Session{}
	}
	return writeJSON(cmd.OutOrStdout(), struct {
		Session  *string          `json:"session,omitempty"`
		Sessions []daemon.Session `json:"sessions"`
	}{id, prepared.Sessions}, false)
}

//nolint:forbidigo // writeJSON is a JSON serialization boundary wrapping json.Marshal
func writeJSON(writer io.Writer, value any, indent bool) error {
	var data []byte
	var err error
	if indent {
		data, err = json.MarshalIndent(value, "", "  ")
	} else {
		data, err = json.Marshal(value)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(writer, string(data))
	return err
}

func newOpen(deps Dependencies) *cobra.Command {
	var cyberAccess string
	command := &cobra.Command{Use: "new [workspace]", Short: "start a fresh session", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		access, err := parseCyberAccess(cmd, cyberAccess)
		if err != nil {
			return err
		}
		workspace := deps.Workspace
		if len(args) > 0 {
			workspace = args[0]
		}
		return open(cmd, deps, app.OpenOptions{Workspace: workspace, Fresh: true, CyberAccess: access.value})
	}}
	command.Flags().StringVar(&cyberAccess, "cyber-access", "", "standard uses the normal session access mode. daybreak_blue requires an eligible account and model.")
	return command
}

type cyberAccessFlag struct {
	value *string
}

// parseCyberAccess validates before any connection or session side effect.
func parseCyberAccess(cmd *cobra.Command, raw string) (cyberAccessFlag, error) {
	if !cmd.Flags().Changed("cyber-access") {
		return cyberAccessFlag{}, nil
	}
	switch raw {
	case "standard":
		return cyberAccessFlag{value: new("")}, nil
	case "daybreak_blue":
		return cyberAccessFlag{value: new(raw)}, nil
	default:
		return cyberAccessFlag{}, errors.New("--cyber-access must be daybreak_blue or standard")
	}
}

func newResume(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "resume [session]", Short: "reopen a session by ID or prefix, or the newest one in cwd", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return open(cmd, deps, app.OpenOptions{Latest: true, Workspace: deps.Workspace})
		}
		return open(cmd, deps, app.OpenOptions{SessionID: args[0], Workspace: deps.Workspace})
	}}
}

func newSessions(deps Dependencies) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{Use: "sessions", Short: "list sessions, or read and send to one", Long: `List sessions. The ID column is shortened: every command that takes a <session>
accepts the full ID or any prefix that matches only one session.

To work with a session from a script or another agent, use "sessions send" to give
it a message and "sessions read" to see what it said.`, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		result, err := deps.Application.RootSessions(cmd.Context())
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSON(cmd.OutOrStdout(), slices.DeleteFunc(result, func(s daemon.Session) bool { return s.Archived }), true)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), sessionListing(result, time.Now()))
		return err
	}}
	command.Flags().BoolVar(&asJSON, "json", false, "print sessions as JSON")
	command.AddCommand(newSessionRead(deps), newSend(deps))
	return command
}

func newSessionRead(deps Dependencies) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{Use: "read <session> [turns]", Short: "print a session's newest turns (default 1)", Long: `Print the newest turns of a session: each user message, the tools it ran, and the
reply. <session> is a full ID or a unique prefix. [turns] is how many turns to
print, newest last; the default is 1.

Only finished work is shown. While the session is still working the output ends
with a [running] line; read again later for the rest.`, Example: `  albedo sessions read fdf9c339
  albedo sessions read fdf9c339 3 --json`, Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		turns := 1
		if len(args) == 2 {
			parsed, err := strconv.Atoi(args[1])
			if err != nil || parsed < 1 {
				return fmt.Errorf("turns must be a positive number, got %q", args[1])
			}
			turns = parsed
		}
		result, err := deps.Application.Read(cmd.Context(), args[0], turns)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSON(cmd.OutOrStdout(), result, true)
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), renderTurns(result))
		return err
	}}
	command.Flags().BoolVar(&asJSON, "json", false, "print the turns as JSON")
	return command
}

// renderTurns prints what was said and done, one block per event, ending with
// whether the session is still working.
func renderTurns(result app.SessionTurns) string {
	var out strings.Builder
	for _, event := range result.Events {
		switch event.Type {
		case daemon.EventUser:
			fmt.Fprintf(&out, "[user] %s\n", event.Text)
		case daemon.EventMessage:
			fmt.Fprintf(&out, "[assistant] %s\n", event.Text)
		case daemon.EventTool:
			fmt.Fprintf(&out, "[tool] %s\n", event.ToolName)
		case daemon.EventError, daemon.EventNote:
			fmt.Fprintf(&out, "[%s] %s\n", event.Type, event.Text)
		case daemon.EventInterrupted:
			out.WriteString("[interrupted]\n")
		case daemon.EventReset, daemon.EventRetry, daemon.EventText,
			daemon.EventTurnMembership, daemon.EventTurnCompleted,
			daemon.EventThinking, daemon.EventCompacted, daemon.EventToolProgress,
			daemon.EventUsage, daemon.EventKernel, daemon.EventGlances,
			daemon.EventInvalidate, daemon.EventCommitted,
			daemon.EventShellCommand, daemon.EventSideQuestion:
		}
	}
	if result.Running {
		out.WriteString("[running] this session is still working; read again for more\n")
	}
	return out.String()
}

func newModels(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "models", Short: "list models for configured providers, one provider/model per line", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		models, err := deps.Application.Models(cmd.Context())
		if err != nil {
			return err
		}
		for _, model := range models {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), model); err != nil {
				return err
			}
		}
		return nil
	}}
}

func newSend(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "send <session> <prompt>", Short: "send a message to a session without waiting for the reply", Long: `Send <prompt> to a session and return at once; it does not wait for the reply.
<session> is a full ID or a unique prefix. A message sent while the session is
busy is queued. To see the answer, run "albedo sessions read <session>" until it
no longer ends with a [running] line, or use "albedo --prompt ... --session <id>"
to send and wait in one step.`, Example: `  albedo send fdf9c339 "run the tests"
  albedo sessions send fdf9c339 "run the tests"`, Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 2 {
			return fmt.Errorf("%s needs a session ID or unique prefix and a prompt", cmd.CommandPath())
		}
		return nil
	}, RunE: func(cmd *cobra.Command, args []string) error {
		result, err := deps.Application.Send(cmd.Context(), args[0], args[1])
		if err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), result, false)
	}}
}

func newStop(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "stop <session>", Short: "interrupt work in a session", Long: "Interrupt the turn a session is running. <session> is a full ID or a unique prefix.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		result, err := deps.Application.Stop(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), result, false)
	}}
}

func newDaemon(deps Dependencies) *cobra.Command {
	var stop, kernels, serve bool
	command := &cobra.Command{Use: "daemon", Short: "start the daemon if needed and print its address, stop it, or manage its user service", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if serve {
			if stop || kernels || deps.Lifecycle == nil {
				return errors.New("--serve requires the daemon service entry point without stop flags")
			}
			return deps.Lifecycle.Serve(cmd.Context())
		}
		if kernels && !stop {
			return errors.New("--kernels goes with --stop")
		}
		if stop && deps.Lifecycle != nil {
			return deps.Lifecycle.Stop(cmd.Context(), kernels)
		}
		if stop {
			return deps.Application.StopDaemon(cmd.Context(), kernels)
		}
		conn, err := deps.Application.Connect(cmd.Context())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Daemon running at 127.0.0.1:%d. To stop it, run albedo daemon --stop.\n", conn.Port())
		return err
	}}
	command.Flags().BoolVar(&stop, "stop", false, "stop the running daemon and wait for it to exit")
	command.Flags().BoolVar(&kernels, "kernels", false, "with --stop, also shut down Python kernels and end their running jobs. Albedo saves variables it can restore when the kernels start again.")
	command.Flags().BoolVar(&serve, "serve", false, "run the daemon in this process")
	_ = command.Flags().MarkHidden("serve")
	command.AddCommand(newDaemonInstall(deps), newDaemonUninstall(deps), newDaemonStatus(deps))
	return command
}

func newDaemonInstall(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "install", Short: "install or refresh the daemon user service", Long: "Install or refresh the daemon's systemd user service on Linux or GUI LaunchAgent on macOS. A new installation can start the daemon. Refreshing a loaded service leaves it running or stopped. Set ALBEDO_DAEMON to a packaged daemon. Checkout and AppImage launchers are unsupported.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if deps.Lifecycle == nil {
			return errors.New("daemon service controls are unavailable")
		}
		message, err := deps.Lifecycle.Install(cmd.Context())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
		return err
	}}
}

func newDaemonUninstall(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "uninstall", Short: "remove the daemon user service", Long: "Remove the registered service. On macOS, unloading the service can also interrupt a replacement that starts under the same launchd label. Albedo refuses to remove externally managed service definitions and keeps saved disabled settings.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if deps.Lifecycle == nil {
			return errors.New("daemon service controls are unavailable")
		}
		message, err := deps.Lifecycle.Uninstall(cmd.Context())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
		return err
	}}
}

func newDaemonStatus(deps Dependencies) *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{Use: "status", Short: "show the daemon and user service status", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return runDaemonStatus(cmd, deps, jsonOutput)
	}}
	command.Flags().BoolVar(&jsonOutput, "json", false, "print service status as JSON")
	return command
}

func runDaemonStatus(cmd *cobra.Command, deps Dependencies, jsonOutput bool) error {
	if deps.Lifecycle == nil {
		return errors.New("daemon service controls are unavailable")
	}
	status, err := deps.Lifecycle.Status(cmd.Context())
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(cmd.OutOrStdout(), status, false)
	}
	_, err = fmt.Fprint(cmd.OutOrStdout(), formatDaemonStatus(status))
	return err
}

func formatDaemonStatus(status localdaemon.ServiceStatus) string {
	var output strings.Builder
	if status.Pid > 0 {
		fmt.Fprintf(&output, "daemon: running, pid %d\n", status.Pid)
	} else {
		output.WriteString("daemon: not running\n")
	}
	fmt.Fprintln(&output, "service: "+describeDaemonServiceClass(status))
	if status.Class != localdaemon.NoService && status.Unit != "" {
		fmt.Fprintln(&output, "unit: "+status.Unit)
	}
	if status.Note != "" {
		fmt.Fprintln(&output, status.Note)
	}
	if status.Problem != "" {
		fmt.Fprintln(&output, status.Problem)
	}
	return output.String()
}

func describeDaemonServiceClass(status localdaemon.ServiceStatus) string {
	switch status.Class {
	case localdaemon.NoService:
		if status.Unit == "" {
			return "not available on this platform"
		}
		return "not installed"
	case localdaemon.ManagedService:
		if status.Manager == "launchd" {
			return "running under launchd"
		}
		return "running under systemd"
	case localdaemon.ServiceIdle:
		if status.State == "failed" {
			return "failed"
		}
		return "installed, stopped"
	case localdaemon.StandaloneBeside:
		return "installed. The daemon is running independently."
	case localdaemon.ServiceRetrying:
		return "retrying; launchd may restart the daemon"
	case localdaemon.ServiceTransition:
		return "starting or stopping"
	case localdaemon.UnsafeService:
		return "configuration or daemon identity is unsupported"
	case localdaemon.UnloadedService:
		if status.Manager == "launchd" {
			return "installed, not loaded by launchd"
		}
		return "installed, not loaded by systemd"
	case localdaemon.UnknownService:
		if status.Manager == "launchd" {
			return "launchd state is unsupported or unavailable"
		}
		return "systemd user manager is unavailable"
	default:
		return ""
	}
}

func newLogin(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "login [name]", Short: "sign in or add an API key", Long: "Open accounts to sign in or add an API key. Pass a name to select a saved setup, start a supported provider sign-in, or set up a new OpenAI-compatible endpoint.", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !deps.Terminal.Capable {
			return errors.New("run albedo login in a terminal so you can enter your API key without displaying it")
		}
		name := ""
		if len(args) > 0 {
			name = args[0]
		}
		prepared, err := deps.Application.PrepareLogin(cmd.Context())
		if err != nil {
			return err
		}
		return deps.Terminal.Login(cmd.Context(), prepared, deps.Workspace, name)
	}}
}

func acpCommand(service *app.Service) *cobra.Command {
	return &cobra.Command{Use: "acp", Short: "serve Agent Client Protocol over stdio", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		// The adapter owns its stdout writes and their failures. A write the
		// editor stopped reading blocks forever; through the checked wrapper
		// it would hold the lock Execute needs to finish, so the adapter
		// could never exit.
		output := cmd.OutOrStdout()
		if checked, ok := output.(*checkedWriter); ok {
			output = preserveFile(checked)
		}
		return acp.Run(cmd.Context(), cmd.InOrStdin(), output, cmd.ErrOrStderr(), "dev", acp.AppConnector(service))
	}}
}

func newSessionCommand(deps Dependencies) *cobra.Command {
	var prompt, persona, model, cyberAccess string
	cmd := &cobra.Command{Use: "new [workspace]", Short: "start a fresh session", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("prompt") {
			if cmd.Flags().Changed("persona") || cmd.Flags().Changed("model") {
				return errors.New("--persona and --model require --prompt")
			}
			forwarded := append([]string{"new"}, args...)
			if cmd.Flags().Changed("cyber-access") {
				forwarded = append(forwarded, "--cyber-access", cyberAccess)
			}
			return component.Exec("tui", "albedo", forwarded)
		}
		if prompt == "" {
			return errors.New("--prompt must not be empty")
		}
		access, err := parseCyberAccess(cmd, cyberAccess)
		if err != nil {
			return err
		}
		workspace := deps.Workspace
		if len(args) > 0 {
			workspace = args[0]
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		result, err := deps.Application.RunPrompt(ctx, app.PromptOptions{Prompt: prompt, Workspace: workspace, Persona: persona, Model: model, CyberAccess: access.value})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Answer)
		return err
	}}
	cmd.Flags().StringVarP(&prompt, "prompt", "p", "", "first prompt to send")
	cmd.Flags().StringVar(&persona, "persona", "", "persona id to pin to the new session")
	cmd.Flags().StringVarP(&model, "model", "m", "", "model id or provider/model (overrides the persona default)")
	cmd.Flags().StringVar(&cyberAccess, "cyber-access", "", "daybreak_blue or standard")
	return cmd
}

func sessionListing(sessions []daemon.Session, now time.Time) string {
	var listing strings.Builder
	writer := tabwriter.NewWriter(&listing, 0, 4, 2, ' ', 0)
	visible := false
	for _, session := range sessions {
		if session.Archived {
			continue
		}
		if !visible {
			_, _ = fmt.Fprintln(writer, "ID\tTITLE\tWORKSPACE\tLAST ASSISTANT")
			visible = true
		}
		title := presentation.SessionText(session.Title)
		title = strings.TrimSpace(title)
		if title == "" {
			title = "session name unavailable"
		}
		prefixLength := min(8, len(session.ID))
		for _, other := range sessions {
			if other.ID == session.ID {
				continue
			}
			for prefixLength < len(session.ID) && strings.HasPrefix(other.ID, session.ID[:prefixLength]) {
				prefixLength++
			}
		}
		shortID := session.ID[:prefixLength]
		workspace := presentation.SessionText(strings.TrimSpace(session.Workspace))
		if workspace == "" {
			workspace = "—"
		}
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", shortID, title, workspace, presentation.AssistantAge(session.LastAssistantAt, now))
	}
	if !visible {
		return "no sessions"
	}
	_ = writer.Flush()
	return strings.TrimRight(listing.String(), "\n")
}
