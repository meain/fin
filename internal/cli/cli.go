// Package cli is the command-line entry point. It parses flags, builds the
// agent and UI, runs one user turn, and returns an exit code.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/meain/fin/internal/agent"
	"github.com/meain/fin/internal/approval"
	"github.com/meain/fin/internal/config"
	"github.com/meain/fin/internal/export"
	"github.com/meain/fin/internal/fsutil"
	"github.com/meain/fin/internal/jsonui"
	"github.com/meain/fin/internal/provider"
	"github.com/meain/fin/internal/render"
	"github.com/meain/fin/internal/session"
	"github.com/meain/fin/internal/skill"
	"github.com/meain/fin/internal/tool"
	t "github.com/meain/fin/internal/types"
	"github.com/meain/fin/internal/ui"
	"golang.org/x/term"
)

// Run is the entry point. Pure imperative — main.go calls os.Exit(cli.Run()).
func Run() int {
	model := flag.String("model", "", "model to use (provider/model)")
	flag.StringVar(model, "m", "", "model to use (short)")
	configPath := flag.String("config", "", "path to config file")
	cont := flag.Bool("continue", false, "continue last session")
	flag.BoolVar(cont, "c", false, "continue last session (short)")
	sessionFlag := flag.String("session", "", "session UUID (for -continue or -export)")
	flag.StringVar(sessionFlag, "s", "", "session UUID (short)")
	name := flag.String("name", "", "named session (resumes if exists, creates if not)")
	flag.StringVar(name, "n", "", "named session (short)")
	sessions := flag.Bool("sessions", false, "list saved sessions")
	allSessions := flag.Bool("all", false, "show all sessions (with -sessions)")
	since := flag.String("since", "", "filter sessions by age: 1h, 2d, 1w (with -sessions)")
	exportFlag := flag.String("export", "", "export format: json, html, message")
	approve := flag.String("approve", "", "tool approval mode: all, safe, none")
	yolo := flag.Bool("yolo", false, "alias for -approve all")
	uiMode := flag.String("ui", "", "output mode: default, minimal, quiet, debug, json")
	match := flag.Bool("match", false, "search recent sessions and offer to continue a matching one")
	colorMode := flag.String("color", "auto", "color output: auto, always, never")
	maxTurns := flag.Int("max-turns", 0, "max agent loop iterations (overrides config)")
	promptFile := flag.String("f", "", "read prompt from file (for shebang scripts)")
	toolsFlag := flag.String("tools", "", "tools to enable: all, none, or comma-separated list (e.g. read,shell)")
	temp := flag.Bool("temp", false, "mark session as temporary; with -sessions, show only temp sessions")
	fork := flag.Bool("fork", false, "fork the current (or -s/-n) session into a new one and continue")
	secondaryModel := flag.String("secondary-model", "", "model for title generation (overrides config)")
	queue := flag.Bool("q", false, "queue a message into the running session's FIFO (uses positional args as message)")
	doctor := flag.Bool("doctor", false, "print diagnostic info: tools, models, skills, AGENTS.md files")
	migrate := flag.Bool("migrate", false, "rename existing session files to the current filename format")
	tag := flag.String("tag", "", "tag for this session; with -c or -sessions, filters by tag")
	repoFlag := flag.Bool("repo", false, "with -c or -sessions, filter to sessions in the current repo")
	noProject := flag.Bool("no-project", false, "skip project-specific AGENTS.md and skill directories")
	runningFlag := flag.Bool("running", false, "with -sessions, filter to sessions that are currently running")
	flag.StringVar(tag, "t", "", "tag (short)")
	usageFlag := flag.Bool("usage", false, "report token usage and estimated cost across sessions (honors -since, -t, -repo, -temp)")
	usageBy := flag.String("by", "model", "with -usage, group by: model, repo, tag, day, session")
	jsonOut := flag.Bool("json", false, "with -usage, force JSON output even on a terminal")
	flag.Parse()

	// currentRepo is the basename of the current git/jj repo root (or cwd if
	// neither VCS is detected), matching how sessions record their own Repo
	// at creation time. Only computed when -repo is actually used.
	currentRepo := ""
	if *repoFlag {
		cwd, _ := os.Getwd()
		currentRepo = fsutil.RepoName(cwd)
	}

	enabledTools, err := parseToolsFlag(*toolsFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		return 1
	}

	switch *colorMode {
	case "never":
		render.Disable()
	case "auto":
		if _, ok := os.LookupEnv("NO_COLOR"); ok || !term.IsTerminal(int(os.Stdout.Fd())) {
			render.Disable()
		}
	case "always":
		// colors stay enabled
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		return 1
	}
	if *noProject {
		cfg.Settings.ProjectFile = ""
	}

	if *migrate {
		return runMigrate()
	}

	if *doctor {
		printDoctor(cfg)
		return 0
	}

	if *usageFlag {
		return runUsage(*usageBy, *jsonOut, *since, *tag, currentRepo, *temp)
	}

	if *sessions {
		limit := 10
		if *allSessions {
			limit = -1
		}
		var sinceTime time.Time
		if *since != "" {
			t, err := session.ParseSince(*since)
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %s\n", err)
				return 1
			}
			sinceTime = t
		}
		printSessions(limit, sinceTime, *tag, currentRepo, *runningFlag, *temp)
		return 0
	}

	loadSession := func() (*session.Session, error) {
		if *name != "" {
			return session.LoadByName(*name)
		}
		if *sessionFlag != "" {
			// Try as numeric index first
			if idx, err := strconv.Atoi(*sessionFlag); err == nil {
				return session.LoadByIndex(idx)
			}
			// Try as UUID prefix, then fall back to name
			if sess, err := session.LoadByID(*sessionFlag); err == nil {
				return sess, nil
			}
			return session.LoadByName(*sessionFlag)
		}
		if *temp {
			return session.LoadLastTemp()
		}
		if *tag != "" || *repoFlag {
			return session.LoadLastWithFilter(*tag, currentRepo)
		}
		return session.LoadLast()
	}

	if *queue {
		msg := strings.Join(flag.Args(), " ")

		if stat, _ := os.Stdin.Stat(); stat.Mode()&os.ModeCharDevice == 0 {
			if data, err := io.ReadAll(os.Stdin); err == nil && len(data) > 0 {
				pipedInput := string(data)
				if msg != "" {
					msg = msg + "\n\n" + pipedInput
				} else {
					msg = pipedInput
				}
			}
		}

		if msg == "" {
			fmt.Fprintf(os.Stderr, "usage: fin -q \"message\"\n")
			return 1
		}
		sess, err := loadSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue: %v\n", err)
			return 1
		}

		fifoPath := fifoPathForSession(sess.ID)
		// Open O_WRONLY|O_NONBLOCK: a plain O_WRONLY open blocks until a
		// reader is present, so a stale FIFO left behind by a crashed/killed
		// `fin` process (no live reader) would hang this command forever.
		// With O_NONBLOCK, an open with no reader fails fast with ENXIO,
		// which is exactly the "no active session" case we want to report.
		fd, err := syscall.Open(fifoPath, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue: no active session (FIFO not found: %s)\n", fifoPath)
			return 1
		}
		// A reader is connected, so drop O_NONBLOCK before writing: we want
		// the write itself to block/retry normally rather than risk EAGAIN
		// on a short message.
		_ = syscall.SetNonblock(fd, false)
		wf := os.NewFile(uintptr(fd), fifoPath)
		defer wf.Close()
		// Messages are framed as one JSON string per line so multi-line
		// messages (e.g. piped stdin) arrive as a single message. The
		// exclusive lock keeps concurrent senders' writes from interleaving
		// when a message exceeds PIPE_BUF.
		_ = syscall.Flock(fd, syscall.LOCK_EX)
		if _, err := wf.Write(encodeQueueMessage(msg)); err != nil {
			fmt.Fprintf(os.Stderr, "queue: write: %v\n", err)
			return 1
		}
		return 0
	}

	if *exportFlag != "" {
		sess, err := loadSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", err)
			return 1
		}
		switch *exportFlag {
		case "json":
			export.JSON(sess, os.Stdout)
		case "html":
			export.HTML(sess, os.Stdout)
		case "message":
			for i := len(sess.Messages) - 1; i >= 0; i-- {
				if sess.Messages[i].Role == t.RoleAssistant && sess.Messages[i].Content != "" {
					fmt.Println(sess.Messages[i].Content)
					return 0
				}
			}
			fmt.Fprintf(os.Stderr, "no assistant message found\n")
			return 1
		default:
			fmt.Fprintf(os.Stderr, "unknown export format: %s (use json, html, or message)\n", *exportFlag)
			return 1
		}
		return 0
	}

	approveMode := *approve
	if *yolo {
		approveMode = "all"
	}
	if approveMode == "" {
		approveMode = cfg.Settings.Approve
	}
	cfg.Settings.Approve = approveMode
	app := approval.Build(approveMode, cfg.Tools)

	if *maxTurns > 0 {
		cfg.Settings.MaxTurns = *maxTurns
	}

	modelExplicit := *model != ""
	modelStr := *model
	if modelStr == "" {
		modelStr = cfg.Models.Primary
	}
	if *secondaryModel != "" {
		cfg.Models.Secondary = *secondaryModel
	}

	uiSetting := cfg.Settings.UI
	if *uiMode != "" {
		uiSetting = *uiMode
	}
	outMode := ui.ParseOutputMode(uiSetting)

	// jsonMode drives a machine-readable JSONL frontend (GUI apps). stdin is
	// reserved for approval replies, so piped-input detection is skipped below.
	// Honored from both -ui and settings.ui.
	jsonMode := uiSetting == "json"

	// Auto-detect piped stdout: suppress chrome, only stream response text.
	// Explicit -ui flag overrides this.
	piped := *uiMode == "" && !term.IsTerminal(int(os.Stdout.Fd()))

	// newUI builds the active frontend. Both concrete UIs satisfy this.
	newUI := func() interface {
		agent.UIWriter
		Close()
	} {
		if jsonMode {
			return jsonui.New()
		}
		return ui.New(nil, outMode, piped)
	}

	skills := skill.Discover(cfg, *noProject)

	args := flag.Args()

	var pipedInput string
	if !jsonMode {
		if stat, _ := os.Stdin.Stat(); stat.Mode()&os.ModeCharDevice == 0 {
			data, err := io.ReadAll(os.Stdin)
			if err == nil && len(data) > 0 {
				pipedInput = string(data)
			}
		}
	}

	// Resolve session first so we can inherit the model if needed.
	var resumedSession *session.Session
	var forkParentID string // set when -fork is used
	var sw *session.Writer
	if *name != "" && !*fork {
		sess, err := session.LoadByName(*name)
		if err == nil {
			resumedSession = sess
		}
	} else if *cont || *sessionFlag != "" || *fork {
		sess, err := loadSession()
		if err != nil {
			u := newUI()
			u.Error(err.Error())
			u.Close()
			return 1
		}
		if *fork {
			// Fork: copy messages from origin but start a fresh session.
			forkParentID = sess.ID
			resumedSession = sess
		} else {
			resumedSession = sess
		}
	} else if *match && pipedInput == "" && len(args) > 0 {
		query := strings.Join(args, " ")
		resumedSession = promptSessionMatch(query, cfg.Settings.Matching)
	}

	// Inherit model from resumed session unless explicitly overridden.
	if resumedSession != nil && !modelExplicit && resumedSession.Model != "" {
		modelStr = resumedSession.Model
	}

	providerName, modelName := config.ResolveModel(modelStr, cfg)
	fullModel := providerName + "/" + modelName
	providerCfg, ok := cfg.Providers[providerName]
	if !ok {
		fmt.Fprintf(os.Stderr, "error: unknown provider %q\n", providerName)
		return 1
	}

	p, err := provider.New(providerName, provider.Config{
		BaseURL:   providerCfg.BaseURL,
		APIKeyEnv: providerCfg.APIKeyEnv,
		Headers:   providerCfg.Headers,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		return 1
	}

	// Determine session ID early so it can be included in the system prompt.
	sessionID := ""
	if resumedSession != nil && forkParentID == "" {
		sessionID = resumedSession.ID
	} else {
		sessionID = uuid.New().String()
	}

	u := newUI()
	defer u.Close()
	ag := agent.New(agent.NewProviderInjector(p, modelName), fullModel, cfg, app, u, skills, sessionID, enabledTools)

	if resumedSession != nil && forkParentID == "" {
		ag.SetMessages(resumedSession.Messages)
		sw = session.WriterForExisting(resumedSession)
		label := resumedSession.ID
		if resumedSession.Name != "" {
			label = resumedSession.Name
		}
		u.SessionInfo(agent.SessionInfoData{Resumed: true, Label: label, StartedAt: resumedSession.StartedAt})
	}
	// Build tag slice from flag (empty string means no tag).
	var sessionTags []string
	if *tag != "" {
		sessionTags = []string{*tag}
	}

	if forkParentID != "" {
		// Fork: new session with parent link, messages copied from origin.
		sw = session.NewWriter(sessionID, fullModel, "", *temp, sessionTags)
		sw.SetPreviousSession(forkParentID)
		ag.SetMessages(resumedSession.Messages)
		u.SessionInfo(agent.SessionInfoData{Label: sessionID[:8] + " (fork of " + forkParentID[:8] + ")"})
	}
	if sw == nil {
		if *name != "" {
			sw = session.NewWriter(sessionID, fullModel, *name, *temp, sessionTags)
			u.SessionInfo(agent.SessionInfoData{Label: *name})
		} else {
			sw = session.NewWriter(sessionID, fullModel, "", *temp, sessionTags)
		}
	} else if len(sessionTags) > 0 {
		// Resuming an existing session: merge in any new tag if not already present.
		sw.SetTags(mergeTags(sw.Tags(), sessionTags))
	}
	// titleCh carries the background-generated title to the goroutine that
	// owns sw, so the writer is only ever touched from one goroutine.
	titleCh := make(chan string, 1)
	var saveWarned bool
	saveSession := func(msgs []t.Message) {
		select {
		case title := <-titleCh:
			sw.SetTitle(title)
		default:
		}
		if err := sw.Save(msgs); err != nil && !saveWarned {
			u.Error(fmt.Sprintf("session save: %v", err))
			saveWarned = true
		}
	}
	ag.OnUpdate = saveSession
	ag.OnCompact = func() {
		prevID := sw.ID()
		sw = session.NewWriter("", fullModel, "", false, nil)
		sw.SetPreviousSession(prevID)
	}

	// Startup debug info
	{
		d := agent.DebugStartup{Model: fullModel, SessionID: sw.ID()}
		if len(skills) > 0 {
			d.Skills = make([]string, len(skills))
			for i, s := range skills {
				d.Skills[i] = s.Name
			}
		}
		if msgs := ag.Messages(); len(msgs) > 0 {
			d.PromptChars = len(msgs[0].Content)
		}
		u.Debug(d)
	}

	// Read prompt from file if -f is set (shebang support).
	var filePrompt string
	if *promptFile != "" {
		data, err := os.ReadFile(*promptFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", err)
			return 1
		}
		content := string(data)
		// Strip shebang line
		if strings.HasPrefix(content, "#!") {
			if idx := strings.Index(content, "\n"); idx >= 0 {
				content = content[idx+1:]
			}
		}
		filePrompt = strings.TrimSpace(content)
	}

	if len(args) == 0 && pipedInput == "" && filePrompt == "" {
		printUsage()
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	// NotifyContext keeps swallowing SIGINT until stopped. Once the first
	// Ctrl+C has cancelled ctx, restore default handling so a second Ctrl+C
	// force-quits even if something (e.g. the approval prompt's stdin read)
	// ignores the context.
	go func() {
		<-ctx.Done()
		cancel()
	}()

	// Write session header immediately so -q can find this session by ID.
	_ = sw.Save(ag.Messages())

	fifoPath := fifoPathForSession(sw.ID())
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil && !errors.Is(err, syscall.EEXIST) {
		fmt.Fprintf(os.Stderr, "queue: mkfifo: %v\n", err)
		return 1
	}
	defer os.Remove(fifoPath)
	queueCh, stopQueue := startFIFOReader(ctx, fifoPath)
	ag.QueueCh = queueCh

	// Compose prompt: file base + positional args + piped stdin
	prompt := filePrompt
	if argPrompt := strings.Join(args, " "); argPrompt != "" {
		if prompt != "" {
			prompt = prompt + "\n\n" + argPrompt
		} else {
			prompt = argPrompt
		}
	}
	if pipedInput != "" {
		if prompt != "" {
			prompt = prompt + "\n\n" + pipedInput
		} else {
			prompt = pipedInput
		}
	}

	// Messages queued via `fin -q` while this call is running get injected
	// between turns (see Agent.drainQueue) rather than only after the whole
	// multi-turn run completes.
	err = ag.AddUserMessage(ctx, prompt)

	// Stop accepting queued messages, then run any that arrived after the
	// agent's last between-turn drain, so `fin -q` never reports success for
	// a message that is silently dropped.
	os.Remove(fifoPath)
	stopQueue()
	for err == nil {
		msg, ok := <-queueCh
		if !ok {
			break
		}
		u.Info("queued message: " + msg)
		err = ag.AddUserMessage(ctx, msg)
	}
	if err != nil {
		dropped := 0
		for range queueCh {
			dropped++
		}
		u.Error(err.Error())
		if dropped > 0 {
			u.Error(fmt.Sprintf("dropped %d queued message(s)", dropped))
		}
		u.Close()
		return 1
	}

	// Generate a descriptive session title in the background.
	// Forks always get a new title even though resumedSession is set.
	titleDone := make(chan struct{})
	if resumedSession == nil || forkParentID != "" {
		go func() {
			defer close(titleDone)
			titleCtx, titleCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer titleCancel()
			parentTitle := ""
			if forkParentID != "" && resumedSession != nil {
				parentTitle = resumedSession.Title
			}
			if title, err := ag.GenerateTitle(titleCtx, parentTitle); err == nil && title != "" {
				titleCh <- title
			}
		}()
	} else {
		close(titleDone)
	}

	if outMode == ui.OutputDebug {
		usage := ag.Usage
		if usage.InputTokens > 0 || usage.OutputTokens > 0 {
			msgCount := 0
			for _, m := range ag.Messages() {
				if m.Role != t.RoleSystem {
					msgCount++
				}
			}
			u.Debug(agent.DebugSummary{Usage: &usage, Messages: msgCount})
		}
	}

	<-titleDone
	saveSession(ag.Messages())
	return 0
}

// runMigrate renames existing session files to the current filename format
// (see internal/session/filename.go), backfilling each header's Repo where
// possible, and prints a summary. Safe to run repeatedly — files already
// fully up to date are left untouched.
func runMigrate() int {
	result, err := session.Migrate()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		return 1
	}
	fmt.Printf("renamed %d, repaired %d, %d already up to date\n", result.Renamed, result.Repaired, result.Skipped)
	for _, e := range result.Errors {
		fmt.Fprintf(os.Stderr, "warning: %s\n", e)
	}
	if len(result.Errors) > 0 {
		return 1
	}
	return 0
}

