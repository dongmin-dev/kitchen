package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const version = "2.5.2"
const usage = `Kitchen · autonomous development

  kitchen [chef] [options] [goal]  open a persistent Claude Code Orchestrator
  kitchen chef --local "goal"     verified local branch only
  kitchen repos                   show Git repositories visible to Chef
  kitchen questions id            view worker questions and decisions
  kitchen answer [--share worker-2,designer|all] id question-id   answer on stdin
  kitchen wait id                 wait for a result or a status update
  kitchen status [id]             list runs or show a run and its evidence
  kitchen proof [--json] id       show task expectations, every attempt and check logs
  kitchen focus id role            jump to a live agent in Herdr
  kitchen board [id]              live run list or individual agent progress
  kitchen resume [--detach] [--extra-fixes N] [--retry-missing] id    resume an interrupted or blocked run
  kitchen stop id                 request cancellation, retain checkpoints
  kitchen clean [--discard] [--purge] id   retire panes, delete their Codex threads and remove worktrees
  kitchen build [--host HOST] [--worktree] [--out PATH] -- COMMAND   run a build on the selected host
  kitchen cache [--host HOST] [--clear NAME]  inspect or clear a remote SSD cache
  kitchen doctor [--build-host HOST]  check tools, authentication and optional SSH builder

Talk to Chef in this pane. Worker and check panes run autonomously.
Options precede the goal. Run kitchen chef -h for details.
Run inside Herdr. Agents run in interactive panes with full CLI permissions. Only use trusted repositories.
`

type Config struct {
	Local          bool
	RequireFigma   bool `json:"Figma"`
	BuildHost      string
	MaxParallel    int    `json:"Jobs"`
	MaxFixes       int    `json:"Fixes"`
	TimeoutMinutes int    `json:"Minutes"`
	ChefModel      string `json:"Chef"`
	ClaudeModel    string `json:"Claude"`
	CodexModel     string `json:"Codex"`
	Workers        string `json:"Policy"`
	TestCommand    string `json:"Test"`
	RequiredUI     string `json:"UI"`
}
type Phase string

const (
	phaseQueued              Phase = "queued"
	phaseDesigning           Phase = "designing"
	phaseImplementing        Phase = "implementing"
	phaseIntegrating         Phase = "integrating"
	phaseConfirmingDecisions Phase = "confirming decisions"
	phaseUpdatingBase        Phase = "updating base"
	phasePublishing          Phase = "publishing"
	phaseDone                Phase = "done"
	phaseCleaned             Phase = "cleaned"
	phaseBlocked             Phase = "blocked"
	phaseInterrupted         Phase = "interrupted"
)

func phaseChecking(round int) Phase { return Phase(fmt.Sprintf("checking #%d", round)) }
func phaseFixing(round int) Phase   { return Phase(fmt.Sprintf("fixing #%d", round)) }

func (phase Phase) finished() bool { return phase == phaseDone || phase == phaseCleaned }
func (phase Phase) controllerStopped() bool {
	return phase.finished() || phase == phaseBlocked || phase == phaseInterrupted
}

type Run struct {
	Repository
	Repositories   []Repository `json:",omitempty"`
	Releasing      bool         `json:",omitempty"`
	RetryMissing   bool         `json:"-"`
	ID, Goal       string
	Config         Config
	Plan           *Plan
	Clarifications []string `json:"Notes"`
	TaskCommits    []string `json:"Tasks"`
	Round          int
	BaseUpdates    int `json:"Refreshes"`
	Reports        []Report
	Phase          Phase
	Problem        string
	Updated        time.Time
	dir            string
	layout         Layout
	workerSlots    chan struct{}
}

func (run *Run) resultBranch() string    { return "kitchen/" + run.ID }
func (run *Run) path(name string) string { return filepath.Join(run.dir, name) }
func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
func stateDir() string {
	home, _ := os.UserHomeDir()
	return envOr("KITCHEN_STATE_DIR", filepath.Join(home, ".kitchen"))
}
func saveJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
func (run *Run) enterPhase(phase Phase) error {
	run.Phase = phase
	run.Updated = time.Now()
	if err := saveJSON(run.path("run.json"), run); err != nil {
		return err
	}
	fmt.Printf("%s  %s  %s\n", run.Updated.Format("15:04:05"), run.ID, phase)
	return nil
}

