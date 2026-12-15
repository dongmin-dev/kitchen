package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

//go:embed builder.sh
var builderScript string

func remoteShell(host, mode, script string) []string {
	required := "no"
	name := strings.Split(strings.ToLower(host), "@")
	if strings.Split(name[len(name)-1], ".")[0] == "mac-mini" {
		required = "yes"
	}
	invocation := "exec /bin/sh -c " + shellQuote(builderScript) + " kitchen " + required + " " + shellQuote(mode) + " " + shellQuote(script)
	return []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10", "-o", "ConnectionAttempts=3", host, "zsh -lc " + shellQuote(invocation)}
}

func cacheCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("cache", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := flags.String("host", initial, "SSH builder with a configured SSD")
	clear := flags.String("clear", "", "remove only one cache: derived-data, npm, cocoapods or swiftpm")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !validHost(*host) || *host == "" || flags.NArg() != 0 {
		return errors.New("expected --host HOST")
	}
	script := `set -eu
cd "${KITCHEN_SSD:?}"
`
	switch *clear {
	case "":
	case "derived-data", "npm", "cocoapods", "swiftpm":
		script += "find " + shellQuote(*clear) + " -xdev -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +\n"
	default:
		return errors.New("unknown cache name")
	}
	script += "du -sh work derived-data npm cocoapods swiftpm tmp artifacts"
	timed, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := newProcess(timed, ".", remoteShell(*host, "cache", script)...)
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("remote cache: %w", err)
	}
	return nil
}
