package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Proof is fixed at dispatch. Workers can change the implementation, never
// the command that decides whether a dependent task may consume it.
type Proof struct {
	Mode    string `json:"mode"`
	Expect  string `json:"expect"`
	Command string `json:"command,omitempty"`
	Failure string `json:"failure,omitempty"`
}

func (proof *Proof) scripted() bool {
	return proof != nil && proof.Command != ""
}

func (proof *Proof) baseline() bool {
	return proof != nil && (proof.Mode == "reproduce" || proof.Mode == "preserve")
}

func (proof *Proof) validate(flow Journey) error {
	if proof == nil || strings.TrimSpace(proof.Expect) == "" {
		return errors.New("set proof.mode and describe the observable result in proof.expect")
	}
	if proof.Mode == "reproduce" {
		if strings.TrimSpace(proof.Failure) == "" || strings.ContainsAny(proof.Failure, "\n\r\x00") || len(proof.Failure) > 1024 {
			return errors.New("proof.failure must be a single distinctive output line of at most 1024 bytes")
		}
	} else if proof.Failure != "" {
		return errors.New("proof.failure applies only to reproduce")
	}
	switch proof.Mode {
	case "verify", "reproduce", "preserve":
		if strings.TrimSpace(proof.Command) == "" || strings.ContainsRune(proof.Command, 0) || len(proof.Command) > 16384 {
			return errors.New("provide a proof.command of 1 to 16384 bytes")
		}
		return nil
	case "web", "ios", "macos":
		if strings.TrimSpace(map[string]string{"web": flow.Web, "ios": flow.IOS, "macos": flow.Mac}[proof.Mode]) == "" {
			return fmt.Errorf("proof requires a %s journey in the task repository", proof.Mode)
		}
	case "review":
	default:
		return fmt.Errorf("unknown proof mode %q", proof.Mode)
	}
	if proof.Command != "" {
		return errors.New("only verify, reproduce and preserve take a proof.command")
	}
	return nil
}

type proofStage string

const (
	baselineStage   proofStage = "baseline"
	workStage       proofStage = "worktree"
	integratedStage proofStage = "integrated"
)

func proofName(i int) string { return fmt.Sprintf("proof-%d", i+1) }

// Keep the product's exit code separate from SSH, unpacking and setup errors.
// A broken builder must never count as reproducing a bug.
const proofRunner = `code=0
/bin/sh -ec "$1" >&2 || code=$?
printf '%s\n' "$code"`

func (proof Proof) judge(stage proofStage, exit int, log *os.File) (Verdict, string) {
	matched := false
	if proof.Mode == "reproduce" {
		if _, err := log.Seek(0, 0); err != nil {
			return verdictError, err.Error()
		}
		scanner := bufio.NewScanner(log)
		scanner.Buffer(nil, 4<<20)
		for scanner.Scan() {
			if scanner.Text() == proof.Failure {
				matched = true
				break
			}
		}
		if err := scanner.Err(); err != nil {
			return verdictError, err.Error()
		}
		if stage == baselineStage {
			if exit == 1 && matched {
				return verdictPass, "reproduced the expected failure"
			}
			return verdictBlocked, "expected exit 1 and the exact failure line before editing"
		}
		if matched && exit == 0 {
			return verdictBlocked, "failure line still present despite exit 0"
		}
		if !matched && exit != 0 {
			return verdictBlocked, "unexpected failure, inspect setup and output"
		}
	}
	switch {
	case exit == 0:
		return verdictPass, "command passed"
	case exit == 1 && stage != baselineStage:
		return verdictFail, "assertion failed"
	default:
		return verdictBlocked, "check the environment and command"
	}
}

type proofRecord struct {
	Task     int               `json:"task"`
	Stage    proofStage        `json:"stage"`
	Started  time.Time         `json:"started"`
	Head     string            `json:"head"`
	Siblings map[string]string `json:"siblings,omitempty"`
	Exit     *int              `json:"exit,omitempty"`
	Report
}

func (target Target) proofAt(ctx context.Context, i int, stage proofStage, head string, heads map[string]string) Report {
	dir, err := target.newTree(ctx, proofName(i), head)
	if err == nil {
		defer target.retireCheck(dir)
		err = target.placeSiblings(ctx, filepath.Dir(dir), target.Name, heads)
	}
	if err != nil {
		return Report{Repo: target.Name, Name: proofName(i), Status: verdictError, Detail: err.Error()}
	}
	return target.runProof(ctx, i, stage, dir, head, heads)
}

func (target Target) runProof(ctx context.Context, i int, stage proofStage, dir, head string, heads map[string]string) (report Report) {
	proof := target.Plan.Tasks[i].Proof
	ctx, cancel := context.WithTimeout(ctx, time.Duration(target.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	report = Report{Repo: target.Name, Name: proofName(i), Status: verdictError}
	log, err := os.CreateTemp(target.dir, report.Name+"-"+string(stage)+"-*.log")
	if err != nil {
		report.Detail = err.Error()
		return
	}
	report.Evidence = log.Name()
	record := proofRecord{Task: i + 1, Stage: stage, Started: time.Now(), Head: head, Siblings: maps.Clone(heads)}
	delete(record.Siblings, target.Name)
	defer func() {
		if err := log.Close(); err != nil {
			report.Status, report.Detail = verdictError, err.Error()
		}
		record.Report = report
		if err := saveJSON(strings.TrimSuffix(log.Name(), ".log")+".json", record); err != nil {
			report.Status, report.Detail = verdictError, err.Error()
		}
		target.recordBuild(record.Started, report.Name+"-"+string(stage), target.Name, report.Status == verdictPass)
		fmt.Printf("  ← %s%s %s %s · %s\n", target.label(), report.Name, stage, report.Status, report.Evidence)
	}()
	workspace, err := target.buildWorkspace(ctx, dir)
	if err != nil {
		report.Detail = err.Error()
		return
	}
	var code bytes.Buffer
	job := buildJob{dir: dir, host: target.Config.BuildHost, workspace: &workspace,
		args: []string{"/bin/sh", "-c", proofRunner, "proof", proof.Command}, stdout: &code, stderr: log}
	if err := job.run(ctx); err != nil {
		report.Detail = err.Error()
		return
	}
	exit, err := strconv.Atoi(strings.TrimSpace(code.String()))
	if err != nil || exit < 0 || exit > 255 {
		report.Detail = "builder did not return a valid proof exit code"
		return
	}
	record.Exit = &exit
	report.Status, report.Detail = proof.judge(stage, exit, log)
	report.Detail = fmt.Sprintf("%s (exit %d)", report.Detail, exit)
	return
}

var errProofRejected = errors.New("task proof rejected")

func requireProof(stage proofStage, report Report) error {
	if report.Status == verdictPass {
		return nil
	}
	return fmt.Errorf("%w: %s %s %s: %s (log %s)", errProofRejected, report.label(), stage, report.Status, report.Detail, report.Evidence)
}

// This is the only path for accepting initial work, including late handoffs.
func (target Target) commitTask(ctx context.Context, i int, dir, base string, heads map[string]string) (string, error) {
	if target.Plan.Tasks[i].Proof.scripted() {
		if err := requireProof(workStage, target.runProof(ctx, i, workStage, dir, base, heads)); err != nil {
			return "", err
		}
	}
	return commitWork(ctx, dir, base, target.taskCommitMessage(i))
}
