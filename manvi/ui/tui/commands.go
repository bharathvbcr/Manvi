package tui

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// uiCommands are the commands this package answers itself, with no harness
// involved.
//
// They are listed rather than only handled because a command that appears in
// neither menu is a command an operator has to already know exists. /sessions
// and /theme were exactly that: implemented, reachable by typing the name in
// full, and absent from the palette and the completion dropdown that are the
// only two places anyone goes looking.
var uiCommands = []CommandSpec{
	{
		Name:      "settings",
		ArgPolicy: ArgsNone,
		Summary:   "browse settings and origins",
		Detail:    "Browse every setting, its current value, and where each value came from.",
	},
	{
		Name:      "sessions",
		ArgPolicy: ArgsNone,
		Summary:   "switch between open sessions",
		Detail:    "Switch between open sessions (Ctrl+S).",
	},
	{
		Name:      "inspector",
		Args:      "[on|off]",
		ArgPolicy: ArgsToggleOnOff,
		Summary:   "toggle right-hand inspector drawer",
		Detail:    "Toggle the right-hand thinking, steps, diffs, and info drawer (Ctrl+B).",
	},
	{
		Name:      "stack",
		Args:      "[on|off]",
		ArgPolicy: ArgsToggleOnOff,
		Summary:   "toggle stacked work capsules",
		Detail:    "Toggle stacked turn work capsules vs full verbose stream (Ctrl+O; in the prompt it expands a paste first).",
	},
	{Name: "verbose", Args: "[on|off]", ArgPolicy: ArgsToggleOnOff,
		Summary: "toggle verbose transcript notices",
		Detail:  "Show or hide routine index and provenance notices in the transcript (Alt+V)."},
	// /quiet is the same switch seen from the other side, so it has its own
	// row rather than an alias: an alias is a second spelling of a command
	// (cls for clear), and its usage line is the command's own, so
	// "/quiet on" would have read as "/verbose on". Here on means quiet.
	{Name: "quiet", Args: "[on|off]", ArgPolicy: ArgsToggleOnOff,
		Summary: "hide routine transcript notices",
		Detail:  "Hide (on) or show (off) routine index and provenance notices; the inverse of /verbose (Alt+V)."},
	{
		Name:      "attach",
		Args:      "PATH",
		ArgPolicy: ArgsCustom,
		Summary:   "attach an image file to the prompt",
		Detail:    "Attach a PNG, JPEG, GIF, or WebP image (up to 4 images, 8 MiB each) to the current prompt.",
	},
	{
		Name:      "edit",
		ArgPolicy: ArgsNone,
		Summary:   "compose prompt in external editor",
		Detail:    "Compose the current prompt in $VISUAL / $EDITOR (Alt+E / F4).",
	},
	{
		Name:      "multiline",
		Args:      "[on|off]",
		ArgPolicy: ArgsToggleOnOff,
		Summary:   "toggle multiline composer mode",
		Detail:    "Toggle multiline composer mode so Enter inserts a newline (Alt+M).",
	},
	{
		Name:      "queue",
		Args:      "[send | edit | clear]",
		ArgPolicy: ArgsCustom,
		Summary:   "manage queued follow-up prompts",
		Detail:    "Inspect, resume, edit, or clear queued follow-up prompts.",
	},
	{
		Name:      "suggestions",
		ArgPolicy: ArgsNone,
		Summary:   "review suggested shell commands",
		Detail:    "Alt+R reviews commands. Alt+C copies a single suggestion or opens the picker. Enter drafts a run request.",
	},
	{
		Name:      "view",
		Aliases:   []string{"open"},
		Args:      "PATH[:LINE]",
		ArgPolicy: ArgsCustom,
		Summary:   "view a workspace file or artifact",
		Detail:    "Open a workspace file in the modal file viewer. Optional :LINE jumps to that line (alias: /open).",
	},
	{
		Name:      "commands",
		ArgPolicy: ArgsNone,
		Summary:   "browse and copy shell commands",
		Detail:    "Search and copy pending approval, executed tool, and suggested shell commands (Alt+X). Enter copies; Tab drafts.",
	},
	{
		Name:      "copy",
		ArgPolicy: ArgsNone,
		Summary:   "open smart copy menu",
		Detail:    "Open the smart copy menu for replies, code blocks, diffs, and thinking.",
	},
	{
		Name:      "theme",
		ArgPolicy: ArgsNone,
		Summary:   "choose color palette",
		Detail:    "Choose a colour palette: dark, light, terminal, or plain (Ctrl+Y).",
	},
	{
		Name:      "help",
		ArgPolicy: ArgsNone,
		Summary:   "show keyboard shortcuts and help",
		Detail:    "Show keyboard shortcuts and slash commands (F1).",
	},
	{
		Name:      "clear",
		Aliases:   []string{"cls"},
		ArgPolicy: ArgsNone,
		Summary:   "clear this transcript",
	},
	{
		Name:      "quit",
		Aliases:   []string{"exit"},
		ArgPolicy: ArgsNone,
		Summary:   "leave manvi",
		Detail:    "Exit manvi (Ctrl+Q).",
	},
}

