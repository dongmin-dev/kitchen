package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"syscall"
	"time"
)

type buildRecord struct {
	Started       time.Time `json:"started"`
	Host          string    `json:"host"`
	Kind          string    `json:"kind"`
	Scope         string    `json:"scope"`
	ElapsedMillis int64     `json:"elapsed_ms"`
	Success       bool      `json:"success"`
}

func (run *Run) recordBuild(start time.Time, kind, scope string, success bool) {
	record := buildRecord{
		Started:       start,
		Host:          buildHostLabel(run.Config.BuildHost),
		Kind:          kind,
		Scope:         scope,
		ElapsedMillis: time.Since(start).Milliseconds(),
		Success:       success,
	}
	file, writeErr := os.OpenFile(run.path("builds.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if writeErr == nil {
		defer file.Close()
		writeErr = json.NewEncoder(file).Encode(record)
	}
	if writeErr != nil {
		fmt.Fprintln(os.Stderr, "Kitchen could not record build:", writeErr)
	}
}

func (run *Run) printBuilds() {
	fmt.Println("build host:", buildHostLabel(run.Config.BuildHost))
	file, err := os.Open(run.path("builds.jsonl"))
	if err != nil {
		return
	}
	defer file.Close()
	total, failed := 0, 0
	var last buildRecord
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var record buildRecord
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		total++
		if !record.Success {
			failed++
		}
		last = record
	}
	if total != 0 {
		fmt.Printf("  %d build commands, %d failed · last %s on %s (%s) · %s\n", total, failed, last.Kind, last.Host, time.Duration(last.ElapsedMillis)*time.Millisecond, file.Name())
	}
}
