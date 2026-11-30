package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func vaultGit(t *testing.T, root string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func testVault(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	vaultGit(t, root, "init", "-q")
	writeFile(t, filepath.Join(root, "graph_base/index.md"), "# Knowledge\n")
	writeFile(t, filepath.Join(root, "graph_base/existing.md"), "---\ntype: entity\n---\nExisting knowledge.\n")
	vaultGit(t, root, "update-index", "--add", "--", "graph_base/index.md", "graph_base/existing.md")
	vaultGit(t, root, "config", "core.hooksPath", ".hooks")
	// This hook deliberately inspects only the index, as GraphPolicy does.
	hook := `#!/bin/sh
set -eu
git ls-files -- graph_base | while IFS= read -r path; do
  case "$path" in */index.md) continue ;; esac
  text=$(git show ":$path")
  if ! printf '%s\n' "$text" | grep -q '^type: '; then
    printf 'validate-script: %s: missing type\n' "$path" >&2
    exit 1
  fi
  case "$text" in *INVALID*)
    printf 'validator stdout\n'
    printf 'validate-script: %s: invalid content\n' "$path" >&2
    exit 7 ;;
  esac
done
`
	path := filepath.Join(root, ".hooks/pre-commit")
	writeFile(t, path, hook)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func runVault(t *testing.T, root, input string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(okfBin, args...)
	cmd.Env = append(os.Environ(), "OKF_VAULT="+root)
	cmd.Stdin = strings.NewReader(input)
	var out, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	err := cmd.Run()
	var failure *exec.ExitError
	if errors.As(err, &failure) {
		code = failure.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("non-JSON stdout: %s; stderr: %s", &out, &diagnostics)
	}
	return out.String(), diagnostics.String(), code
}

func TestE2E_DefaultVaultAndExplicitOverride(t *testing.T) {
	root := testVault(t)
	for _, args := range [][]string{
		{"list"}, {"show", "existing"}, {"backlinks", "existing"},
		{"search", "--text", "knowledge"}, {"graph"},
		{"validate"}, {"validate", "--format", "json"}, {"lint", "--format", "json"},
		{"read", "/index.md"}, {"read", "graph_base/existing.md"},
	} {
		out, stderr, code := runVault(t, root, "", args...)
		if code != 0 {
			t.Errorf("%v: exit %d\n%s\n%s", args, code, out, stderr)
		}
	}
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "only.md"), "---\ntype: entity\n---\nExplicit bundle.\n")
	for _, args := range [][]string{{"list", other}, {"show", other, "only"}, {"read", other, "only.md"}, {"validate", "--format", "json", other}} {
		out, stderr, code := runVault(t, "/does/not/exist", "", args...)
		if code != 0 || !strings.Contains(out, other) {
			t.Errorf("explicit override %v: exit %d\n%s\n%s", args, code, out, stderr)
		}
	}
	// A draft elsewhere must not prevent scoped wiki reads.
	writeFile(t, filepath.Join(root, "graph_base/draft.md"), "Unfinished draft, no YAML.\n")
	if out, stderr, code := runVault(t, root, "", "read", "index.md"); code != 0 || !strings.Contains(out, "Knowledge") {
		t.Fatalf("scoped read: %d\n%s\n%s", code, out, stderr)
	}
}