// printSessions renders the session list. Outputs JSON when stdout is not a
// terminal; otherwise renders a colored, fixed-width table with forks grouped
// under their parents. Pure data lives in session.LoadSummaries.
// mergeTags returns a copy of base with any tags from extra appended that are
// not already present.
func mergeTags(base, extra []string) []string {
	result := make([]string, len(base))
	copy(result, base)
	set := make(map[string]bool, len(base))
	for _, t := range base {
		set[t] = true
	}
	for _, t := range extra {
		if !set[t] {
			result = append(result, t)
		}
	}
	return result
}

func printSessions(limit int, since time.Time, tag string, repo string, runningOnly bool, tempOnly bool) {
	// When filtering to running sessions, the FIFO-liveness check happens
	// after loading, so fetch every candidate first and apply limit after
	// filtering (same trick LoadSummaries itself uses for the tag filter).
	fetchLimit := limit
	if runningOnly {
		fetchLimit = -1
	}
	sessions, total, err := session.LoadSummaries(fetchLimit, since, tag, repo, tempOnly)
	if err != nil || len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "no sessions found\n")
		return
	}

	if runningOnly {
		kept := sessions[:0]
		for _, s := range sessions {
			if isSessionRunning(s.ID) {
				kept = append(kept, s)
			}
		}
		sessions = kept
		total = len(sessions)
		if limit > 0 && len(sessions) > limit {
			sessions = sessions[:limit]
		}
		if len(sessions) == 0 {
			fmt.Fprintf(os.Stderr, "no running sessions found\n")
			return
		}
	}

	if !term.IsTerminal(int(os.Stdout.Fd())) {
		data, _ := session.SummariesJSON(sessions)
		fmt.Println(string(data))
		return
	}

	// Build id -> session map, then load any parent sessions not in the list.
	byID := map[string]*session.Session{}
	for i := range sessions {
		byID[sessions[i].ID] = &sessions[i]
	}
	for _, sess := range sessions {
		cur := sess
		for cur.PreviousSession != "" {
			if _, ok := byID[cur.PreviousSession]; ok {
				break
			}
			parent, err := session.LoadByID(cur.PreviousSession)
			if err != nil {
				break
			}
			byID[parent.ID] = parent
			cur = *parent
		}
	}

	// Build children map and find roots.
	children := map[string][]*session.Session{}
	var roots []*session.Session
	for _, sess := range byID {
		if sess.PreviousSession == "" {
			roots = append(roots, sess)
		} else if _, ok := byID[sess.PreviousSession]; ok {
			children[sess.PreviousSession] = append(children[sess.PreviousSession], sess)
		} else {
			roots = append(roots, sess)
		}
	}

	// Sort roots and children by most recent activity.
	sort.Slice(roots, func(i, j int) bool {
		return session.LastMessageTime(*roots[i]).After(session.LastMessageTime(*roots[j]))
	})
	for k := range children {
		sort.Slice(children[k], func(i, j int) bool {
			return session.LastMessageTime(*children[k][i]).After(session.LastMessageTime(*children[k][j]))
		})
	}

	termWidth, _, _ := term.GetSize(int(os.Stdout.Fd()))
	if termWidth <= 0 {
		termWidth = 80
	}

	sessionTitle := func(sess *session.Session) string {
		title := sess.Title
		if title == "" {
			for _, m := range sess.Messages {
				if m.Role == t.RoleUser {
					title = m.Content
					break
				}
			}
		}
		return strings.ReplaceAll(title, "\n", " ")
	}

	idx := 1
	var printSession func(sess *session.Session, depth int)
	printSession = func(sess *session.Session, depth int) {
		title := sessionTitle(sess)

		msgCount := 0
		for _, m := range sess.Messages {
			if m.Role != t.RoleSystem {
				msgCount++
			}
		}

		age := render.RelativeTime(session.LastMessageTime(*sess))
		short := sess.ID
		if len(short) > 8 {
			short = short[:8]
		}
		if sess.Name != "" {
			short = fmt.Sprintf("%s [%s]", short, sess.Name)
		}
		if sess.Temp {
			short = short + render.Dim + " [temp]" + render.Reset
		}
		if len(sess.Tags) > 0 {
			short = short + render.Dim + " #" + strings.Join(sess.Tags, " #") + render.Reset
		}

		meta := fmt.Sprintf("(%s, %d msgs)", age, msgCount)
		indent := strings.Repeat("  ", depth)
		if depth > 0 {
			indent = strings.Repeat("  ", depth-1) + "↳ "
		}

		var counter string
		if depth == 0 {
			counter = fmt.Sprintf("%d.", idx)
			idx++
		} else {
			counter = strings.Repeat(" ", len(fmt.Sprintf("%d.", idx-1)))
		}

		overhead := len(counter) + len(indent) + len(short) + len(meta) + 3
		maxTitle := termWidth - overhead
		if maxTitle < 10 {
			maxTitle = 10
		}
		titleRunes := []rune(title)
		if len(titleRunes) > maxTitle {
			title = string(titleRunes[:maxTitle-1]) + "…"
		}

		fmt.Printf("%s%s%s %s%s %s %s%s%s\n",
			render.Dim, counter, render.Reset,
			indent, short, title,
			render.Dim, meta, render.Reset)

		for _, child := range children[sess.ID] {
			printSession(child, depth+1)
		}
	}

	for _, root := range roots {
		printSession(root, 0)
	}

	if limit > 0 && total > limit {
		fmt.Fprintf(os.Stderr, "\n%sshowing %d of %d sessions, use -all to see all%s\n", render.Dim, limit, total, render.Reset)
	}
}