// menuCommands is what the palette and the completion dropdown list: the
// host's commands, plus the ones this package answers that the host does not
// already declare.
func (a *App) menuCommands() []CommandSpec {
	var specs []CommandSpec
	seen := map[string]bool{}
	if a.Host != nil {
		for _, spec := range a.Host.Commands() {
			specs = append(specs, spec)
			seen[spec.Name] = true
		}
	}
	for _, spec := range uiCommands {
		if !seen[spec.Name] {
			specs = append(specs, spec)
		}
	}
	return specs
}

func commandMatchesName(spec CommandSpec, name string) bool {
	return spec.Name == name || slices.Contains(spec.Aliases, name)
}

func uiCommandSpec(name string) (CommandSpec, bool) {
	for _, spec := range uiCommands {
		if commandMatchesName(spec, name) {
			return spec, true
		}
	}
	return CommandSpec{}, false
}

// commandSpec finds a command's declared shape, or reports that neither the
// host nor this package offers it.
func (a *App) commandSpec(name string) (CommandSpec, bool) {
	for _, spec := range a.menuCommands() {
		if commandMatchesName(spec, name) {
			return spec, true
		}
	}
	return CommandSpec{}, false
}

// openSettings shows every harness setting as a list that can be navigated.
func (a *App) openSettings() []Effect {
	if a.Host == nil {
		return nil
	}
	specs := a.Host.Settings()
	if len(specs) == 0 {
		a.setNotice("this harness reports no settings", StatusWarn)
		return nil
	}
	a.overlay = SettingsOverlay(specs)
	return nil
}

// settingSpec finds a setting by key from the host's current report.
func (a *App) settingSpec(key string) (SettingSpec, bool) {
	if a.Host == nil {
		return SettingSpec{}, false
	}
	for _, s := range a.Host.Settings() {
		if s.Key == key {
			return s, true
		}
	}
	return SettingSpec{}, false
}

// takesArgs reports whether this command declares any arguments.
func (a *App) takesArgs(name string) bool {
	spec, ok := a.commandSpec(name)
	return ok && spec.Args != ""
}

// requiresArgs reports whether a command cannot run bare: its usage has no
// form made only of bracketed, optional groups.
func (a *App) requiresArgs(name string) bool {
	spec, ok := a.commandSpec(name)
	return ok && !argsAllOptional(spec.Args)
}

// argsAllOptional reports whether a usage can be run with no argument: it is
// empty, or one of its top-level alternatives ("a | b") is made only of
// bracketed groups. "[a] REQUIRED" needs REQUIRED; "[--all] | set KEY VALUE"
// runs bare as its first form.
func argsAllOptional(args string) bool {
	if strings.TrimSpace(args) == "" {
		return true
	}
	depth, start := 0, 0
	var alts []string
	for i, r := range args {
		switch r {
		case '[':
			depth++
		case ']':
			depth--
		case '|':
			if depth == 0 {
				alts = append(alts, args[start:i])
				start = i + 1
			}
		}
	}
	alts = append(alts, args[start:])
	for _, alt := range alts {
		if onlyBracketed(strings.TrimSpace(alt)) {
			return true
		}
	}
	return false
}

