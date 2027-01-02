package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hookProcessBDStub is a scripted bd stand-in: it prints the argv it received,
// for assertHookProcessBDInvocation, and exits with HOOK_TEST_BD_EXIT.
const hookProcessBDStub = `#!/bin/sh
printf 'bd-argc=%s\n' "$#"
_bd_test_index=0
for _bd_test_arg
do
  printf 'bd-arg-%s=<%s>\n' "$_bd_test_index" "$_bd_test_arg"
  _bd_test_index=$((_bd_test_index + 1))
done
exit "${HOOK_TEST_BD_EXIT:-0}"
`

// hookProcessTimeoutHelperStub stands in for every timeout helper a host may
// put on PATH. The generated section must not call one: bounding hook work is
// bd's job (hookWorkTimeoutDefault).
const hookProcessTimeoutHelperStub = `#!/bin/sh
printf 'timeout-helper-invoked\n' >&2
exit 97
`

type hookProcessCase struct {
	bdExit      int
	shellOption string
	usePOSIXSh  bool
	args        []string
	// bdStub replaces hookProcessBDStub as the stand-in bd.
	bdStub string
	// hostTimeout links the host's real timeout into PATH in place of
	// hookProcessTimeoutHelperStub, the way a user's machine has it.
	hostTimeout string
	env         []string
	hookName    string // default pre-push
	chainBody   string // the <hook>.old beside the hook; empty: none
	trailing    bool   // user content after the section prints "trailing-ran"
}

type hookProcessResult struct {
	output    string
	exitCode  int
	chainRuns int
}

// TestGeneratedHookProcessBoundary runs the generated section in a real shell
// with a stand-in bd. The section is thin by design: argv reaches bd intact,
// every status of bd, 3 included, reaches git unchanged.
func TestGeneratedHookProcessBoundary(t *testing.T) {
	t.Run("shell options preserve argv and status", testHookProcessShellOptions)
	t.Run("POSIX sh preserves argv and status", testHookProcessPOSIXShell)
	t.Run("statuses pass through unchanged", testHookProcessStatuses)
	t.Run("a slow bd is not cut off", testHookProcessSlowBDIsNotCutOff)
}

func testHookProcessShellOptions(t *testing.T) {
	const wantExit = 37
	args := []string{"argument with space", "second-argument"}
	for _, option := range []string{"", "e", "u", "eu"} {
		name := option
		if name == "" {
			name = "default"
		}
		t.Run("set-"+name, func(t *testing.T) {
			result := runGeneratedHookProcess(t, hookProcessCase{
				bdExit:      wantExit,
				shellOption: option,
				args:        args,
			})
			if result.exitCode != wantExit {
				t.Fatalf("generated hook exit = %d, want bd exit %d\n%s", result.exitCode, wantExit, result.output)
			}
			assertHookProcessBDInvocation(t, result.output, "pre-push", args...)
		})
	}
}

func testHookProcessPOSIXShell(t *testing.T) {
	const wantExit = 37
	args := []string{"argument with space", "second-argument"}
	result := runGeneratedHookProcess(t, hookProcessCase{
		bdExit:      wantExit,
		shellOption: "eu",
		usePOSIXSh:  true,
		args:        args,
	})
	if result.exitCode != wantExit {
		t.Fatalf("generated hook exit = %d, want bd exit %d\n%s", result.exitCode, wantExit, result.output)
	}
	assertHookProcessBDInvocation(t, result.output, "pre-push", args...)
}

// testHookProcessStatuses pins that no status is reinterpreted. 124 and
// 142 were the sentinels of the shell-side timeout helpers, and a bd that
// exited with one of them was reported as timed out and let through
// (GH#7087). 3 used to be read as "database not initialized", but the hooks
// command never opens a store, so a 3 is the chained hook's own status.
func testHookProcessStatuses(t *testing.T) {
	tests := []struct {
		name   string
		bdExit int
	}{
		{name: "success", bdExit: 0},
		{name: "chained hook status 3", bdExit: 3},
		{name: "chained hook failure", bdExit: 1},
		{name: "former coreutils sentinel 124", bdExit: 124},
		{name: "SIGKILL status 137", bdExit: 137},
		{name: "former Perl sentinel 142", bdExit: 142},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := runGeneratedHookProcess(t, hookProcessCase{bdExit: tt.bdExit})
			if result.exitCode != tt.bdExit {
				t.Errorf("generated hook exit = %d, want bd's status %d\n%s", result.exitCode, tt.bdExit, result.output)
			}
			if strings.Contains(result.output, "database not initialized") {
				t.Errorf("generated hook reports a missing database\n%s", result.output)
			}
			if strings.Contains(result.output, "timeout-helper-invoked") {
				t.Errorf("generated hook invoked a host timeout helper\n%s", result.output)
			}
		})
	}
}