// promptSessionMatch searches recent sessions for matches to the query and
// asks the user whether to continue one. Returns the chosen session or nil.
func promptSessionMatch(query string, mc config.MatchingConfig) *session.Session {
	const (
		searchLimit = 24
		minScore    = 1.5
		maxShow     = 3
	)

	matches := session.FindMatching(query, searchLimit, minScore, mc)
	if len(matches) == 0 {
		return nil
	}
	if len(matches) > maxShow {
		matches = matches[:maxShow]
	}

	if len(matches) == 1 {
		m := matches[0]
		age := render.RelativeTime(session.LastMessageTime(m.Session))
		fmt.Fprintf(os.Stderr, "%ssimilar session:%s %s %s(%s)%s\n",
			render.Dim, render.Reset, m.Session.Title, render.Dim, age, render.Reset)
		fmt.Fprintf(os.Stderr, "continue? [y/N] ")
		var input string
		fmt.Scanln(&input)
		if strings.ToLower(strings.TrimSpace(input)) == "y" {
			return &matches[0].Session
		}
		return nil
	}

	fmt.Fprintf(os.Stderr, "%ssimilar sessions:%s\n", render.Dim, render.Reset)
	for i, m := range matches {
		age := render.RelativeTime(session.LastMessageTime(m.Session))
		fmt.Fprintf(os.Stderr, "  %d. %s %s(%s)%s\n",
			i+1, m.Session.Title, render.Dim, age, render.Reset)
	}
	fmt.Fprintf(os.Stderr, "continue [1")
	for i := range matches[1:] {
		fmt.Fprintf(os.Stderr, "/%d", i+2)
	}
	fmt.Fprintf(os.Stderr, "/n]: ")

	var input string
	fmt.Scanln(&input)
	input = strings.ToLower(strings.TrimSpace(input))

	if input == "n" || input == "" {
		return nil
	}
	for i := range matches {
		if input == fmt.Sprintf("%d", i+1) {
			return &matches[i].Session
		}
	}
	return nil
}