// onlyBracketed reports whether s is one or more "[...]" groups and spaces.
func onlyBracketed(s string) bool {
	if s == "" {
		return false
	}
	depth := 0
	for _, r := range s {
		switch {
		case r == '[':
			depth++
		case r == ']':
			depth--
		case depth == 0 && r != ' ':
			return false
		}
	}
	return depth == 0
}

// armCommand puts a command that takes arguments into the composer instead of
// running it bare.
//
// It refuses to overwrite a draft. The palette is reachable with half a prompt
// already typed, and silently replacing that text with "/lease " would destroy
// work to save a keystroke — so the draft wins and the operator is told why.
func (a *App) armCommand(name string) []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	spec, _ := a.commandSpec(name)
	if !v.Prompt.Empty() {
		a.setNotice("/"+name+" takes "+spec.Args+" — draft kept; press esc to clear", StatusWarn)
		return nil
	}
	v.Focus = CtxPrompt
	v.Prompt.SetValue("/" + name + " ")
	a.setNotice("/"+name+" "+spec.Args+" — enter sends it", StatusInfo)
	return nil
}

// armSetting writes the command that would move a setting into the composer,
// with its current value and legal values on the shortcut bar.
//
// It arms rather than sets, and that is the design rather than a shortcut.
// Every move then goes through /flags set, which is the one place that
// validates the value, refuses a startup flag, says which direction a safety
// flag moved, reloads what the change invalidated, and writes the whole thing
// into the transcript. A picker that flipped policy.file.mode with one keypress
// would be a second way to change a setting, and the second way is the one with
// no record.
func (a *App) armSetting(key string) []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	spec, ok := a.settingSpec(key)
	if !ok {
		a.setNotice("no setting "+key, StatusWarn)
		return nil
	}
	if spec.Mutable == "startup" {
		// Named rather than armed. The registry is sealed once boot completes,
		// so the command this would compose is certain to be refused, and a
		// picker that spends the operator's keystroke on a guaranteed failure
		// is a picker they stop trusting.
		a.setNotice(key+" is startup-only: "+spec.Value+" ("+spec.Origin+")", StatusWarn)
		return nil
	}
	if !v.Prompt.Empty() {
		a.setNotice("draft kept — press esc to clear, then choose "+key, StatusWarn)
		return nil
	}
	v.Focus = CtxPrompt
	v.Prompt.SetValue("/flags set " + key + " ")

	hint := key + " is " + spec.Value + " (" + spec.Origin + ")"
	if len(spec.Choices) > 0 {
		hint += " — one of [" + strings.Join(spec.Choices, ", ") + "]"
	}
	status := StatusInfo
	if spec.Safety {
		hint += " — safety setting"
		status = StatusWarn
	}
	a.setNotice(hint, status)
	return nil
}

// knownCommand reports whether a name runs: a host command, one of this
// face's own, or an alias of one.
func (a *App) knownCommand(name string) bool {
	if a.Host != nil {
		for _, spec := range a.Host.Commands() {
			if commandMatchesName(spec, name) {
				return true
			}
		}
	}
	_, ok := uiCommandSpec(name)
	return ok
}

// uiHelpRequested reports whether tokens ask for help: -h or --help anywhere
// before "--".
func uiHelpRequested(tokens []string) bool {
	for _, tok := range tokens {
		switch tok {
		case "--":
			return false
		case "-h", "--help":
			return true
		}
	}
	return false
}

func formatUICommandUsage(spec CommandSpec) string {
	usage := "usage: /" + spec.Name
	if spec.Args != "" {
		usage += " " + spec.Args
	}
	if spec.Summary != "" {
		usage += " — " + spec.Summary
	}
	return usage
}