// testHookProcessSlowBDIsNotCutOff is the regression test for GH#2732: the
// section used to run bd hooks run, and with it the user's chained hook, under
// the host's timeout, so a gate that ran past BEADS_HOOK_TIMEOUT and then
// failed was killed and reported as passed. With the host's real timeout on
// PATH, a bd that outlasts the budget and fails must fail the hook.
func testHookProcessSlowBDIsNotCutOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows' timeout.exe is another program (GH#5503), and Git Bash may not create symlinks")
	}
	timeoutPath, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("no host timeout to tempt the section with")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	result := runGeneratedHookProcess(t, hookProcessCase{
		bdStub:      "#!/bin/sh\n'" + hookProcessShellPath(t, sleepPath) + "' 2\nexit 1\n",
		hostTimeout: timeoutPath,
		env:         []string{hookWorkTimeoutEnv + "=1"},
	})
	if result.exitCode != 1 {
		t.Errorf("generated hook exit = %d, want the slow gate's own status 1\n%s", result.exitCode, result.output)
	}
}

func runGeneratedHookProcess(t *testing.T, tc hookProcessCase) hookProcessResult {
	t.Helper()

	binDir := t.TempDir()
	bdStub := hookProcessBDStub
	if tc.bdStub != "" {
		bdStub = tc.bdStub
	}
	writeHookProcessFixture(t, binDir, "bd", bdStub)
	for _, helper := range []string{"timeout", "gtimeout"} {
		if tc.hostTimeout != "" {
			if err := os.Symlink(tc.hostTimeout, filepath.Join(binDir, helper)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeHookProcessFixture(t, binDir, helper, hookProcessTimeoutHelperStub)
	}

	hookName := tc.hookName
	if hookName == "" {
		hookName = "pre-push"
	}
	hookPath := filepath.Join(t.TempDir(), hookName)
	hookBody := "#!/bin/sh\n" + generateHookSection(hookName)
	if tc.trailing {
		hookBody += "printf 'trailing-ran\\n'\n"
	}
	writeHookProcessFixture(t, filepath.Dir(hookPath), hookName, hookBody)
	if tc.chainBody != "" {
		writeHookProcessFixture(t, filepath.Dir(hookPath), hookName+".old", tc.chainBody)
	}
	countPath := filepath.Join(t.TempDir(), "chain-count")
	controlledPath := hookProcessShellPath(t, binDir)

	controlScript := `PATH=$1
export PATH
shift
case "$1" in
  "") ;;
  e) set -e ;;
  u) set -u ;;
  eu) set -eu ;;
  *) exit 95 ;;
esac
shift
_bd_test_hook=$1
shift
. "$_bd_test_hook"
`
	// $0 is the hook's own path, as when git runs it: the section finds
	// <hook>.old beside the hook through $0.
	shellHookPath := hookProcessShellPath(t, hookPath)
	shellPath := hookProcessShell(t)
	commandArgs := []string{"--noprofile", "--norc", "-c", controlScript, shellHookPath, controlledPath, tc.shellOption, shellHookPath}
	if tc.usePOSIXSh {
		shellPath = hookProcessPOSIXShell(t)
		commandArgs = []string{"-c", controlScript, shellHookPath, controlledPath, tc.shellOption, shellHookPath}
	}
	commandArgs = append(commandArgs, tc.args...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, shellPath, commandArgs...)
	cmd.WaitDelay = time.Second
	cmd.Env = append(append(hookProcessEnv(), "HOOK_TEST_BD_EXIT="+strconv.Itoa(tc.bdExit), "HOOK_TEST_CHAIN_COUNT="+countPath), tc.env...)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("generated hook exceeded process-test deadline: %v\n%s", ctx.Err(), string(output))
	}
	exitCode := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run generated hook: %v\n%s", err, string(output))
		}
		exitCode = exitErr.ExitCode()
	}
	runs := 0
	if counted, err := os.ReadFile(countPath); err == nil {
		runs = strings.Count(string(counted), "run\n")
	}
	return hookProcessResult{output: string(output), exitCode: exitCode, chainRuns: runs}
}

func writeHookProcessFixture(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s fixture: %v", name, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("make %s fixture executable: %v", name, err)
	}
}

func assertHookProcessBDInvocation(t *testing.T, output, hookName string, hookArgs ...string) {
	t.Helper()
	wantArgs := append([]string{"hooks", "run", hookName}, hookArgs...)
	if marker := fmt.Sprintf("bd-argc=%d", len(wantArgs)); !strings.Contains(output, marker) {
		t.Errorf("output missing %q\n%s", marker, output)
	}
	for index, arg := range wantArgs {
		marker := fmt.Sprintf("bd-arg-%d=<%s>", index, arg)
		if !strings.Contains(output, marker) {
			t.Errorf("output missing argument marker %q\n%s", marker, output)
		}
	}
}

func hookProcessShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		gitPath, err := exec.LookPath("git.exe")
		if err != nil {
			t.Fatalf("Git for Windows is required to locate Git Bash: %v", err)
		}
		dir := filepath.Dir(gitPath)
		for range 5 {
			for _, candidate := range []string{filepath.Join(dir, "bash.exe"), filepath.Join(dir, "bin", "bash.exe")} {
				if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
					return candidate
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		t.Fatalf("could not locate Git Bash beside %s", gitPath)
	}
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("Bash is required to exercise generated hooks: %v", err)
	}
	return shell
}

func hookProcessPOSIXShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		bashPath := hookProcessShell(t)
		gitRoot := filepath.Dir(filepath.Dir(bashPath))
		candidate := filepath.Join(gitRoot, "usr", "bin", "sh.exe")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		t.Fatalf("could not locate Git for Windows POSIX sh beside %s", bashPath)
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("POSIX sh is required to exercise generated hooks: %v", err)
	}
	return shell
}

func hookProcessShellPath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("resolve shell path %s: %v", path, err)
	}
	if runtime.GOOS != "windows" {
		return filepath.ToSlash(absolute)
	}
	volume := filepath.VolumeName(absolute)
	if len(volume) != 2 || volume[1] != ':' {
		t.Fatalf("Git Bash fixture path must use a drive-letter volume: %q", absolute)
	}
	return "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(absolute[len(volume):])
}

func hookProcessEnv() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "BASH_ENV" || upper == "BASHOPTS" || upper == "ENV" || upper == "SHELLOPTS" ||
			upper == "BEADS_HOOK_TIMEOUT" || upper == "HOOK_TEST_BD_EXIT" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "BASH_ENV=", "ENV=")
}

func hookProcessShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func hookProcessGitEnv(home string, extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+8+len(extra))
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "HOME" || upper == "USERPROFILE" || upper == "BASH_ENV" || upper == "BASHOPTS" || upper == "ENV" || upper == "SHELLOPTS" ||
			strings.HasPrefix(upper, "GIT_") || upper == "HOOK_TEST_BD_EXIT" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"BASH_ENV=",
		"ENV=",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
	return append(env, extra...)
}

func runHookProcessGit(t *testing.T, gitPath, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitPath, args...)
	cmd.Dir = dir
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(output))
	}
	return string(output)
}

// TestGeneratedHookBdPresentLeavesChainToBd is the bd-present control: the
// section hands the hook to bd with its arguments, never runs the <hook>.old
// beside it itself (bd hooks run owns the chain), returns bd's failure and
// falls through to later content on success.
func TestGeneratedHookBdPresentLeavesChainToBd(t *testing.T) {
	args := []string{"remote with space", "https://example.invalid/repo"}
	for _, hookName := range managedHookNames {
		for _, usePOSIXSh := range []bool{false, true} {
			for _, bdExit := range []int{0, 1, 3, 37} {
				t.Run(fmt.Sprintf("%s/posix sh %v/bd exits %d", hookName, usePOSIXSh, bdExit), func(t *testing.T) {
					result := runGeneratedHookProcess(t, hookProcessCase{
						hookName:    hookName,
						bdExit:      bdExit,
						shellOption: "eu",
						usePOSIXSh:  usePOSIXSh,
						args:        args,
						chainBody:   hookProcessChainRecorderBody,
						trailing:    true,
					})
					assertHookProcessBDInvocation(t, result.output, hookName, args...)
					if result.chainRuns != 0 {
						t.Errorf("section ran the chain %d times itself, want 0\n%s", result.chainRuns, result.output)
					}
					if result.exitCode != bdExit {
						t.Errorf("generated hook exit = %d, want bd's status %d\n%s", result.exitCode, bdExit, result.output)
					}
					if got := strings.Contains(result.output, "trailing-ran"); got != (bdExit == 0) {
						t.Errorf("trailing content ran = %v, want %v\n%s", got, bdExit == 0, result.output)
					}
				})
			}
		}
	}
}

// TestGeneratedHookChainsOldHookWhenBDMissing pins GH#6751: when bd is not on
// PATH, a refusing <hook>.old gate must still refuse the git operation.
func TestGeneratedHookChainsOldHookWhenBDMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell process test")
	}
	shellPath := hookProcessPOSIXShell(t)
	hooksDir := t.TempDir()
	writeHookProcessFixture(t, hooksDir, "pre-commit", "#!/bin/sh\n"+generateHookSection("pre-commit"))
	writeHookProcessFixture(t, hooksDir, "pre-commit.old", "#!/bin/sh\necho 'chained gate refused' >&2\nexit 1\n")

	cmd := exec.Command(shellPath, filepath.Join(hooksDir, "pre-commit"))
	cmd.Env = append(hookProcessEnv(), "PATH="+t.TempDir())
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("hook exited 0 with bd missing from PATH; chained pre-commit.old (exit 1) never ran\n%s", output)
	}
	if !strings.Contains(string(output), "chained gate refused") {
		t.Fatalf("hook failed without running pre-commit.old: %v\n%s", err, output)
	}
}

