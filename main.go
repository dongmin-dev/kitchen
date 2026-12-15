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
	"strings"
	"syscall"
	"time"
)

const version = "2.3.0"
const usage = `Kitchen · autonomous development

  kitchen [chef] [options] [goal]  open a persistent Claude Code Orchestrator
  kitchen chef --local "goal"     verified local branch only
  kitchen repos                   show Git repositories visible to Chef
  kitchen questions id            view worker questions and decisions
  kitchen answer [--share worker-2,designer|all] id question-id   answer on stdin
  kitchen wait id                 wait for a result or a status update
  kitchen status [id]             list runs or show a run and its evidence
  kitchen focus id role            jump to a live agent in Herdr
  kitchen board [id]              live run list or individual agent progress
  kitchen resume [--detach] [--extra-fixes N] [--retry-missing] id    resume an interrupted or blocked run
  kitchen stop id                 request cancellation, retain checkpoints
  kitchen clean [--discard] [--purge] id   retire panes, delete their Codex threads and remove worktrees
  kitchen build [--host HOST] --out PATH -- COMMAND   build committed HEAD
  kitchen cache [--host HOST] [--clear NAME]  inspect or clear a remote SSD cache
  kitchen doctor [--build-host HOST]  check tools, authentication and optional SSH builder

Talk to Chef in this pane. Worker and check panes run autonomously.
Options precede the goal. Run kitchen chef -h for details.
Run inside Herdr. Agents run in interactive panes with full CLI permissions. Only use trusted repositories.
`

type Config struct {
	Local, Figma                          bool
	BuildHost                             string
	Jobs, Fixes, Minutes                  int
	Chef, Claude, Codex, Policy, Test, UI string
}
type Job struct {
	repository
	Repositories     []repository `json:",omitempty"`
	Releasing        bool         `json:",omitempty"`
	RetryMissing     bool         `json:"-"`
	ID, Goal         string
	Config           Config
	Plan             *Plan
	Notes            []string
	Tasks            []string
	Round, Refreshes int
	Reports          []Report
	Phase, Problem   string
	Updated          time.Time
	dir              string
	panes            layout
	slots            chan struct{}
}