// validateUIArgs enforces help interception and declarative ArgPolicy for a
// UI-handled slash command before any action runs.
func validateUIArgs(spec CommandSpec, args string) (toggleState *bool, notice string, kind StatusKind, stop bool) {
	tokens := strings.Fields(args)
	if uiHelpRequested(tokens) {
		return nil, formatUICommandUsage(spec), StatusInfo, true
	}
	if len(tokens) > 0 && tokens[0] == "--" {
		tokens = tokens[1:]
	}
	switch spec.ArgPolicy {
	case ArgsNone:
		if len(tokens) > 0 {
			return nil, "usage: /" + spec.Name + " (takes no arguments)", StatusWarn, true
		}
	case ArgsToggleOnOff:
		if len(tokens) == 0 {
			return nil, "", StatusNeutral, false
		}
		if len(tokens) == 1 {
			switch strings.ToLower(tokens[0]) {
			case "on":
				on := true
				return &on, "", StatusNeutral, false
			case "off":
				off := false
				return &off, "", StatusNeutral, false
			}
		}
		usage := "usage: /" + spec.Name
		if spec.Args != "" {
			usage += " " + spec.Args
		}
		return nil, usage, StatusWarn, true
	case ArgsCustom:
		return nil, "", StatusNeutral, false
	}
	return nil, "", StatusNeutral, false
}

func (a *App) runCommand(name, args string) []Effect {
	if a.Host != nil && !a.knownCommand(name) {
		a.setNotice("no command /"+name+" — ctrl+p to list", StatusWarn)
		return nil
	}
	var toggleState *bool
	if spec, ok := uiCommandSpec(name); ok {
		var notice string
		var kind StatusKind
		var stop bool
		toggleState, notice, kind, stop = validateUIArgs(spec, args)
		if stop {
			a.setNotice(notice, kind)
			return nil
		}
	}
	// Global UI commands work even when no session is open (e.g. on the empty
	// screen or during launch splash).
	switch name {
	case "quit", "exit":
		return a.quitCommand()
	case "help":
		a.overlay = HelpOverlay(a.menuCommands()...)
		return nil
	case "sessions":
		if len(a.views) == 0 {
			a.setNotice("no open sessions — ctrl+n to open one", StatusInfo)
			return nil
		}
		a.overlay = a.sessionsOverlay()
		return nil
	case "theme":
		a.overlay = ThemeOverlay(a.Theme.Name)
		return nil
	case "settings":
		return a.openSettings()
	case "view", "open":
		return a.runViewCommand(args)
	}

	v := a.Current()
	if v == nil {
		a.setNotice("/"+name+" requires an open session — ctrl+n to open one", StatusWarn)
		return nil
	}
	if v.Closing() {
		a.setNotice("session is closing", StatusWarn)
		return nil
	}
	switch name {
	case "clear", "cls":
		v.Scroll = v.Scroll.cleared()
		v.suggestedCount = 0
		return nil
	case "inspector":
		if toggleState != nil {
			a.setInspector(*toggleState)
		} else {
			a.toggleInspector()
		}
		return nil
	case "stack":
		if toggleState != nil {
			a.setStackWork(*toggleState)
		} else {
			a.toggleStackWork()
		}
		return nil
	case "verbose":
		if toggleState != nil {
			a.setTranscriptVerbosity(*toggleState)
		} else {
			a.toggleTranscriptVerbosity()
		}
		return nil
	case "quiet":
		// The inverse of /verbose: on hides the routine notices, off shows
		// them, and bare flips whichever is in force, as /verbose does.
		if toggleState != nil {
			a.setTranscriptVerbosity(!*toggleState)
		} else {
			a.toggleTranscriptVerbosity()
		}
		return nil
	case "attach":
		return a.runAttachCommand(v, args)
	case "edit":
		return a.launchExternalEditor()
	case "multiline":
		if toggleState != nil {
			a.setMultiline(*toggleState)
		} else {
			a.toggleMultiline()
		}
		return nil
	case "queue":
		return a.runQueueCommand(v, args)
	case "suggestions":
		a.openSuggestions(v)
		return nil
	case "commands":
		a.openCommands(v)
		return nil
	case "copy":
		if ov := CopyOverlay(v); ov != nil {
			a.overlay = ov
		} else {
			a.setNotice("nothing in this transcript to copy yet", StatusWarn)
		}
		return nil
	}

	// Everything above this line is answered by the UI and stays available
	// during a turn. Everything below is run by the harness, and the harness
	// runs one turn per session — a second one is dropped. The composer already
	// queues a prompt typed during a turn and says so; a slash command took a
	// different path, was dropped by the runner without a word, and looked from
	// here like the harness had hung.
	if v.Status.Busy {
		a.setNotice("/"+name+" needs an idle session — ctrl+c cancels turn", StatusWarn)
		return nil
	}
	return []Effect{EffectCommand{SessionID: v.ID, Name: name, Args: args}}
}