// TestGeneratedHookChainWhenBdMissingRealGit reproduces GH#6751 through git
// itself: a GUI client, cron or a minimal shell runs the hook with a PATH that
// has no bd, and the chained pre-commit.old gate must still decide the commit.
// The hook pins PATH to an empty directory, so the chain runs on shell builtins
// alone under an absolute /bin/sh shebang.
func TestGeneratedHookChainWhenBdMissingRealGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell process test")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git is required: %v", err)
	}
	setup := func(t *testing.T, chainBody string, sentinelDir string) (string, []string, string) {
		t.Helper()
		repoDir := filepath.Join(t.TempDir(), "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatalf("create temporary repository: %v", err)
		}
		gitEnv := hookProcessGitEnv(t.TempDir())
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "init", "--initial-branch=main", ".")
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "config", "core.hooksPath", ".git/hooks")
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "config", "user.name", "Hook Test")
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "config", "user.email", "hook-test@example.invalid")
		if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("initial\n"), 0o600); err != nil {
			t.Fatalf("write tracked fixture: %v", err)
		}
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "add", "--", "tracked.txt")
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "commit", "--no-verify", "-m", "initial")
		baseline := strings.TrimSpace(runHookProcessGit(t, gitPath, repoDir, gitEnv, "rev-parse", "HEAD"))
		if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("changed\n"), 0o600); err != nil {
			t.Fatalf("change tracked fixture: %v", err)
		}
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "add", "--", "tracked.txt")

		hooksDir := filepath.Join(repoDir, ".git", "hooks")
		hookBody := "#!/bin/sh\nPATH=" + hookProcessShellQuote(t.TempDir()) + "\nexport PATH\n" +
			generateHookSection("pre-commit") +
			"printf 'trailing ran\\n' > " + hookProcessShellQuote(filepath.Join(sentinelDir, "trailing")) + "\n"
		writeHookProcessFixture(t, hooksDir, "pre-commit", hookBody)
		if chainBody != "" {
			writeHookProcessFixture(t, hooksDir, "pre-commit.old", chainBody)
		}
		return repoDir, gitEnv, baseline
	}

	t.Run("refusing chain blocks the commit", func(t *testing.T) {
		sentinelDir := t.TempDir()
		repoDir, gitEnv, baseline := setup(t, "#!/bin/sh\necho 'chained gate refused' >&2\nexit 1\n", sentinelDir)
		commit := exec.Command(gitPath, "commit", "-m", "gated")
		commit.Dir = repoDir
		commit.Env = gitEnv
		output, err := commit.CombinedOutput()
		if err == nil {
			t.Fatalf("git commit succeeded with bd missing; the refusing pre-commit.old never ran\n%s", output)
		}
		if !strings.Contains(string(output), "chained gate refused") {
			t.Errorf("commit output missing the chained gate's message\n%s", output)
		}
		if head := strings.TrimSpace(runHookProcessGit(t, gitPath, repoDir, gitEnv, "rev-parse", "HEAD")); head != baseline {
			t.Errorf("HEAD = %s after the refused commit, want unchanged %s", head, baseline)
		}
		if _, err := os.Stat(filepath.Join(sentinelDir, "trailing")); err == nil {
			t.Errorf("trailing hook content ran after the chained gate refused")
		}
	})

	t.Run("passing chain lets the commit and trailing content run", func(t *testing.T) {
		sentinelDir := t.TempDir()
		chainSentinel := filepath.Join(sentinelDir, "chain")
		repoDir, gitEnv, baseline := setup(t, "#!/bin/sh\nprintf 'chain ran\\n' > "+hookProcessShellQuote(chainSentinel)+"\n", sentinelDir)
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "commit", "-m", "gated")
		if _, err := os.Stat(chainSentinel); err != nil {
			t.Errorf("pre-commit.old never ran with bd missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(sentinelDir, "trailing")); err != nil {
			t.Errorf("trailing hook content did not run after the chained gate passed: %v", err)
		}
		if head := strings.TrimSpace(runHookProcessGit(t, gitPath, repoDir, gitEnv, "rev-parse", "HEAD")); head == baseline {
			t.Errorf("HEAD did not advance after the passing commit")
		}
	})

	t.Run("no chain lets the commit proceed", func(t *testing.T) {
		sentinelDir := t.TempDir()
		repoDir, gitEnv, baseline := setup(t, "", sentinelDir)
		runHookProcessGit(t, gitPath, repoDir, gitEnv, "commit", "-m", "no-chain")
		if _, err := os.Stat(filepath.Join(sentinelDir, "trailing")); err != nil {
			t.Errorf("trailing hook content did not run with no chain: %v", err)
		}
		if head := strings.TrimSpace(runHookProcessGit(t, gitPath, repoDir, gitEnv, "rev-parse", "HEAD")); head == baseline {
			t.Errorf("HEAD did not advance with no chain")
		}
	})

	// Scenarios from PR #6840: a foreign hook that only looks like a beads
	// marker must still gate the commit, and a legacy inline bd hook
	// (GH#1120: only the "# bd (beads)" comment) must never be chained into.
	for _, tc := range []struct {
		name    string
		marker  string
		foreign bool
	}{
		{name: "foreign hook merely mentioning BEADS INTEGRATION still chains", marker: "# unrelated hook, see BEADS INTEGRATION docs for context", foreign: true},
		{name: "foreign hook starting with '# --- ' but not the BEGIN marker still chains", marker: "# --- NOTE: not a BEADS INTEGRATION marker", foreign: true},
		{name: "foreign begin-marker-shaped line with extra words still chains", marker: "# --- BEGIN foo BEADS INTEGRATION", foreign: true},
		{name: "legacy inline bd hook is not re-chained", marker: "# bd (beads)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sentinelDir := t.TempDir()
			chainSentinel := filepath.Join(sentinelDir, "chain")
			chainBody := "#!/bin/sh\n" + tc.marker + "\nprintf 'chain ran\\n' > " + hookProcessShellQuote(chainSentinel) +
				"\necho 'chained gate refused' >&2\nexit 9\n"
			repoDir, gitEnv, baseline := setup(t, chainBody, sentinelDir)
			commit := exec.Command(gitPath, "commit", "-m", "gated")
			commit.Dir = repoDir
			commit.Env = gitEnv
			output, err := commit.CombinedOutput()
			head := strings.TrimSpace(runHookProcessGit(t, gitPath, repoDir, gitEnv, "rev-parse", "HEAD"))
			_, chainErr := os.Stat(chainSentinel)
			if tc.foreign {
				if err == nil {
					t.Fatalf("git commit succeeded; the foreign pre-commit.old was misclassified as bd-owned and skipped\n%s", output)
				}
				if chainErr != nil || !strings.Contains(string(output), "chained gate refused") {
					t.Errorf("the foreign pre-commit.old did not run\n%s", output)
				}
				if head != baseline {
					t.Errorf("HEAD = %s after the refused commit, want unchanged %s", head, baseline)
				}
				return
			}
			if err != nil {
				t.Fatalf("git commit failed; the legacy inline bd hook was chained into\n%s", output)
			}
			if chainErr == nil {
				t.Errorf("the legacy inline bd hook ran as a chain\n%s", output)
			}
			if head == baseline {
				t.Errorf("HEAD did not advance after skipping the bd-owned chain")
			}
		})
	}
}

