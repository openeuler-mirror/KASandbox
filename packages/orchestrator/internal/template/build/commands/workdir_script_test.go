package commands

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run under POSIX sh (as used by Android) and Bash, without dirname in PATH.
// All writes stay in t.TempDir; chown is recorded rather than run on the host.
func runWorkdirScript(t *testing.T, shell, script, path, cwd string, envs ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-c", script)
	cmd.Dir = cwd
	cmd.Env = append([]string{"PATH=" + path, "WORKDIR_CHOWN_LOG=" + filepath.Join(cwd, "chown.log")}, envs...)
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("WORKDIR script did not finish: %v\n%s", ctx.Err(), output)
	}
	return string(output), err
}

func writeWorkdirTestTool(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func workdirTestTools(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Keep touch available so injection tests would create their marker if a
	// command substitution were accidentally evaluated. dirname stays absent.
	for _, tool := range []string{"mkdir", "touch"} {
		binary, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(binary, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkdirTestTool(t, filepath.Join(bin, "chown"), `printf '%s\n' "$@" > "$WORKDIR_CHOWN_LOG"`)
	return bin
}

func assertWorkdirChown(t *testing.T, dir, owner, firstNew string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "chown.log"))
	if err != nil {
		t.Fatal(err)
	}
	expected := "-R\n--\n" + owner + "\n" + firstNew + "\n"
	if string(data) != expected {
		t.Fatalf("chown arguments = %q, want %q", data, expected)
	}
}

func TestWorkdirCreatesMissingDirectoryWithoutDirname(t *testing.T) {
	for _, shell := range []string{"/bin/sh", "/bin/bash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			dir := t.TempDir()
			bin := workdirTestTools(t, dir)
			firstNew := filepath.Join(dir, "new")
			target := filepath.Join(firstNew, "nested")
			output, err := runWorkdirScript(t, shell, createWorkdirCommand(target, "root"), bin, dir)
			if err != nil {
				t.Fatalf("create directory: %v\n%s", err, output)
			}
			info, err := os.Stat(target)
			if err != nil || !info.IsDir() {
				t.Fatalf("target directory not created: %v", err)
			}
			assertWorkdirChown(t, dir, "root:root", firstNew)
		})
	}
}

func TestWorkdirExistingDirectoryNeedsNoTools(t *testing.T) {
	dir := t.TempDir()
	output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(dir, "root"), dir, dir)
	if err != nil {
		t.Fatalf("existing directory: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(dir, "chown.log")); !os.IsNotExist(err) {
		t.Fatalf("existing directory should not be chowned: %v", err)
	}
}

func TestWorkdirPathsArePassedLiterally(t *testing.T) {
	dir := t.TempDir()
	bin := workdirTestTools(t, dir)
	firstNew := filepath.Join(dir, "project \"quoted\" 'quoted' $(touch injected) `touch injected-backtick`")
	target := filepath.Join(firstNew, "nested")
	output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(target, "root"), bin, dir)
	if err != nil {
		t.Fatalf("create literal path: %v\n%s", err, output)
	}
	assertWorkdirChown(t, dir, "root:root", firstNew)
	output, err = runWorkdirScript(t, "/bin/sh", workdirPathCommand(target), bin, dir)
	if err != nil || strings.TrimSuffix(output, "\n") != target {
		t.Fatalf("resolve path = %q, %v; want %q", output, err, target)
	}
	if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
		t.Fatalf("path was interpreted as a command: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "injected-backtick")); !os.IsNotExist(err) {
		t.Fatalf("path was interpreted as a command: %v", err)
	}
}

func TestWorkdirExpandsEnvironmentReferences(t *testing.T) {
	for _, shell := range []string{"/bin/sh", "/bin/bash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			dir := t.TempDir()
			bin := workdirTestTools(t, dir)
			name := "project with spaces \"double\" 'single' $(touch injected) `touch injected-backtick` * $HOME"
			firstNew := filepath.Join(dir, name)
			target := dir + "/$WORKDIR_NAME/${USER}/${WORKDIR_SUFFIX}"
			want := filepath.Join(firstNew, "root", "app")
			envs := []string{"WORKDIR_NAME=" + name, "USER=root", "WORKDIR_SUFFIX=app"}
			output, err := runWorkdirScript(t, shell, createWorkdirCommand(target, "root"), bin, dir, envs...)
			if err != nil {
				t.Fatalf("create expanded directory: %v\n%s", err, output)
			}
			assertWorkdirChown(t, dir, "root:root", firstNew)
			output, err = runWorkdirScript(t, shell, workdirPathCommand(target), bin, dir, envs...)
			if err != nil || strings.TrimSuffix(output, "\n") != want {
				t.Fatalf("resolve expanded path = %q, %v; want %q", output, err, want)
			}
			for _, marker := range []string{"injected", "injected-backtick"} {
				if _, err := os.Stat(filepath.Join(dir, marker)); !os.IsNotExist(err) {
					t.Fatalf("environment value executed a command: %v", err)
				}
			}
		})
	}
}

