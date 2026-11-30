package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/okfcli/okf/internal/cerr"
)

// Keep explicit bundle arguments compatible, including validate's flag order.
func defaultBundleArgs(command string, args []string) []string {
	args = append([]string(nil), args...)
	fallback := os.Getenv("OKF_VAULT")
	position := -1
	switch command {
	case "list", "graph", "index", "search":
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			position = 0
		} else if fallback != "" {
			args = append([]string{fallback}, args...)
			position = 0
		}
	case "show", "backlinks":
		if len(args) == 1 && !strings.HasPrefix(args[0], "-") && fallback != "" {
			args = append([]string{fallback}, args...)
		}
		if len(args) >= 2 {
			position = 0
		}
	case "validate", "lint":
		for i := 0; i < len(args); i++ {
			if args[i] == "--format" {
				i++
			} else if !strings.HasPrefix(args[i], "-") {
				position = i
				break
			}
		}
		if position == -1 && fallback != "" {
			args = append(args, fallback)
			position = len(args) - 1
		}
	}
	if position >= 0 {
		args[position] = bundleDirectory(args[position])
	}
	return args
}

func bundleDirectory(root string) string {
	graph := filepath.Join(root, "graph_base")
	if info, err := os.Stat(graph); err == nil && info.IsDir() {
		return graph
	}
	return root
}

func vaultArgs(command string, args []string) (root, name, source string, err *cerr.Error) {
	var paths []string
	for i := 0; i < len(args); i++ {
		if command == "write" && args[i] == "--file" {
			if source != "" || i+1 >= len(args) {
				return "", "", "", cerr.Usage("write accepts one --file <source> (or - for stdin)")
			}
			i++
			source = args[i]
		} else if strings.HasPrefix(args[i], "-") {
			return "", "", "", cerr.Usage("unknown %s flag: %s", command, args[i])
		} else {
			paths = append(paths, args[i])
		}
	}
	switch len(paths) {
	case 1:
		root, name = os.Getenv("OKF_VAULT"), paths[0]
	case 2:
		root, name = paths[0], paths[1]
	default:
		return "", "", "", cerr.Usage("usage: okf %s [vault] <path> (OKF_VAULT supplies the default vault)", command)
	}
	if root == "" {
		return "", "", "", cerr.Usage("vault path required: set OKF_VAULT or pass an explicit vault")
	}
	return root, name, source, nil
}

// Accept vault-root Markdown links, but never follow links out of graph_base.
func notePath(root, name string) (graph, target string, err *cerr.Error) {
	graph, resolveErr := filepath.EvalSymlinks(bundleDirectory(root))
	if resolveErr != nil {
		return "", "", cerr.IO(resolveErr, "resolve vault %s", root)
	}
	graph, resolveErr = filepath.Abs(graph)
	if resolveErr != nil {
		return "", "", cerr.IO(resolveErr, "resolve vault %s", root)
	}
	info, statErr := os.Stat(graph)
	if statErr != nil || !info.IsDir() {
		return "", "", cerr.IO(statErr, "vault must be a directory: %s", graph)
	}
	name = strings.TrimPrefix(name, "/")
	name = strings.TrimPrefix(name, "graph_base/")
	if strings.Contains(name, "\\") || filepath.Ext(name) != ".md" {
		return "", "", cerr.Usage("note path must be a visible Markdown file inside the vault")
	}
	target = graph
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return "", "", cerr.Usage("note path cannot contain hidden, empty or traversal segments")
		}
		target = filepath.Join(target, part)
		info, e := os.Lstat(target)
		if e != nil && !os.IsNotExist(e) {
			return "", "", cerr.IO(e, "inspect note path")
		}
		if e == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", "", cerr.Usage("note path cannot contain symlinks: %s", target)
		}
	}
	return graph, target, nil
}

func runRead(args []string) {
	root, name, _, err := vaultArgs("read", args)
	if err != nil {
		exitErr(err)
	}
	graph, target, err := notePath(root, name)
	if err != nil {
		exitErr(err)
	}
	content, e := os.ReadFile(target)
	if e != nil {
		exitErr(cerr.IO(e, "read note"))
	}
	relative, _ := filepath.Rel(graph, target)
	outputJSON(map[string]any{"command": "read", "bundle": graph, "path": filepath.ToSlash(relative), "content": string(content)})
}

