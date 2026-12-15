package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"syscall"
	"time"
)

// Log routing evidence, never user-supplied command lines, output or environment.
type buildRecord struct {
	Started time.Time `json:"started"`
	Host    string    `json:"host"`
	Kind    string    `json:"kind"`
	Scope   string    `json:"scope"`
	Elapsed int64     `json:"elapsed_ms"`
	Success bool      `json:"success"`
}

func (run *Run) recordBuild(start time.Time, kind, scope string, err error) {
	record := buildRecord{Started: start, Host: buildHostLabel(run.Config.BuildHost), Kind: kind, Scope: scope, Elapsed: time.Since(start).Milliseconds(), Success: err == nil}
	f, e := os.OpenFile(run.path("builds.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if e == nil {
		defer f.Close()
		e = json.NewEncoder(f).Encode(record)
	}
	if e != nil {
		fmt.Fprintln(os.Stderr, "Kitchen could not record build:", e)
	}
}

func (run *Run) printBuilds() {
	fmt.Println("build host:", buildHostLabel(run.Config.BuildHost))
	file, err := os.Open(run.path("builds.jsonl"))
	if err != nil {
		return
	}
	defer file.Close()
	n, failed := 0, 0
	var last buildRecord
	s := bufio.NewScanner(file)
	for s.Scan() {
		var record buildRecord
		if json.Unmarshal(s.Bytes(), &record) != nil {
			continue
		}
		n++
		if !record.Success {
			failed++
		}
		last = record
	}
	if n != 0 {
		fmt.Printf("  %d build commands, %d failed · last %s on %s (%s) · %s\n", n, failed, last.Kind, last.Host, time.Duration(last.Elapsed)*time.Millisecond, file.Name())
	}
}