// hookProcessChainRecorderBody is a builtin-only <hook>.old that reports what
// it was given: its argv, BD_GIT_HOOK and stdin. It appends one line to
// HOOK_TEST_CHAIN_COUNT per run and exits HOOK_TEST_CHAIN_EXIT.
const hookProcessChainRecorderBody = `#!/bin/sh
printf 'chain-argc=%s\n' "$#"
_chain_test_index=0
for _chain_test_arg
do
  printf 'chain-arg-%s=<%s>\n' "$_chain_test_index" "$_chain_test_arg"
  _chain_test_index=$((_chain_test_index + 1))
done
printf 'chain-bd-git-hook=<%s>\n' "${BD_GIT_HOOK-unset}"
while IFS= read -r _chain_test_line; do
  printf 'chain-stdin=<%s>\n' "$_chain_test_line"
done
printf 'run\n' >> "${HOOK_TEST_CHAIN_COUNT:?}"
exit "${HOOK_TEST_CHAIN_EXIT:-0}"
`

type hookChainProcessCase struct {
	hookName    string
	chainBody   string // empty: no <hook>.old
	chainMode   os.FileMode
	chainIsDir  bool
	shellOption string
	usePOSIXSh  bool
	slashless   bool   // run the hook as ./<hook> from its own directory, so $0 has no slash
	dirName     string // hooks directory name, to exercise paths with spaces
	args        []string
	stdin       string
	chainExit   int
}

type hookChainProcessResult struct {
	output      string
	exitCode    int
	chainRuns   int
	trailingRan bool
}