type hookResult struct {
	Path     string `json:"path"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func gitOutput(root string, env []string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = root, env
	cmd.Stdin = bytes.NewReader(input)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(diagnostics.String()))
	}
	return out, nil
}

func gitPath(root, name string) (string, error) {
	out, err := gitOutput(root, nil, nil, "rev-parse", "--git-path", name)
	path := strings.TrimSpace(string(out))
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return path, err
}

func hookPath(graph string) (root, hook string, err error) {
	out, err := gitOutput(graph, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	root = strings.TrimSpace(string(out))
	hook, err = gitPath(root, "hooks/pre-commit")
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(hook)
	if err != nil {
		return "", "", fmt.Errorf("an executable pre-commit hook is required: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", "", fmt.Errorf("pre-commit hook is not executable: %s", hook)
	}
	return root, hook, nil
}

// Project working notes into a disposable index/object store. Staged-only hook
// policies then inspect new and edited files without touching the real index,
// object store or refs, and without invoking git add or git commit.
func checkHook(root, graph, target, hook string) (hookResult, error) {
	result := hookResult{Path: hook}
	tmp, err := os.MkdirTemp("", "okf-hook-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmp)
	index, err := gitPath(root, "index")
	if err != nil {
		return result, err
	}
	objects, err := gitPath(root, "objects")
	if err != nil {
		return result, err
	}
	objectDir := filepath.Join(tmp, "objects")
	if err = os.Mkdir(objectDir, 0o700); err != nil {
		return result, err
	}
	indexFile := filepath.Join(tmp, "index")
	if content, e := os.ReadFile(index); e == nil {
		if err = os.WriteFile(indexFile, content, 0o600); err != nil {
			return result, err
		}
	} else if !os.IsNotExist(e) {
		return result, e
	}
	env := os.Environ()
	// The hook's validate script must find the same CLI, not an older install.
	executable, err := os.Executable()
	if err != nil {
		return result, err
	}
	values := map[string]string{
		"GIT_INDEX_FILE": indexFile, "GIT_OBJECT_DIRECTORY": objectDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": objects,
		"PATH":                             filepath.Dir(executable) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	if alternate := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); alternate != "" {
		values["GIT_ALTERNATE_OBJECT_DIRECTORIES"] += string(os.PathListSeparator) + alternate
	}
	for key, value := range values {
		var filtered []string
		for _, entry := range env {
			if !strings.HasPrefix(entry, key+"=") {
				filtered = append(filtered, entry)
			}
		}
		env = append(filtered, key+"="+value)
	}
	if _, e := os.Stat(indexFile); os.IsNotExist(e) {
		if _, err = gitOutput(root, env, nil, "read-tree", "--empty"); err != nil {
			return result, err
		}
	}
	relative, _ := filepath.Rel(root, graph)
	names, err := gitOutput(root, nil, nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", relative)
	if err != nil {
		return result, err
	}
	note, _ := filepath.Rel(root, target)
	if !bytes.Contains(append([]byte{0}, names...), []byte("\x00"+filepath.ToSlash(note)+"\x00")) {
		return result, fmt.Errorf("note is excluded by Git ignore rules: %s", note)
	}
	if _, err = gitOutput(root, env, names, "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return result, err
	}
	cmd := exec.Command(hook)
	cmd.Dir, cmd.Env = root, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	if failure, ok := err.(*exec.ExitError); ok {
		result.ExitCode = failure.ExitCode()
		return result, nil
	}
	return result, err
}

func replaceNote(path string, content []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".okf-write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(content)
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func runWrite(args []string) {
	root, name, source, err := vaultArgs("write", args)
	if err != nil {
		exitErr(err)
	}
	graph, target, err := notePath(root, name)
	if err != nil {
		exitErr(err)
	}
	gitRoot, hook, e := hookPath(graph)
	if e != nil {
		exitErr(cerr.IO(e, "resolve vault pre-commit hook"))
	}
	input := os.Stdin
	if source != "" && source != "-" {
		input, e = os.Open(source)
		if e != nil {
			exitErr(cerr.IO(e, "read write input"))
		}
		defer input.Close()
	}
	content, e := io.ReadAll(input)
	if e != nil {
		exitErr(cerr.IO(e, "read write input"))
	}
	previous, e := os.ReadFile(target)
	existed := e == nil
	if e != nil && !os.IsNotExist(e) {
		exitErr(cerr.IO(e, "read previous note"))
	}
	mode := os.FileMode(0o644)
	if existed {
		info, e := os.Stat(target)
		if e != nil {
			exitErr(cerr.IO(e, "stat previous note"))
		}
		mode = info.Mode().Perm()
	}
	var parents []string
	for dir := filepath.Dir(target); dir != graph; dir = filepath.Dir(dir) {
		if _, e := os.Stat(dir); e == nil {
			break
		}
		parents = append(parents, dir)
	}
	if e = os.MkdirAll(filepath.Dir(target), 0o755); e != nil {
		exitErr(cerr.IO(e, "create note directory"))
	}
	if e = replaceNote(target, content, mode); e != nil {
		exitErr(cerr.IO(e, "write note"))
	}
	result, checkErr := checkHook(gitRoot, graph, target, hook)
	if checkErr != nil || result.ExitCode != 0 {
		// Do not overwrite a concurrent edit made while the hook was running.
		current, readErr := os.ReadFile(target)
		var rollbackErr error
		if readErr != nil || !bytes.Equal(current, content) {
			rollbackErr = fmt.Errorf("note changed during validation; left untouched: %s", target)
		} else if existed {
			rollbackErr = replaceNote(target, previous, mode)
		} else {
			rollbackErr = os.Remove(target)
			for _, dir := range parents {
				_ = os.Remove(dir) // Only remove newly created, still-empty directories.
			}
		}
		fmt.Fprint(os.Stderr, result.Stdout, result.Stderr)
		if rollbackErr != nil {
			exitErr(cerr.IO(rollbackErr, "pre-commit validation failed; could not restore note"))
		}
		if checkErr != nil {
			exitErr(cerr.IO(checkErr, "pre-commit validation could not run; write rolled back"))
		}
		failure := cerr.Validation("pre-commit rejected %s; write rolled back", name).ToEnvelope()
		failure["hook"] = result
		outputJSON(failure)
		os.Exit(cerr.ExitCodeValidation)
	}
	relative, _ := filepath.Rel(graph, target)
	outputJSON(map[string]any{"command": "write", "bundle": graph, "path": filepath.ToSlash(relative), "created": !existed, "hook": result})
}