func TestE2E_WriteUsesHookWithoutChangingGitState(t *testing.T) {
	root := testVault(t)
	indexPath := filepath.Join(root, ".git/index")
	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	objects := string(vaultGit(t, root, "count-objects", "-v"))
	// Fail the test if the CLI or hook attempts git add/commit.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	writeFile(t, wrapper, "#!/bin/sh\ncase \"$1\" in add|commit) echo forbidden-git-operation >&2; exit 99 ;; esac\nexec '"+realGit+"' \"$@\"\n")
	if err = os.Chmod(wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	valid := "---\ntype: entity\n---\nNew knowledge.\n"
	for _, args := range [][]string{{"write", "/resource/new.md"}, {"write", "existing.md"}} {
		out, stderr, code := runVault(t, root, valid, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s\n%s", args, code, out, stderr)
		}
	}
	source := filepath.Join(t.TempDir(), "input.md")
	writeFile(t, source, valid)
	if out, stderr, code := runVault(t, "/bad/default", "", "write", root, "resource/from-file.md", "--file", source); code != 0 {
		t.Fatalf("file input with explicit override: %d\n%s\n%s", code, out, stderr)
	}
	for name, input := range map[string]string{"resource/rejected.md": "No type.\n", "existing.md": "---\ntype: entity\n---\nINVALID\n"} {
		out, stderr, code := runVault(t, root, input, "write", name)
		if code != 1 || !strings.Contains(stderr, "validate-script: graph_base/"+name+":") || !strings.Contains(out, "write rolled back") {
			t.Errorf("rejected %s: exit %d\n%s\n%s", name, code, out, stderr)
		}
		if strings.Contains(input, "INVALID") {
			var report struct{ Hook hookResult }
			if err := json.Unmarshal([]byte(out), &report); err != nil || report.Hook.ExitCode != 7 || report.Hook.Stdout != "validator stdout\n" {
				t.Errorf("lost exact hook diagnostics: %s", out)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "graph_base/resource/rejected.md")); !os.IsNotExist(err) {
		t.Error("invalid new note was not removed")
	}
	saved, _ := os.ReadFile(filepath.Join(root, "graph_base/existing.md"))
	if string(saved) != valid {
		t.Errorf("rejected update did not restore previous bytes: %s", saved)
	}
	after, _ := os.ReadFile(indexPath)
	if !bytes.Equal(before, after) {
		t.Error("real Git index changed")
	}
	if now := string(vaultGit(t, root, "count-objects", "-v")); now != objects {
		t.Errorf("real Git object store changed:\n%s\n%s", objects, now)
	}
	if refs, _ := os.ReadDir(filepath.Join(root, ".git/refs/heads")); len(refs) != 0 {
		t.Error("write created a commit/ref")
	}
}

func TestE2E_VaultRejectsUnsafePathsAndMissingHooks(t *testing.T) {
	root := testVault(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.md"), "private")
	if err := os.Symlink(outside, filepath.Join(root, "graph_base/escape")); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"read", "write"} {
		for _, name := range []string{"../secret.md", "a/../../secret.md", ".hidden.md", "escape/secret.md", "not-markdown.txt"} {
			out, stderr, code := runVault(t, root, "bad", command, name)
			if code != 4 {
				t.Errorf("%s %s: exit %d\n%s\n%s", command, name, code, out, stderr)
			}
		}
	}
	if err := os.Remove(filepath.Join(root, ".hooks/pre-commit")); err != nil {
		t.Fatal(err)
	}
	if out, stderr, code := runVault(t, root, "bad", "write", "new.md"); code != 2 || !strings.Contains(out, "pre-commit hook") {
		t.Fatalf("missing hook: %d\n%s\n%s", code, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(root, "graph_base/new.md")); !os.IsNotExist(err) {
		t.Error("write without hook changed the vault")
	}
	if _, _, code := runVault(t, "", "", "read", "index.md"); code != 4 {
		t.Error("missing default vault should be a usage error")
	}
}

func TestE2E_WriteUsesDefaultGitHook(t *testing.T) {
	root := testVault(t)
	if err := os.Rename(filepath.Join(root, ".hooks/pre-commit"), filepath.Join(root, ".git/hooks/pre-commit")); err != nil {
		t.Fatal(err)
	}
	vaultGit(t, root, "config", "--unset", "core.hooksPath")
	valid := "---\ntype: entity\n---\nKnowledge.\n"
	if out, stderr, code := runVault(t, root, valid, "write", "new.md", "--file", "-"); code != 0 {
		t.Fatalf("default Git hook: %d\n%s\n%s", code, out, stderr)
	}
}