// fifoPathForSession returns the FIFO path for a session by ID.
func fifoPathForSession(id string) string {
	return filepath.Join(os.TempDir(), "fin-"+id+".fifo")
}

// isSessionRunning reports whether a `fin` process is currently running the
// given session — i.e. its FIFO exists and has a live reader. Same
// O_WRONLY|O_NONBLOCK probe the -q flag uses to detect a dead/absent
// session, but here we only care whether it succeeds, so the fd is closed
// immediately without writing anything.
func isSessionRunning(id string) bool {
	fd, err := syscall.Open(fifoPathForSession(id), syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	syscall.Close(fd)
	return true
}

// fifoEndMarker is written by the reader's own stop func to mark the end of
// the queue. It can't collide with a framed message (those are JSON strings)
// and a NUL byte won't appear in a plain-text line.
const fifoEndMarker = "\x00end\n"

// encodeQueueMessage frames a queued message for the FIFO: a JSON string
// followed by a newline, so embedded newlines survive the line protocol.
func encodeQueueMessage(msg string) []byte {
	b, _ := json.Marshal(msg)
	return append(b, '\n')
}

// decodeQueueMessage parses one FIFO line. Lines that aren't a JSON string
// (e.g. `echo hi > fifo`) are taken verbatim.
func decodeQueueMessage(line string) string {
	line = strings.TrimSpace(line)
	var msg string
	if strings.HasPrefix(line, `"`) && json.Unmarshal([]byte(line), &msg) == nil {
		return strings.TrimSpace(msg)
	}
	return line
}

// startFIFOReader opens the FIFO at path and returns a channel that receives
// one message per line (see encodeQueueMessage). It holds the FIFO open
// across multiple external write+close cycles (O_RDWR prevents EOF between
// writers). Lines have no length limit. The returned stop func writes an
// end marker into the FIFO; everything written before it is still
// delivered, then the channel is closed. Cancelling ctx closes the FIFO
// immediately.
func startFIFOReader(ctx context.Context, path string) (chan string, func()) {
	ch := make(chan string, 64)
	// O_RDWR opens immediately (no blocking) and acts as both the read
	// end and a keep-alive write reference, preventing EOF between writers.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		close(ch)
		return ch, func() {}
	}
	var closeOnce, stopOnce sync.Once
	closeFIFO := func() { closeOnce.Do(func() { f.Close() }) }
	stop := func() {
		// Written from a goroutine: if the channel and pipe buffer are both
		// full, the write only completes once the caller drains the channel.
		stopOnce.Do(func() {
			go func() {
				if _, err := f.Write([]byte(fifoEndMarker)); err != nil {
					closeFIFO()
				}
			}()
		})
	}
	go func() { <-ctx.Done(); closeFIFO() }()

	go func() {
		defer close(ch)
		defer closeFIFO()
		r := bufio.NewReader(f)
		for {
			line, err := r.ReadString('\n')
			if err != nil || line == fifoEndMarker {
				// A partial trailing line (writer interrupted) is dropped.
				return
			}
			msg := decodeQueueMessage(line)
			if msg == "" {
				continue
			}
			select {
			case ch <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, stop
}

// parseToolsFlag interprets the -tools flag value.
// Returns: nil set = all tools enabled; non-nil empty map = none; populated map = filter.
func parseToolsFlag(v string) (map[string]bool, error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "all" {
		return nil, nil
	}
	if v == "none" {
		return map[string]bool{}, nil
	}

	valid := map[string]bool{}
	validNames := []string{}
	for _, tl := range tool.BuiltinTools() {
		valid[tl.Name()] = true
		validNames = append(validNames, tl.Name())
	}
	out := map[string]bool{}
	for _, name := range strings.Split(v, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !valid[name] {
			return nil, fmt.Errorf("unknown tool %q (valid: %s)", name, strings.Join(validNames, ", "))
		}
		out[name] = true
	}
	if len(out) == 0 {
		return map[string]bool{}, nil
	}
	return out, nil
}