// runGeneratedHookChainProcess runs the generated section for tc.hookName with
// bd absent from PATH, so the section's own fallback must decide whether to run
// <hook>.old. Unlike runGeneratedHookProcess it hands the shell the hook's real
// path as $0, which is how the section finds the chain beside it, and the
// PATH it runs under is an empty directory. Trailing user content after the
// section prints "trailing-ran".
func runGeneratedHookChainProcess(t *testing.T, tc hookChainProcessCase) hookChainProcessResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell process test")
	}
	hookName := tc.hookName
	if hookName == "" {
		hookName = "pre-push"
	}
	dirName := tc.dirName
	if dirName == "" {
		dirName = "hooks"
	}
	hooksDir := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("create hooks directory: %v", err)
	}
	writeHookProcessFixture(t, hooksDir, hookName, "#!/bin/sh\n"+generateHookSection(hookName)+"printf 'trailing-ran\\n'\n")
	chainPath := filepath.Join(hooksDir, hookName+".old")
	switch {
	case tc.chainIsDir:
		if err := os.Mkdir(chainPath, 0o755); err != nil {
			t.Fatalf("create directory chain: %v", err)
		}
	case tc.chainBody != "":
		writeHookProcessFixture(t, hooksDir, hookName+".old", tc.chainBody)
		if tc.chainMode != 0 {
			if err := os.Chmod(chainPath, tc.chainMode); err != nil {
				t.Fatalf("chmod chain: %v", err)
			}
		}
	}
	countPath := filepath.Join(t.TempDir(), "chain-count")

	hookArg := filepath.Join(hooksDir, hookName)
	source := `. "$0"`
	if tc.slashless {
		hookArg = hookName
		source = `. "./$0"`
	}
	script := source + "\n"
	if tc.shellOption != "" {
		script = "set -" + tc.shellOption + "\n" + script
	}
	shellPath := hookProcessShell(t)
	commandArgs := []string{"--noprofile", "--norc", "-c", script, hookArg}
	if tc.usePOSIXSh {
		shellPath = hookProcessPOSIXShell(t)
		commandArgs = []string{"-c", script, hookArg}
	}
	commandArgs = append(commandArgs, tc.args...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, shellPath, commandArgs...)
	cmd.WaitDelay = time.Second
	cmd.Dir = hooksDir
	cmd.Stdin = strings.NewReader(tc.stdin)
	env := make([]string, 0, len(hookProcessEnv())+3)
	for _, entry := range hookProcessEnv() {
		if key, _, _ := strings.Cut(entry, "="); key == "PATH" || key == "BD_GIT_HOOK" {
			continue
		}
		env = append(env, entry)
	}
	cmd.Env = append(env,
		"PATH="+t.TempDir(),
		"HOOK_TEST_CHAIN_COUNT="+countPath,
		"HOOK_TEST_CHAIN_EXIT="+strconv.Itoa(tc.chainExit),
	)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("generated hook exceeded process-test deadline: %v\n%s", ctx.Err(), string(output))
	}
	exitCode := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run generated hook: %v\n%s", err, string(output))
		}
		exitCode = exitErr.ExitCode()
	}
	runs := 0
	if counted, err := os.ReadFile(countPath); err == nil {
		runs = strings.Count(string(counted), "run\n")
	}
	return hookChainProcessResult{
		output:      string(output),
		exitCode:    exitCode,
		chainRuns:   runs,
		trailingRan: strings.Contains(string(output), "trailing-ran"),
	}
}

func assertHookChainInvocation(t *testing.T, output string, args ...string) {
	t.Helper()
	if marker := fmt.Sprintf("chain-argc=%d", len(args)); !strings.Contains(output, marker) {
		t.Errorf("output missing %q\n%s", marker, output)
	}
	for index, arg := range args {
		if marker := fmt.Sprintf("chain-arg-%d=<%s>", index, arg); !strings.Contains(output, marker) {
			t.Errorf("output missing chain argument marker %q\n%s", marker, output)
		}
	}
}