func (a *App) runQueueCommand(v *AgentView, args string) []Effect {
	sub := strings.ToLower(strings.TrimSpace(args))
	switch sub {
	case "clear":
		n := v.ClearQueue()
		if n == 0 {
			a.setNotice("queue is already empty", StatusInfo)
			return nil
		}
		unit := "prompts"
		if n == 1 {
			unit = "prompt"
		}
		a.setNotice("cleared "+itoa(n)+" queued "+unit, StatusInfo)
		return nil

	case "edit":
		if !v.Prompt.Empty() {
			a.setNotice("/queue edit — draft kept; press esc to clear", StatusWarn)
			return nil
		}
		next, images, ok := v.DequeueContent()
		if !ok {
			a.setNotice("queue is empty", StatusInfo)
			return nil
		}
		v.Focus = CtxPrompt
		v.Prompt.SetValue(next)
		for _, img := range images {
			if _, err := v.Prompt.InsertImage(ui.ImageAttachment{MediaType: img.MediaType, Data: img.Data}); err != nil {
				a.setNotice("/queue edit: an attached image was dropped: "+err.Error(), StatusWarn)
				return nil
			}
		}
		a.setNotice("loaded next queued prompt into composer", StatusInfo)
		return nil

	case "send":
		if len(v.queued) == 0 {
			v.SetQueuePaused(false)
			a.setNotice("queue is empty", StatusInfo)
			return nil
		}
		v.SetQueuePaused(false)
		if v.Status.Busy {
			a.setNotice("queue resumed — sends when this turn ends", StatusInfo)
			return nil
		}
		next, imgs, ok := v.DequeueContent()
		if !ok {
			return nil
		}
		return []Effect{EffectSubmit{SessionID: v.ID, Text: next, Images: NewImageList(imgs)}}

	case "":
		if len(v.queued) == 0 {
			a.setNotice("queue is empty", StatusInfo)
			return nil
		}
		if v.QueuePaused() && !v.Status.Busy {
			v.SetQueuePaused(false)
			if next, imgs, ok := v.DequeueContent(); ok {
				return []Effect{EffectSubmit{SessionID: v.ID, Text: next, Images: NewImageList(imgs)}}
			}
			return nil
		}
		if v.QueuePaused() {
			a.emitNotice(TopicQueuePaused, "queue paused ("+itoa(len(v.queued))+" waiting) — /queue send, /queue edit, or /queue clear", StatusInfo)
			return nil
		}
		a.emitNotice(TopicQueueStatus, itoa(len(v.queued))+" queued — /queue send, /queue edit, or /queue clear", StatusInfo)
		return nil

	default:
		a.setNotice("usage: /queue [send | edit | clear]", StatusWarn)
		return nil
	}
}

// loadImage opens an image the operator named by path. A live run reads the
// file; a Stage supplies openImage, so nothing drawn there comes from this disk.
func (a *App) loadImage(path string) (ui.ImageAttachment, error) {
	if a.openImage != nil {
		return a.openImage(path)
	}
	return ui.LoadImageFile(path)
}