var runIDPattern = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-f0-9]{8}$`)

func loadRun(id string) (*Run, error) {
	if !runIDPattern.MatchString(id) {
		return nil, errors.New("invalid run ID")
	}
	dir := filepath.Join(stateDir(), id)
	data, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return nil, err
	}
	var run Run
	if err = json.Unmarshal(data, &run); err != nil {
		return nil, err
	}
	if run.ID != id {
		return nil, errors.New("state does not match run ID")
	}
	run.dir = dir
	if err = run.validateProject(); err != nil {
		return nil, err
	}
	return &run, nil
}
func (run *Run) lock() (*os.File, error) {
	file, err := os.OpenFile(run.path("lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("run is locked: %w", err)
	}
	return file, nil
}
func printStatus(id string) error {
	if id == "" {
		return listRuns()
	}
	run, err := loadRun(id)
	if err != nil {
		return err
	}
	fmt.Printf("%s  %s\n%s\n%s\n", run.ID, run.Phase, run.Dir, run.Goal)
	if run.Plan.designOnly() {
		fmt.Println("Figma only")
	} else {
		fmt.Printf("branch: %s   fixes: %d/%d\n", run.resultBranch(), run.Round, run.Config.MaxFixes)
	}
	run.printBuilds()
	fmt.Println("logs:", run.dir)
	run.printRepositories()
	printPanels(run)
	for _, panel := range closedPanels(run) {
		if panel.DeletePending {
			fmt.Printf("  Codex cleanup pending for %s (retry with kitchen clean %s after the run)\n", panel.AgentName, run.ID)
		}
	}
	if err := run.printDecisions(false); err != nil {
		return err
	}
	if design, err := run.readDesign(); err == nil {
		fmt.Println("Figma:", design.URL)
		if run.Plan.designOnly() {
			fmt.Println("Frames:", strings.Join(design.Frames, ", "))
			fmt.Println("Designer:", toJSON(design.Detail))
		}
	}
	run.printTasks()
	if run.Plan != nil && len(run.Plan.Tasks) > 0 {
		fmt.Println("evidence: kitchen proof", run.ID)
	}
	for _, report := range run.Reports {
		fmt.Printf("  %s  %s  %s\n", report.label(), report.Status, report.Detail)
	}
	if run.Problem != "" {
		fmt.Println(run.Problem)
	}
	return nil
}

func (run *Run) printRepositories() {
	for _, target := range run.targets() {
		if target.Name != "" {
			state := "pending"
			if target.Candidate != "" {
				state = target.Candidate
			}
			if target.ReadOnly {
				state += " (read only)"
			} else if target.Published {
				state += " (published)"
			}
			fmt.Println(target.label() + state)
		}
		if target.Saved != "" && run.Phase != phaseDone && run.Phase != phaseCleaned {
			fmt.Println(target.label()+"recovery:", run.recoveryBranch(), target.Saved)
		}
		if target.PR != "" {
			fmt.Println(target.label() + target.PR)
		}
	}
}

func (run *Run) printTasks() {
	if run.Plan == nil {
		return
	}
	for i, task := range run.Plan.Tasks {
		sha := "pending"
		if i < len(run.TaskCommits) && len(run.TaskCommits[i]) >= 8 {
			sha = run.TaskCommits[i][:8]
		}
		deps := ""
		if len(task.After) > 0 {
			deps += fmt.Sprintf("  after %v", task.After)
		}
		if task.NeedsDesign {
			deps += "  + Figma"
		}
		fmt.Printf("  %2d  %s  %-7s %s%s\n", i+1, sha, task.Agent, run.target(task.Repo).label()+task.Task, deps)
	}
}

func listRuns() error {
	entries, err := os.ReadDir(stateDir())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	fmt.Printf("%-25s %-18s %-21s %s\n", "RUN", "REPOSITORY", "PHASE", "GOAL")
	for i := len(entries) - 1; i >= 0; i-- {
		if !runIDPattern.MatchString(entries[i].Name()) {
			continue
		}
		run, err := loadRun(entries[i].Name())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			continue
		}
		if run.Phase == phaseCleaned {
			continue
		}
		fmt.Printf("%-25s %-18.18s %-21.21s %.60s\n", run.ID, filepath.Base(run.Dir), run.Phase, strings.Join(strings.Fields(run.Goal), " "))
	}
	return nil
}
func doctorCLI(ctx context.Context, args ...string) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := flags.String("build-host", initial, "test an SSH build host")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !validHost(*host) || flags.NArg() != 0 {
		return errors.New("expected --build-host HOST")
	}
	failed := false
	if err := checkHerdr(ctx); err != nil {
		failed = true
		fmt.Println("herdr                 ", err)
	} else {
		fmt.Println("herdr                  connected")
	}
	for _, args := range [][]string{{"git", "--version"}, {"claude", "--version"}, {"codex", "--version"}, {"gh", "--version"}, {"claude", "auth", "status"}, {"codex", "login", "status"}, {"gh", "auth", "status"}} {
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		data, err := exec.CommandContext(bounded, args[0], args[1:]...).CombinedOutput()
		cancel()
		line := "ok"
		if err != nil {
			failed = true
			line = err.Error()
		} else if args[1] == "--version" {
			line = strings.Split(string(data), "\n")[0]
		}
		fmt.Printf("%-22s %s\n", strings.Join(args, " "), line)
	}
	if *host != "" {
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		info, err := runCommand(bounded, ".", remoteShell(*host, "doctor", toolchainProbe)...)
		cancel()
		if err != nil {
			failed = true
			fmt.Println("SSH builder", *host, err)
		} else {
			fmt.Println("SSH builder", *host, strings.Join(strings.Split(info, "\n"), " · "))
		}
	}
	fmt.Println("State:", stateDir())
	if failed {
		return errors.New("some checks failed (gh is optional for --local)")
	}
	return nil
}
func chefOptions(ctx context.Context, args []string) (Config, string, error) {
	var config Config
	flags := flag.NewFlagSet("chef", flag.ContinueOnError)
	flags.BoolVar(&config.RequireFigma, "figma", false, "require a Figma design and compare any implemented UI")
	initial, err := defaultBuildHost()
	if err != nil {
		return config, "", err
	}
	flags.StringVar(&config.BuildHost, "build-host", initial, "SSH host for all builds and test commands (empty for this machine)")
	flags.BoolVar(&config.Local, "local", false, "start from current HEAD, never publish")
	flags.IntVar(&config.MaxParallel, "jobs", 4, "max simultaneous workers or checks (1–8)")
	flags.IntVar(&config.MaxFixes, "fixes", 3, "max automatic correction rounds (0–10)")
	flags.IntVar(&config.TimeoutMinutes, "minutes", 45, "timeout per agent or test in minutes (1–1440)")
	flags.StringVar(&config.Workers, "workers", chefPicksProvider, "mixed, claude or codex")
	flags.StringVar(&config.RequiredUI, "ui", "", "additional required UI checks, comma-separated: web,ios,macos")
	flags.StringVar(&config.TestCommand, "test", "", "exact command in each changed repository (sh -c)")
	flags.StringVar(&config.ChefModel, "chef-model", envOr("KITCHEN_CHEF", "claude-mythos-5-2"), "Claude planner model")
	flags.StringVar(&config.ClaudeModel, "claude-model", envOr("KITCHEN_CLAUDE", "claude-opus-5-6"), "Claude worker, reviewer and Designer model")
	flags.StringVar(&config.CodexModel, "codex-model", envOr("KITCHEN_CODEX", "gpt-6.3-astra"), "Codex worker, reviewer and tester model")
	if err := flags.Parse(args); err != nil {
		return config, "", err
	}
	if !validHost(config.BuildHost) {
		return config, "", errors.New("invalid build host")
	}
	if config.MaxParallel < 1 || config.MaxParallel > 8 || config.MaxFixes < 0 || config.MaxFixes > 10 || config.TimeoutMinutes < 1 || config.TimeoutMinutes > 1440 || !slices.Contains([]string{chefPicksProvider, string(claude), string(codex)}, config.Workers) {
		return config, "", errors.New("invalid options, see chef -h")
	}
	if config.RequiredUI != "" {
		for _, platform := range strings.Split(config.RequiredUI, ",") {
			if platform != "web" && platform != "ios" && platform != "macos" {
				return config, "", errors.New("use --ui web,ios,macos or a subset")
			}
		}
	}
	if err := checkHerdr(ctx); err != nil {
		return config, "", err
	}
	return config, strings.TrimSpace(strings.Join(flags.Args(), " ")), nil
}
func (project Project) createRun(ctx context.Context, config Config, request Request) (*Run, error) {
	goal := strings.TrimSpace(request.Goal)
	if goal == "" || len(goal) > 65536 {
		return nil, errors.New("provide a goal of 1 to 65536 bytes")
	}
	if !filepath.IsAbs(stateDir()) || within(project.Root, stateDir()) {
		return nil, errors.New("KITCHEN_STATE_DIR must be absolute and outside the project")
	}
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	run := &Run{ID: time.Now().Format("20060102-150405-") + hex.EncodeToString(random[:]), Goal: goal, Config: config}
	if err := project.selectRepositories(run, request.Plan); err != nil {
		return nil, err
	}
	if err := run.setPlan(request.Plan); err != nil {
		return nil, err
	}
	run.dir = filepath.Join(stateDir(), run.ID)
	err := run.resolveBases(ctx)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(stateDir(), 0700); err != nil {
		return nil, err
	}
	if err = os.Mkdir(run.dir, 0700); err != nil {
		return nil, err
	}
	return run, run.enterPhase(phaseQueued)
}
func within(dir, path string) bool {
	relative, err := filepath.Rel(dir, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}
func launchController(run *Run) error {
	lock, err := run.lock()
	if err != nil {
		return err
	}
	fresh, err := loadRun(run.ID)
	if err == nil && fresh.Phase != phaseDone && fresh.Phase != phaseCleaned && fresh.Phase != phaseQueued {
		err = fresh.enterPhase(phaseQueued)
	}
	lock.Close()
	if err != nil {
		return err
	}
	if fresh.Phase == phaseDone || fresh.Phase == phaseCleaned {
		return printStatus(run.ID)
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(run.path("chef.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	args := []string{"resume"}
	if run.RetryMissing {
		args = append(args, "--retry-missing")
	}
	cmd := exec.Command(executable, append(args, run.ID)...)
	cmd.Stdout = file
	cmd.Stderr = file
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	fmt.Printf("pid %d · kitchen status %s · %s\n", cmd.Process.Pid, run.ID, file.Name())
	if err = cmd.Process.Release(); err != nil {
		return err
	}
	if err = armWatcher(fresh); err != nil {
		fmt.Fprintln(os.Stderr, "notification unavailable, use kitchen wait", run.ID, err)
	}
	return nil
}

func cancelOnStopFile(ctx context.Context, run *Run, cancel context.CancelFunc) {
	timer := time.NewTicker(400 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if os.Remove(run.path("stop")) == nil {
				cancel()
				return
			}
		}
	}
}

func runController(ctx context.Context, run *Run) error {
	file, err := run.lock()
	if err != nil {
		return err
	}
	defer file.Close()
	retry := run.RetryMissing
	run, err = loadRun(run.ID)
	if err != nil {
		return err
	}
	run.RetryMissing = retry
	if run.Phase == phaseDone || run.Phase == phaseCleaned {
		return printStatus(run.ID)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go cancelOnStopFile(ctx, run, cancel)
	run.Problem = ""
	if err = run.execute(ctx); err != nil {
		run.Problem = err.Error()
		phase := phaseBlocked
		if ctx.Err() != nil {
			phase = phaseInterrupted
		}
		if phaseErr := run.enterPhase(phase); phaseErr != nil {
			return errors.Join(err, phaseErr)
		}
		return fmt.Errorf("%w\nDetails: %s\nResume: kitchen resume %s", err, run.dir, run.ID)
	}
	_ = os.Remove(run.path("stop"))
	if err = run.enterPhase(phaseDone); err != nil {
		return err
	}
	return printStatus(run.ID)
}

var errUsage = errors.New(usage)

func reposCLI(ctx context.Context) error {
	project, err := discoverProject(ctx, ".")
	if err != nil {
		return err
	}
	fmt.Println(project.Root)
	for _, name := range project.memberNames() {
		fmt.Println("  " + name)
	}
	return nil
}

func boardCLI(ctx context.Context, id string) error {
	for {
		fmt.Print("\033[H\033[2JKitchen  ·  Ctrl-C to close\n\n")
		if err := printStatus(id); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func answerCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("answer", flag.ContinueOnError)
	share := flags.String("share", "", "additional recipients, comma separated, or all")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return errUsage
	}
	if err := checkHerdr(ctx); err != nil {
		return err
	}
	return answerQuestion(ctx, flags.Arg(0), flags.Arg(1), *share, os.Stdin)
}

func dispatchCLI(ctx context.Context) error {
	unlock, err := reserveChef(ctx, "")
	if err != nil {
		return err
	}
	defer unlock()
	run, err := dispatch(ctx, os.Stdin)
	if err != nil {
		return err
	}
	return launchController(run)
}

func stopCLI(id string) error {
	run, err := loadRun(id)
	if err != nil {
		return err
	}
	if file, err := run.lock(); err == nil {
		file.Close()
		return errors.New("run is not active")
	} else if !errors.Is(err, syscall.EWOULDBLOCK) {
		return err
	}
	return os.WriteFile(run.path("stop"), nil, 0600)
}

func cleanCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("clean", flag.ContinueOnError)
	discard := flags.Bool("discard", false, "discard interrupted work and uncommitted files")
	purge := flags.Bool("purge", false, "also erase the run record, logs and screenshots")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errUsage
	}
	run, err := loadRun(flags.Arg(0))
	if err != nil {
		return err
	}
	return run.cleanup(ctx, *discard, *purge)
}

func resumeCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("resume", flag.ContinueOnError)
	detach := flags.Bool("detach", false, "run in background")
	extra := flags.Int("extra-fixes", 0, "add 1–3 correction rounds after inspecting a blocked result")
	retry := flags.Bool("retry-missing", false, "retry a confirmed abandoned idle assignment")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errUsage
	}
	run, err := loadRun(flags.Arg(0))
	if err != nil {
		return err
	}
	if *detach {
		unlock, err := reserveChef(ctx, run.ID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if *extra != 0 {
		if err = run.extendFixes(*extra); err != nil {
			return err
		}
	}
	run.RetryMissing = *retry
	if err = checkHerdr(ctx); err != nil {
		return err
	}
	if *detach {
		return launchController(run)
	}
	return runController(ctx, run)
}

func chefCLI(ctx context.Context, args []string) error {
	config, goal, err := chefOptions(ctx, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	return openChef(ctx, config, goal)
}

func cli(ctx context.Context, commandLine []string) error {
	leaveChefBuildShell()
	if len(commandLine) == 0 {
		commandLine = []string{"chef"}
	} else if strings.HasPrefix(commandLine[0], "-") && commandLine[0] != "-h" && commandLine[0] != "--help" && commandLine[0] != "--version" {
		commandLine = append([]string{"chef"}, commandLine...)
	}
	name, args := commandLine[0], commandLine[1:]
	switch {
	case name == "version" || name == "--version":
		fmt.Println(version)
		return nil
	case name == "-h" || name == "--help" || name == "help":
		fmt.Print(usage)
		return nil
	case name == "chef":
		return chefCLI(ctx, args)
	case name == "cache":
		return cacheCLI(ctx, args)
	case name == "build":
		if id := os.Getenv("KITCHEN_BUILD_RUN"); id != "" {
			return agentBuildCLI(ctx, append([]string{id, "kitchen-build"}, args...))
		}
		return buildCLI(ctx, args)
	case name == "_build":
		return agentBuildCLI(ctx, args)
	case name == "doctor":
		return doctorCLI(ctx, args...)
	case name == "answer":
		return answerCLI(ctx, args)
	case name == "clean":
		return cleanCLI(ctx, args)
	case name == "resume":
		return resumeCLI(ctx, args)
	case name == "repos" && len(args) == 0:
		return reposCLI(ctx)
	case name == "dispatch" && len(args) == 0:
		return dispatchCLI(ctx)
	case name == "board" && len(args) == 0:
		return boardCLI(ctx, "")
	case name == "board" && len(args) == 1:
		return boardCLI(ctx, args[0])
	case name == "status" && len(args) == 0:
		return printStatus("")
	case name == "status" && len(args) == 1:
		return printStatus(args[0])
	case name == "focus" && len(args) == 2:
		return focusAgent(ctx, args[0], args[1])
	case name == "proof":
		return proofCLI(args)
	case name == "questions" && len(args) == 1:
		run, err := loadRun(args[0])
		if err != nil {
			return err
		}
		return run.printDecisions(true)
	case name == "clarify" && len(args) == 1:
		if err := checkHerdr(ctx); err != nil {
			return err
		}
		return clarify(args[0], os.Stdin)
	case name == "wait" && len(args) == 1:
		return waitForResult(ctx, args[0], 45*time.Second)
	case name == "stop" && len(args) == 1:
		return stopCLI(args[0])
	}
	return errUsage
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if len(os.Args) == 2 && os.Args[1] == "_watch" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		wake, err := watchChef(ctx, os.Stderr, 2*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if wake {
			os.Exit(2)
		}
		return
	}
	if err := cli(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "kitchen:", err)
		os.Exit(1)
	}
}
