package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVolumeGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	t.Setenv("VOLUME", filepath.Join(home, "SSD"))
	t.Setenv("FREE", "20000000")
	t.Setenv("UUID", "correct")
	volume := os.Getenv("VOLUME")
	marker := filepath.Join(home, ".kitchen", "build-volume")
	must(t, os.MkdirAll(filepath.Dir(marker), 0700))
	for name, script := range map[string]string{
		"diskutil": "echo plist",
		"plutil":   `case "$2" in MountPoint) echo "$VOLUME";; VolumeUUID) echo "$UUID";; *) exit 1;; esac`,
		"df":       `echo "header"; echo "dev 20000000 0 $FREE 0% /"`,
		"stat":     `echo "123"`,
		"lockf":    `shift 4; exec "$@"`,
	} {
		must(t, os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\n"+script+"\n"), 0700))
	}
	setup := strings.NewReplacer("volume=/Volumes/SSD", "volume=\"$VOLUME\"", "/usr/bin/lockf", "lockf").Replace(builderScript)
	check := func(want string) {
		t.Helper()
		cmd := newProcess(t.Context(), home, "/bin/sh", "-c", setup, "kitchen", "yes", "build", `set -eu; test "$GOCACHE" = "$KITCHEN_SSD/tmp/go-build"; test "$GOMODCACHE" = "$KITCHEN_SSD/tmp/go-mod"; test "$PLATFORMIO_CORE_DIR" = "$KITCHEN_SSD/tmp/platformio"; echo "started:$KITCHEN_SSD:$PATH"`)
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), want) || (err == nil) != strings.HasPrefix(want, "started:") || (err != nil && strings.Contains(string(out), "started:")) {
			t.Fatalf("expected %q got %q %v", want, out, err)
		}
	}
	check("missing")
	must(t, os.WriteFile(marker, []byte("correct\n"), 0600))
	check("not mounted")
	if _, err := os.Stat(volume); !os.IsNotExist(err) {
		t.Fatal("volume stub created")
	}
	must(t, os.Mkdir(volume, 0700))
	t.Setenv("UUID", "wrong")
	check("wrong volume")
	t.Setenv("UUID", "correct")
	check("invalid directory")
	root := filepath.Join(volume, "kitchen-build")
	for _, part := range strings.Fields("work npm swiftpm cocoapods tmp artifacts derived-data") {
		must(t, os.MkdirAll(filepath.Join(root, part), 0700))
	}
	t.Setenv("FREE", "5")
	check("less than 10")
	t.Setenv("FREE", "20000000")
	check("started:" + root)
	bin := filepath.Join(root, "tools", "bin")
	must(t, os.MkdirAll(bin, 0700))
	check("started:" + root + ":" + bin + ":")
	must(t, os.Remove(bin))
	must(t, os.Symlink(home, bin))
	check("invalid directory")
	must(t, os.Remove(bin))
	must(t, os.Mkdir(bin, 0700))
	must(t, os.Remove(filepath.Join(root, "tmp")))
	must(t, os.Symlink(home, filepath.Join(root, "tmp")))
	check("invalid directory")
}

func TestBuilderPolicy(t *testing.T) {
	for _, host := range []string{"mac-mini", "user@Mac-Mini.local"} {
		args := remoteShell(host, "build", "true")
		if !strings.Contains(args[len(args)-1], "kitchen yes ") {
			t.Fatal(host)
		}
	}
	if cacheCLI(t.Context(), []string{"--host", "mac-mini", "--clear", "../work"}) == nil {
		t.Fatal("invalid cache accepted")
	}
}

func TestDefaultBuilder(t *testing.T) {
	fixture(t, "")
	t.Setenv("KITCHEN_BUILD_HOST", "")
	must(t, os.Unsetenv("KITCHEN_BUILD_HOST"))
	check := func(want string, args ...string) {
		t.Helper()
		config, _, err := chefOptions(t.Context(), args)
		must(t, err)
		if config.BuildHost != want {
			t.Fatalf("got %q want %q", config.BuildHost, want)
		}
	}
	check("")
	must(t, os.MkdirAll(stateDir(), 0700))
	path := filepath.Join(stateDir(), "build-host")
	must(t, os.WriteFile(path, []byte("mac-mini\n"), 0600))
	check("mac-mini")
	check("mac-mini", "--local")
	check("", "--build-host=")
	t.Setenv("KITCHEN_BUILD_HOST", "builder")
	check("builder")
	check("other", "--build-host", "other")
	t.Setenv("KITCHEN_BUILD_HOST", "")
	check("")
	must(t, os.Unsetenv("KITCHEN_BUILD_HOST"))
	must(t, os.WriteFile(path, []byte("host\nother"), 0600))
	if _, _, err := chefOptions(t.Context(), nil); err == nil {
		t.Fatal("malformed defaults silently accepted")
	}
}