func (a *App) runAttachCommand(v *AgentView, args string) []Effect {
	rawPath := strings.TrimSpace(args)
	if rawPath == "" {
		a.setNotice("usage: /attach PATH — attach a PNG, JPEG, GIF, or WebP image", StatusWarn)
		return nil
	}
	// Strip surrounding quotes if the operator quoted a path with spaces.
	rawPath = unquoteArg(rawPath)
	load := func(path string) (ui.ImageAttachment, error) {
		if !filepath.IsAbs(path) && a.Theme.WorkspaceRoot != "" {
			path = filepath.Join(a.Theme.WorkspaceRoot, path)
		}
		return a.loadImage(path)
	}
	// Reject UNC, Win32 device, and NT namespace paths before joining with
	// WorkspaceRoot or performing any filesystem I/O.
	if winpath.IsUNCOrDevicePath(rawPath) {
		a.setNotice("cannot attach image: UNC and device paths are not allowed", StatusWarn)
		return nil
	}
	var (
		att ui.ImageAttachment
		err error
	)
	if isURL := len(rawPath) > 7 && strings.EqualFold(rawPath[:7], "file://"); isURL {
		meant := shellPath(rawPath)
		if meant == rawPath || winpath.IsUNCOrDevicePath(meant) {
			a.setNotice("cannot attach image: invalid or non-local file URL", StatusWarn)
			return nil
		}
		rawPath = meant
		att, err = load(rawPath)
	} else {
		// As typed first, so a file whose name holds a "~" or a backslash is found.
		att, err = load(rawPath)
		if errors.Is(err, fs.ErrNotExist) {
			if meant := shellPath(rawPath); meant != rawPath && !winpath.IsUNCOrDevicePath(meant) {
				rawPath = meant
				att, err = load(rawPath)
			}
		}
	}
	if err != nil {
		a.setNotice("cannot attach image: "+err.Error(), StatusWarn)
		return nil
	}
	att.Source = rawPath
	chip, err := v.Prompt.InsertImage(att)
	if err != nil {
		a.setNotice("cannot attach image: "+err.Error(), StatusWarn)
		return nil
	}
	v.Focus = CtxPrompt
	a.emitNotice(TopicPaste, "attached "+chip, StatusInfo)
	return nil
}

// shellPath reads a path the way a shell or a file manager writes one, which is
// how a terminal types a file that is dropped on it: a file:// URL, a "~" for
// the home directory, blanks behind backslashes.
func shellPath(raw string) string {
	if winpath.IsUNCOrDevicePath(raw) {
		return raw
	}
	if len(raw) > 7 && strings.EqualFold(raw[:7], "file://") {
		u, err := url.Parse(raw)
		if err != nil || u.Path == "" || u.RawQuery != "" || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) {
			return raw
		}
		if winpath.IsUNCOrDevicePath(u.Path) {
			return raw
		}
		p := u.Path
		if runtime.GOOS == "windows" && len(p) > 2 && p[2] == ':' {
			p = filepath.FromSlash(p[1:])
		}
		if winpath.IsUNCOrDevicePath(p) {
			return raw
		}
		return p
	}
	rest, inHome := strings.CutPrefix(raw, "~/")
	if runtime.GOOS != "windows" && strings.Contains(rest, "\\") {
		var b strings.Builder
		for i := 0; i < len(rest); i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
			}
			b.WriteByte(rest[i])
		}
		rest = b.String()
	}
	if inHome {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
		return raw
	}
	return rest
}

func paletteNote(spec CommandSpec) string {
	var parts []string
	if d := strings.TrimSpace(spec.Detail); d != "" {
		parts = append(parts, d)
	}
	if len(spec.Aliases) > 0 {
		aliases := make([]string, len(spec.Aliases))
		for i, alias := range spec.Aliases {
			aliases[i] = "/" + strings.TrimPrefix(alias, "/")
		}
		prefix := "alias: "
		if len(aliases) > 1 {
			prefix = "aliases: "
		}
		parts = append(parts, prefix+strings.Join(aliases, ", "))
	}
	return strings.Join(parts, "\n")
}