// TestGeneratedHookChainFallbackProcess drives the bd-missing fallback: the
// section runs <hook>.old exactly once with the hook's own argv, stdin and
// BD_GIT_HOOK=1 (what runChainedHook would have handed it), falls through to
// trailing content on success, and fails with the chain's status otherwise.
func TestGeneratedHookChainFallbackProcess(t *testing.T) {
	args := []string{"argument with space", "", "second-argument"}
	stdin := "refs/heads/main 1111 refs/heads/main 0000\nsecond line\n"
	shells := []struct {
		name       string
		option     string
		usePOSIXSh bool
	}{
		{name: "bash"},
		{name: "bash set -eu", option: "eu"},
		{name: "sh", usePOSIXSh: true},
		{name: "sh set -eu", option: "eu", usePOSIXSh: true},
	}
	for _, shell := range shells {
		for _, status := range []int{0, 1, 3, 37} {
			t.Run(fmt.Sprintf("%s/exit %d", shell.name, status), func(t *testing.T) {
				result := runGeneratedHookChainProcess(t, hookChainProcessCase{
					chainBody:   hookProcessChainRecorderBody,
					shellOption: shell.option,
					usePOSIXSh:  shell.usePOSIXSh,
					args:        args,
					stdin:       stdin,
					chainExit:   status,
				})
				if result.exitCode != status {
					t.Errorf("hook exit = %d, want the chain's %d\n%s", result.exitCode, status, result.output)
				}
				if result.chainRuns != 1 {
					t.Errorf("chain ran %d times, want exactly once\n%s", result.chainRuns, result.output)
				}
				if result.trailingRan != (status == 0) {
					t.Errorf("trailing content ran = %v, want %v\n%s", result.trailingRan, status == 0, result.output)
				}
				assertHookChainInvocation(t, result.output, args...)
				for _, want := range []string{
					"chain-bd-git-hook=<1>",
					"chain-stdin=<refs/heads/main 1111 refs/heads/main 0000>",
					"chain-stdin=<second line>",
				} {
					if !strings.Contains(result.output, want) {
						t.Errorf("output missing %q\n%s", want, result.output)
					}
				}
			})
		}
	}

	t.Run("hook path with spaces", func(t *testing.T) {
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{
			chainBody: hookProcessChainRecorderBody,
			dirName:   "hooks dir with spaces",
			args:      args,
			chainExit: 5,
		})
		if result.exitCode != 5 || result.chainRuns != 1 {
			t.Fatalf("hook exit = %d with %d chain runs, want 5 and one run\n%s", result.exitCode, result.chainRuns, result.output)
		}
		assertHookChainInvocation(t, result.output, args...)
	})

	t.Run("slash-less $0 finds the chain beside the hook", func(t *testing.T) {
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{
			chainBody:  hookProcessChainRecorderBody,
			usePOSIXSh: true,
			slashless:  true,
			chainExit:  6,
		})
		if result.exitCode != 6 || result.chainRuns != 1 {
			t.Fatalf("hook exit = %d with %d chain runs, want 6 and one run\n%s", result.exitCode, result.chainRuns, result.output)
		}
	})

	t.Run("each managed hook chains its own .old", func(t *testing.T) {
		for _, hookName := range managedHookNames {
			result := runGeneratedHookChainProcess(t, hookChainProcessCase{
				hookName:  hookName,
				chainBody: hookProcessChainRecorderBody,
				args:      []string{"only-arg"},
				chainExit: 9,
			})
			if result.exitCode != 9 || result.chainRuns != 1 {
				t.Errorf("%s: hook exit = %d with %d chain runs, want 9 and one run\n%s", hookName, result.exitCode, result.chainRuns, result.output)
			}
			assertHookChainInvocation(t, result.output, "only-arg")
		}
	})
}