func (j *Job) branch() string       { return "kitchen/" + j.ID }
func (j *Job) path(s string) string { return filepath.Join(j.dir, s) }
func env(k, d string) string {
	if s := os.Getenv(k); s != "" {
		return s
	}
	return d
}
func root() string {
	h, _ := os.UserHomeDir()
	return env("KITCHEN_STATE_DIR", filepath.Join(h, ".kitchen"))
}
func save(path string, v any) error {
	data, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	if err := f.Close(); e == nil {
		e = err
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
func (j *Job) mark(phase string) error {
	j.Phase = phase
	j.Updated = time.Now()
	if e := save(j.path("run.json"), j); e != nil {
		return e
	}
	fmt.Printf("%s  %s  %s\n", j.Updated.Format("15:04:05"), j.ID, phase)
	return nil
}

var validID = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-f0-9]{8}$`)

func load(id string) (*Job, error) {
	if !validID.MatchString(id) {
		return nil, errors.New("invalid run ID")
	}
	dir := filepath.Join(root(), id)
	data, e := os.ReadFile(filepath.Join(dir, "run.json"))
	if e != nil {
		return nil, e
	}
	var j Job
	if e = json.Unmarshal(data, &j); e != nil {
		return nil, e
	}
	if j.ID != id {
		return nil, errors.New("state does not match run ID")
	}
	j.dir = dir
	if e = j.validateProject(); e != nil {
		return nil, e
	}
	return &j, nil
}
func (j *Job) lock() (*os.File, error) {
	f, e := os.OpenFile(j.path("lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, fmt.Errorf("run is locked: %w", e)
	}
	return f, nil
}
func status(id string) error {
	if id == "" {
		return listRuns()
	}
	j, e := load(id)
	if e != nil {
		return e
	}
	fmt.Printf("%s  %s\n%s\n%s\n", j.ID, j.Phase, j.Repo, j.Goal)
	if j.Plan.designOnly() {
		fmt.Println("Figma only")
	} else {
		fmt.Printf("branch: %s   fixes: %d/%d\n", j.branch(), j.Round, j.Config.Fixes)
	}
	fmt.Println("logs:", j.dir)
	j.printRepositories()
	printPanels(j)
	for _, p := range panelRecords(j, true) {
		if p.DeletePending {
			fmt.Printf("  Codex cleanup pending for %s (retry with kitchen clean %s after the run)\n", p.Name, j.ID)
		}
	}
	if e := j.printDecisions(false); e != nil {
		return e
	}
	if d, err := j.readDesign(); err == nil {
		fmt.Println("Figma:", d.URL)
		if j.Plan.designOnly() {
			fmt.Println("Frames:", strings.Join(d.Frames, ", "))
			fmt.Println("Designer:", stringify(d.Detail))
		}
	}
	j.printTasks()
	for _, r := range j.Reports {
		fmt.Printf("  %s  %s  %s\n", r.display(), r.Status, r.Detail)
	}
	if j.Problem != "" {
		fmt.Println(j.Problem)
	}
	return nil
}

func (j *Job) printRepositories() {
	for _, r := range j.targets() {
		if r.Name != "" {
			state := "pending"
			if r.Candidate != "" {
				state = r.Candidate
			}
			if r.ReadOnly {
				state += " (read only)"
			} else if r.Published {
				state += " (published)"
			}
			fmt.Println(r.label() + state)
		}
		if r.Saved != "" && j.Phase != "done" && j.Phase != "cleaned" {
			fmt.Println(r.label()+"recovery:", j.recovery(), r.Saved)
		}
		if r.PR != "" {
			fmt.Println(r.label() + r.PR)
		}
	}
}

func (j *Job) printTasks() {
	if j.Plan == nil {
		return
	}
	for i, t := range j.Plan.Tasks {
		sha := "pending"
		if i < len(j.Tasks) && len(j.Tasks[i]) >= 8 {
			sha = j.Tasks[i][:8]
		}
		deps := ""
		if len(t.After) > 0 {
			deps += fmt.Sprintf("  after %v", t.After)
		}
		if t.NeedsDesign {
			deps += "  + Figma"
		}
		fmt.Printf("  %2d  %s  %-7s %s%s\n", i+1, sha, t.Agent, j.target(t.Repo).label()+t.Task, deps)
	}
}

func listRuns() error {
	entries, e := os.ReadDir(root())
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	fmt.Printf("%-25s %-18s %-21s %s\n", "RUN", "REPOSITORY", "PHASE", "GOAL")
	for i := len(entries) - 1; i >= 0; i-- {
		if !validID.MatchString(entries[i].Name()) {
			continue
		}
		j, e := load(entries[i].Name())
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			continue
		}
		if j.Phase == "cleaned" {
			continue
		}
		fmt.Printf("%-25s %-18.18s %-21.21s %.60s\n", j.ID, filepath.Base(j.Repo), j.Phase, strings.Join(strings.Fields(j.Goal), " "))
	}
	return nil
}
func doctor(ctx context.Context, args ...string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := fs.String("build-host", initial, "test an SSH build host")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if !validHost(*host) || fs.NArg() != 0 {
		return errors.New("expected --build-host HOST")
	}
	bad := false
	if err := checkHerdr(ctx); err != nil {
		bad = true
		fmt.Println("herdr                 ", err)
	} else {
		fmt.Println("herdr                  connected")
	}
	for _, a := range [][]string{{"git", "--version"}, {"claude", "--version"}, {"codex", "--version"}, {"gh", "--version"}, {"claude", "auth", "status"}, {"codex", "login", "status"}, {"gh", "auth", "status"}} {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		b, e := exec.CommandContext(c, a[0], a[1:]...).CombinedOutput()
		cancel()
		line := "ok"
		if e != nil {
			bad = true
			line = e.Error()
		} else if a[1] == "--version" {
			line = strings.Split(string(b), "\n")[0]
		}
		fmt.Printf("%-22s %s\n", strings.Join(a, " "), line)
	}
	if *host != "" {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		info, e := command(c, ".", remoteShell(*host, "doctor", toolchainProbe)...)
		cancel()
		if e != nil {
			bad = true
			fmt.Println("SSH builder", *host, e)
		} else {
			fmt.Println("SSH builder", *host, strings.Join(strings.Split(info, "\n"), " · "))
		}
	}
	fmt.Println("State:", root())
	if bad {
		return errors.New("some checks failed (gh is optional for --local)")
	}
	return nil
}
func options(ctx context.Context, args []string) (Config, string, error) {
	var c Config
	var detach bool
	fs := flag.NewFlagSet("chef", flag.ContinueOnError)
	fs.BoolVar(&c.Figma, "figma", false, "require a Figma design and compare any implemented UI")
	initial, err := defaultBuildHost()
	if err != nil {
		return c, "", err
	}
	fs.StringVar(&c.BuildHost, "build-host", initial, "SSH builder for Expo iOS (empty for this machine)")
	fs.BoolVar(&c.Local, "local", false, "start from current HEAD, never publish")
	fs.BoolVar(&detach, "detach", false, "accepted for compatibility, the controller always runs separately")
	fs.IntVar(&c.Jobs, "jobs", 4, "max simultaneous workers or checks (1–8)")
	fs.IntVar(&c.Fixes, "fixes", 3, "max automatic correction rounds (0–10)")
	fs.IntVar(&c.Minutes, "minutes", 45, "timeout per agent or test in minutes (1–1440)")
	fs.StringVar(&c.Policy, "workers", "mixed", "mixed, claude or codex")
	fs.StringVar(&c.UI, "ui", "", "additional required UI checks, comma-separated: web,ios,macos")
	fs.StringVar(&c.Test, "test", "", "exact command in each changed repository (sh -c)")
	fs.StringVar(&c.Chef, "chef-model", env("KITCHEN_CHEF", "claude-mythos-5-2"), "Claude planner model")
	fs.StringVar(&c.Claude, "claude-model", env("KITCHEN_CLAUDE", "claude-opus-5-5"), "Claude worker and reviewer model")
	fs.StringVar(&c.Codex, "codex-model", env("KITCHEN_CODEX", "gpt-6.3-astra"), "Codex worker, reviewer and tester model")
	if e := fs.Parse(args); e != nil {
		return c, "", e
	}
	if !validHost(c.BuildHost) {
		return c, "", errors.New("invalid build host")
	}
	if c.Jobs < 1 || c.Jobs > 8 || c.Fixes < 0 || c.Fixes > 10 || c.Minutes < 1 || c.Minutes > 1440 || !(c.Policy == "mixed" || c.Policy == "codex" || c.Policy == "claude") {
		return c, "", errors.New("invalid options, see chef -h")
	}
	if c.UI != "" {
		for _, platform := range strings.Split(c.UI, ",") {
			if platform != "web" && platform != "ios" && platform != "macos" {
				return c, "", errors.New("use --ui web,ios,macos or a subset")
			}
		}
	}
	if e := checkHerdr(ctx); e != nil {
		return c, "", e
	}
	return c, strings.TrimSpace(strings.Join(fs.Args(), " ")), nil
}
func createJob(ctx context.Context, c Config, req request) (*Job, error) {
	p, e := discover(ctx, ".")
	if e != nil {
		return nil, e
	}
	return p.createJob(ctx, c, req)
}
func (p project) createJob(ctx context.Context, c Config, req request) (*Job, error) {
	goal := strings.TrimSpace(req.Goal)
	if goal == "" || len(goal) > 65536 {
		return nil, errors.New("provide a goal of 1 to 65536 bytes")
	}
	if !filepath.IsAbs(root()) || within(p.Root, root()) {
		return nil, errors.New("KITCHEN_STATE_DIR must be absolute and outside the project")
	}
	var b [4]byte
	if _, e := rand.Read(b[:]); e != nil {
		return nil, e
	}
	j := &Job{ID: time.Now().Format("20060102-150405-") + hex.EncodeToString(b[:]), Goal: goal, Config: c}
	if e := p.bind(j, req.Plan); e != nil {
		return nil, e
	}
	if e := j.setPlan(req.Plan); e != nil {
		return nil, e
	}
	j.dir = filepath.Join(root(), j.ID)
	e := j.initialize(ctx)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(root(), 0700); e != nil {
		return nil, e
	}
	if e = os.Mkdir(j.dir, 0700); e != nil {
		return nil, e
	}
	return j, j.mark("queued")
}
func within(dir, p string) bool {
	r, e := filepath.Rel(dir, p)
	return e == nil && r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))
}
func launch(ctx context.Context, j *Job, detach bool) error {
	if e := checkHerdr(ctx); e != nil {
		return e
	}
	if detach {
		return launchController(j)
	}
	return runController(ctx, j)
}

func launchController(j *Job) error {
	lock, e := j.lock()
	if e != nil {
		return e
	}
	fresh, e := load(j.ID)
	if e == nil && fresh.Phase != "done" && fresh.Phase != "cleaned" && fresh.Phase != "queued" {
		e = fresh.mark("queued")
	}
	lock.Close()
	if e != nil {
		return e
	}
	if fresh.Phase == "done" || fresh.Phase == "cleaned" {
		return status(j.ID)
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	f, e := os.OpenFile(j.path("chef.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	args := []string{"resume"}
	if j.RetryMissing {
		args = append(args, "--retry-missing")
	}
	cmd := exec.Command(exe, append(args, j.ID)...)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if e = cmd.Start(); e != nil {
		return e
	}
	fmt.Printf("pid %d · kitchen status %s · %s\n", cmd.Process.Pid, j.ID, f.Name())
	if e = cmd.Process.Release(); e != nil {
		return e
	}
	if e = armWatcher(fresh); e != nil {
		fmt.Fprintln(os.Stderr, "notification unavailable, use kitchen wait", j.ID, e)
	}
	return nil
}

func cancelOnStopFile(ctx context.Context, j *Job, cancel context.CancelFunc) {
	timer := time.NewTicker(400 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if os.Remove(j.path("stop")) == nil {
				cancel()
				return
			}
		}
	}
}

func runController(ctx context.Context, j *Job) error {
	f, e := j.lock()
	if e != nil {
		return e
	}
	defer f.Close()
	retry := j.RetryMissing
	j, e = load(j.ID)
	if e != nil {
		return e
	}
	j.RetryMissing = retry
	if j.Phase == "done" || j.Phase == "cleaned" {
		return status(j.ID)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go cancelOnStopFile(ctx, j, cancel)
	j.Problem = ""
	if e = j.run(ctx); e != nil {
		j.Problem = e.Error()
		phase := "blocked"
		if ctx.Err() != nil {
			phase = "interrupted"
		}
		if err := j.mark(phase); err != nil {
			return errors.Join(e, err)
		}
		return fmt.Errorf("%w\nDetails: %s\nResume: kitchen resume %s", e, j.dir, j.ID)
	}
	_ = os.Remove(j.path("stop"))
	if e = j.mark("done"); e != nil {
		return e
	}
	return status(j.ID)
}

var errUsage = errors.New(usage)

func reposCLI(ctx context.Context) error {
	p, e := discover(ctx, ".")
	if e != nil {
		return e
	}
	fmt.Println(p.Root)
	for _, name := range p.names() {
		fmt.Println("  " + name)
	}
	return nil
}

func boardCLI(ctx context.Context, id string) error {
	for {
		fmt.Print("\033[H\033[2JKitchen  ·  Ctrl-C to close\n\n")
		if e := status(id); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func answerCLI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("answer", flag.ContinueOnError)
	share := fs.String("share", "", "additional recipients, comma separated, or all")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 2 {
		return errUsage
	}
	if e := checkHerdr(ctx); e != nil {
		return e
	}
	return answerQuestion(ctx, fs.Arg(0), fs.Arg(1), *share, os.Stdin)
}

func dispatchCLI(ctx context.Context) error {
	unlock, e := reserveChef(ctx, "")
	if e != nil {
		return e
	}
	defer unlock()
	j, e := dispatch(ctx, os.Stdin)
	if e != nil {
		return e
	}
	return launch(ctx, j, true)
}

func stopCLI(id string) error {
	j, e := load(id)
	if e != nil {
		return e
	}
	if f, err := j.lock(); err == nil {
		f.Close()
		return errors.New("run is not active")
	} else if !errors.Is(err, syscall.EWOULDBLOCK) {
		return err
	}
	return os.WriteFile(j.path("stop"), nil, 0600)
}

func cleanCLI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	discard := fs.Bool("discard", false, "discard interrupted work and uncommitted files")
	purge := fs.Bool("purge", false, "also erase the run record, logs and screenshots")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 1 {
		return errUsage
	}
	j, e := load(fs.Arg(0))
	if e != nil {
		return e
	}
	return j.cleanup(ctx, *discard, *purge)
}

func resumeCLI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	detach := fs.Bool("detach", false, "run in background")
	extra := fs.Int("extra-fixes", 0, "add 1–3 correction rounds after inspecting a blocked result")
	retry := fs.Bool("retry-missing", false, "retry a confirmed abandoned idle assignment")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 1 {
		return errUsage
	}
	j, e := load(fs.Arg(0))
	if e != nil {
		return e
	}
	if *detach {
		unlock, err := reserveChef(ctx, j.ID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if *extra != 0 {
		if e = j.extend(*extra); e != nil {
			return e
		}
	}
	j.RetryMissing = *retry
	return launch(ctx, j, *detach)
}

func chefCLI(ctx context.Context, args []string) error {
	c, goal, e := options(ctx, args)
	if errors.Is(e, flag.ErrHelp) {
		return nil
	}
	if e != nil {
		return e
	}
	return openChef(ctx, c, goal)
}

func cli(ctx context.Context, a []string) error {
	if len(a) == 0 {
		a = []string{"chef"}
	} else if strings.HasPrefix(a[0], "-") && a[0] != "-h" && a[0] != "--help" && a[0] != "--version" {
		a = append([]string{"chef"}, a...)
	}
	name, args := a[0], a[1:]
	switch {
	case name == "version" || name == "--version":
		fmt.Println(version)
		return nil
	case name == "-h" || name == "--help" || name == "help":
		fmt.Print(usage)
		return nil
	case name == "chef" || name == "run":
		return chefCLI(ctx, args)
	case name == "cache":
		return cacheCLI(ctx, args)
	case name == "build":
		return buildCLI(ctx, args)
	case name == "doctor":
		return doctor(ctx, args...)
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
		return status("")
	case name == "status" && len(args) == 1:
		return status(args[0])
	case name == "focus" && len(args) == 2:
		return focus(ctx, args[0], args[1])
	case name == "questions" && len(args) == 1:
		j, e := load(args[0])
		if e != nil {
			return e
		}
		return j.printDecisions(true)
	case name == "clarify" && len(args) == 1:
		if e := checkHerdr(ctx); e != nil {
			return e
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
		wake, e := watchChef(ctx, os.Stderr, 2*time.Second)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		if wake {
			os.Exit(2)
		}
		return
	}
	if e := cli(ctx, os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, "kitchen:", e)
		os.Exit(1)
	}
}