func (a *App) openPalette() {
	var items []Item
	for _, spec := range a.menuCommands() {
		status := StatusNeutral
		if spec.Mutating {
			status = StatusWarn
		}
		detail := spec.Summary
		if spec.Args != "" {
			detail = spec.Args + "   " + detail
		}
		items = append(items, Item{
			Label:  "/" + spec.Name,
			Detail: detail,
			Value:  spec.Name,
			Status: status,
			Note:   paletteNote(spec),
		})
	}
	a.overlay = NewOverlay(OverlayPalette, "commands", items, true)
}

// refreshCompletion opens, updates, or closes the inline dropdown to match what
// the prompt currently holds.
func (a *App) refreshCompletion() {
	v := a.Current()
	if v == nil || a.Host == nil {
		return
	}
	if a.overlay != nil && a.overlay.Kind != OverlayComplete {
		return
	}
	if v.Approval() != nil || v.Focus != CtxPrompt {
		if a.overlay != nil && a.overlay.Kind == OverlayComplete {
			a.overlay = nil
		}
		return
	}
	trigger := v.Prompt.ActiveTrigger()
	if trigger.Kind == '/' {
		// A command list answers the whole word the caret is in, not the part
		// before the caret: "/us|e" is still a question about "use", and
		// moving the caret is not a new question.
		trigger.Query = strings.TrimPrefix(v.Prompt.wordFrom(trigger.Start), string(trigger.Kind))
	}
	if o := a.overlay; o != nil && o.Kind == OverlayComplete && trigger.Kind == '/' &&
		o.Trigger.Kind == trigger.Kind && o.Trigger.Start == trigger.Start && o.Trigger.Query == trigger.Query {
		// The caret moved and the word did not: rebuilding the list would drop
		// the row the operator had moved to, and Enter would then refuse it.
		o.Trigger = trigger
		return
	}
	switch trigger.Kind {
	case '/':
		var items []Item
		for _, spec := range a.menuCommands() {
			status := StatusNeutral
			if spec.Mutating {
				status = StatusWarn
			}
			// The usage hint, which CommandSpec.Args documents itself as being
			// "shown in the dropdown" and was shown only in the palette. A command
			// whose arguments are invisible where it is chosen is a command whose
			// arguments do not exist as far as the operator is concerned.
			detail := spec.Summary
			if spec.Args != "" {
				detail = spec.Args + "   " + detail
			}
			items = append(items, Item{
				Label: spec.Name, Detail: detail, Value: spec.Name, Status: status,
			})
		}
		o := NewOverlay(OverlayComplete, "commands", items, false)
		o.Trigger = trigger
		o.SetFilter(trigger.Query)
		if o.Empty() {
			a.overlay = nil
			return
		}
		a.overlay = o
	case '@', triggerFileArg:
		fc, ok := a.Host.(FileCompleter)
		if !ok {
			if a.overlay != nil && a.overlay.Kind == OverlayComplete {
				a.overlay = nil
			}
			return
		}
		files := fc.Files(trigger.Query)
		if len(files) == 0 {
			if a.overlay != nil && a.overlay.Kind == OverlayComplete {
				a.overlay = nil
			}
			return
		}
		items := make([]Item, 0, len(files))
		for _, f := range files {
			detail := ""
			if ui.HasImageExtension(f) {
				detail = "image"
			}
			items = append(items, Item{Label: f, Detail: detail, Value: f, Status: StatusInfo})
		}
		o := NewOverlay(OverlayComplete, "files", items, false)
		o.Trigger = trigger
		o.SetFilter(trigger.Query)
		if o.Empty() {
			a.overlay = nil
			return
		}
		a.overlay = o
	default:
		if a.overlay != nil && a.overlay.Kind == OverlayComplete {
			a.overlay = nil
		}
	}
}