func TestWorkdirEscapedAndUnsupportedExpansionsStayLiteral(t *testing.T) {
	for _, shell := range []string{"/bin/sh", "/bin/bash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			dir := t.TempDir()
			bin := workdirTestTools(t, dir)
			target := dir + `/\$USER/\${HOME}/${UNSET:-$(touch injected)}/$((1+1))`
			want := dir + `/$USER/${HOME}/${UNSET:-$(touch injected)}/$((1+1))`
			envs := []string{"USER=root", "HOME=/root"}
			output, err := runWorkdirScript(t, shell, createWorkdirCommand(target, "root"), bin, dir, envs...)
			if err != nil {
				t.Fatalf("create literal directory: %v\n%s", err, output)
			}
			output, err = runWorkdirScript(t, shell, workdirPathCommand(target), bin, dir, envs...)
			if err != nil || strings.TrimSuffix(output, "\n") != want {
				t.Fatalf("resolve literal path = %q, %v; want %q", output, err, want)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
				t.Fatalf("unsupported expansion executed a command: %v", err)
			}
		})
	}
}

func TestWorkdirPreservesSymlinkParentResolution(t *testing.T) {
	dir := t.TempDir()
	bin := workdirTestTools(t, dir)
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	target := link + "/new/nested/"
	output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(target, "root"), bin, dir)
	if err != nil {
		t.Fatalf("create under symlink: %v\n%s", err, output)
	}
	if info, err := os.Stat(filepath.Join(realDir, "new", "nested")); err != nil || !info.IsDir() {
		t.Fatalf("target directory not created under symlink: %v", err)
	}
	assertWorkdirChown(t, dir, "root:root", link+"/new")
}

func TestWorkdirInvalidPathsFailPromptly(t *testing.T) {
	for _, kind := range []string{"empty", "relative", "file", "file-parent", "dangling-symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			wantError := "path is not a directory"
			switch kind {
			case "empty", "relative":
				if kind == "empty" {
					target = ""
				} else {
					target = "relative/path"
				}
				wantError = "expected an absolute path"
			case "file", "file-parent":
				if err := os.WriteFile(target, []byte("existing file"), 0o644); err != nil {
					t.Fatal(err)
				}
				if kind == "file-parent" {
					target += "/child"
				}
			case "dangling-symlink":
				if err := os.Symlink(filepath.Join(dir, "missing"), target); err != nil {
					t.Fatal(err)
				}
			}
			output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(target, "root"), dir, dir)
			if err == nil || !strings.Contains(output, wantError) {
				t.Fatalf("expected %q error, got %v\n%s", wantError, err, output)
			}
		})
	}
}

func TestWorkdirToolFailuresAreReported(t *testing.T) {
	for _, tool := range []string{"mkdir", "chown"} {
		t.Run(tool, func(t *testing.T) {
			dir := t.TempDir()
			bin := workdirTestTools(t, dir)
			// Replace the tool (mkdir is a symlink to the real host binary).
			toolPath := filepath.Join(bin, tool)
			if err := os.Remove(toolPath); err != nil {
				t.Fatal(err)
			}
			writeWorkdirTestTool(t, toolPath, "printf 'simulated "+tool+" failure\\n' >&2\nexit 1\n")
			target := filepath.Join(dir, "new", "nested")
			output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(target, "root"), bin, dir)
			if err == nil || !strings.Contains(output, "simulated "+tool+" failure") || !strings.Contains(output, "WORKDIR: failed") {
				t.Fatalf("expected tool error, got %v\n%s", err, output)
			}
			if tool == "mkdir" {
				if _, err := os.Stat(filepath.Join(dir, "chown.log")); !os.IsNotExist(err) {
					t.Fatalf("chown ran after mkdir failed: %v", err)
				}
			}
		})
	}
}

func TestWorkdirMissingToolsFailPromptly(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "new", "nested")
	output, err := runWorkdirScript(t, "/bin/sh", createWorkdirCommand(target, "root"), dir, dir)
	if err == nil || !strings.Contains(output, "WORKDIR: failed to create directory") {
		t.Fatalf("expected missing mkdir error, got %v\n%s", err, output)
	}
}