// TestGeneratedHookChainFallbackClassification pins which <hook>.old files the
// bd-missing fallback runs. A beads callback is skipped: it would re-enter bd,
// which is what runChainedHook's getHookVersion check refuses (GH#843,
// GH#1120). A foreign hook that only resembles one runs. Each fixture records
// a run and exits 1, so a skipped chain leaves the hook at 0 with no run, and
// each decision is checked against getHookVersion as well.
func TestGeneratedHookChainFallbackClassification(t *testing.T) {
	const record = "printf 'run\\n' >> \"$HOOK_TEST_CHAIN_COUNT\"\nexit 1\n"
	tests := []struct {
		name     string
		body     string
		wantSkip bool
		// goSkip is getHookVersion's decision when it differs from the shell's
		// on purpose; nil means the two agree.
		goSkip *bool
	}{
		{name: "section marker", body: "#!/bin/sh\n# --- BEGIN BEADS INTEGRATION v0.40.0 ---\n# --- END BEADS INTEGRATION v0.40.0 ---\n" + record, wantSkip: true},
		{name: "section marker mid-line", body: "#!/bin/sh\necho '# --- BEGIN BEADS INTEGRATION v0.40.0 ---'\n" + record, wantSkip: true},
		{name: "thin shim", body: "#!/bin/sh\n# bd-shim v1\n" + record, wantSkip: true},
		{name: "indented shim marker", body: "#!/bin/sh\n  # bd-shim v2\n" + record, wantSkip: true},
		{name: "legacy version marker", body: "#!/bin/sh\n# bd-hooks-version: 0.55.0\n" + record, wantSkip: true},
		{name: "inline hook marker", body: "#!/bin/sh\n# bd (beads) pre-push hook\n" + record, wantSkip: true},
		{name: "delegator", body: "#!/bin/sh\nbd hooks run pre-push \"$@\"\n" + record, wantSkip: true},
		{name: "exec delegator", body: "#!/bin/sh\nexec bd hooks run pre-push \"$@\"\n" + record, wantSkip: true},
		{name: "commented delegator", body: "#!/bin/sh\n# bd hooks run pre-push\n" + record, wantSkip: true},
		{name: "substituted delegator", body: "#!/bin/sh\n_out=\"$(bd hooks run pre-push)\"\n" + record, wantSkip: true},
		{name: "bare delegator at end of file", body: "#!/bin/sh\n" + record + "bd hooks run", wantSkip: true},
		{name: "CRLF shim", body: "#!/bin/sh\r\n# bd-shim v1\r\n" + record, wantSkip: true},
		{name: "CRLF delegator", body: "#!/bin/sh\r\nbd hooks run\r\n" + record, wantSkip: true},
		{name: "marker on a last line without newline", body: "#!/bin/sh\n" + record + "# bd-shim v1", wantSkip: true},

		{name: "foreign NOTE comment", body: "#!/bin/sh\n# --- NOTE: not a BEADS INTEGRATION marker\n" + record},
		{name: "foreign BEGIN with a word between", body: "#!/bin/sh\n# --- BEGIN foo BEADS INTEGRATION\n" + record},
		{name: "foreign BEGIN with doubled space", body: "#!/bin/sh\n# --- BEGIN BEADS  INTEGRATION\n" + record},
		{name: "mid-line legacy version text", body: "#!/bin/sh\necho '# bd-hooks-version: 1'\n" + record},
		{name: "inline marker without space", body: "#!/bin/sh\n# bd(beads)\n" + record},
		{name: "longer command name", body: "#!/bin/sh\n# mybd hooks run\n" + record},
		{name: "longer subcommand", body: "#!/bin/sh\n# bd hooks runner\n" + record},
		{name: "plain foreign gate", body: "#!/bin/sh\n" + record},
		// Go's \s+ also accepts runs of whitespace; the shell matches single
		// spaces only and runs the rest, which cannot recurse with bd missing.
		{name: "whitespace-run delegator", body: "#!/bin/sh\n# bd  hooks\trun\n" + record, goSkip: hookProcessBool(true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := runGeneratedHookChainProcess(t, hookChainProcessCase{chainBody: tt.body, usePOSIXSh: true, shellOption: "eu"})
			if tt.wantSkip {
				if result.exitCode != 0 || result.chainRuns != 0 || !result.trailingRan {
					t.Errorf("beads callback was not skipped: exit %d, %d chain runs, trailing ran %v\n%s", result.exitCode, result.chainRuns, result.trailingRan, result.output)
				}
			} else if result.exitCode != 1 || result.chainRuns != 1 || result.trailingRan {
				t.Errorf("foreign gate did not decide the hook: exit %d, %d chain runs, trailing ran %v\n%s", result.exitCode, result.chainRuns, result.trailingRan, result.output)
			}

			goWant := tt.wantSkip
			if tt.goSkip != nil {
				goWant = *tt.goSkip
			}
			path := filepath.Join(t.TempDir(), "pre-push.old")
			if err := os.WriteFile(path, []byte(tt.body), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			info, err := getHookVersion(path)
			if err != nil {
				t.Fatalf("getHookVersion: %v", err)
			}
			if got := info.IsBdHook || info.IsExternalIntegration; got != goWant {
				t.Errorf("getHookVersion skip = %v, want %v (%+v)", got, goWant, info)
			}
		})
	}

	t.Run("absent chain falls through", func(t *testing.T) {
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{usePOSIXSh: true, shellOption: "eu"})
		if result.exitCode != 0 || !result.trailingRan || strings.TrimSpace(strings.ReplaceAll(result.output, "trailing-ran", "")) != "" {
			t.Errorf("want a silent fall-through, got exit %d\n%s", result.exitCode, result.output)
		}
	})
	t.Run("non-executable chain falls through", func(t *testing.T) {
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{chainBody: "#!/bin/sh\n" + record, chainMode: 0o644, usePOSIXSh: true, shellOption: "eu"})
		if result.exitCode != 0 || result.chainRuns != 0 || !result.trailingRan {
			t.Errorf("want a silent fall-through, got exit %d with %d runs\n%s", result.exitCode, result.chainRuns, result.output)
		}
	})
	t.Run("directory chain falls through", func(t *testing.T) {
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{chainIsDir: true, usePOSIXSh: true, shellOption: "eu"})
		if result.exitCode != 0 || !result.trailingRan {
			t.Errorf("want a silent fall-through, got exit %d\n%s", result.exitCode, result.output)
		}
	})
	t.Run("unreadable executable chain is attempted", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode 0111 file")
		}
		result := runGeneratedHookChainProcess(t, hookChainProcessCase{chainBody: "#!/bin/sh\n" + record, chainMode: 0o111, usePOSIXSh: true, shellOption: "eu"})
		if result.exitCode == 0 || result.trailingRan {
			t.Errorf("an unreadable executable chain was treated as a beads callback: exit %d\n%s", result.exitCode, result.output)
		}
	})
}

func hookProcessBool(value bool) *bool {
	return &value
}
