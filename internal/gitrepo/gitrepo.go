// Package gitrepo keeps files in a bare Git repository, by running the git
// program. It knows nothing of runs or access: callers decide who may do what,
// and check paths before they use them.
package gitrepo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	ErrInvalidPath = errors.New("invalid path")
	ErrNotFound    = errors.New("there is no such file")
	ErrPattern     = errors.New("invalid pattern")
)

var commandTime = 30 * time.Second

const (
	searchTime  = 10 * time.Second
	collectTime = 30 * time.Minute

	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	taskLine  = "Specter-Task: "
)

type Repo struct{ dir string }

// Change is one file to write or delete.
type Change struct {
	Path    string
	Content io.Reader
	Delete  bool
}

type Author struct{ Name, Task string }

// File is a file in a commit. Its revision changes only with its content.
type File struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Size     int64  `json:"size"`

	hash string
}

// Is reports whether the file has the content that Git gives this name.
func (f File) Is(hash string) bool { return f.hash == hash }

type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type Entry struct {
	Commit  string    `json:"commit"`
	Author  string    `json:"author"`
	Task    string    `json:"task,omitempty"`
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// running limits how many git programs run at once.
var running = make(chan struct{}, 2*runtime.NumCPU()+2)

type command struct {
	stdin io.Reader
	env   []string
	limit time.Duration
}

// prepare builds a command that ignores the machine's and the user's settings.
func (r *Repo) prepare(ctx context.Context, o command, args ...string) (*exec.Cmd, context.CancelFunc) {
	if o.limit == 0 {
		o.limit = commandTime
	}
	ctx, cancel := context.WithTimeout(ctx, o.limit)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C.UTF-8", "GIT_DIR=" + r.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1",
		"GIT_ATTR_SOURCE=" + emptyTree, // or a .gitattributes file could hide changes
	}, o.env...)
	cmd.Dir, cmd.Stdin, cmd.WaitDelay = r.dir, o.stdin, 5*time.Second
	return cmd, cancel
}

func (r *Repo) run(ctx context.Context, o command, args ...string) (string, error) {
	select {
	case running <- struct{}{}:
		defer func() { <-running }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	cmd, cancel := r.prepare(ctx, o, args...)
	defer cancel()
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(problem.String()))
	}
	return out.String(), nil
}

// stream runs a command and hands its output over piece by piece, until fn has
// enough. Its output is never held as a whole.
func (r *Repo) stream(ctx context.Context, o command, fn func(*bufio.Reader) (enough bool, err error), args ...string) error {
	select {
	case running <- struct{}{}:
		defer func() { <-running }()
	case <-ctx.Done():
		return ctx.Err()
	}
	cmd, cancel := r.prepare(ctx, o, args...)
	defer cancel()
	var problem bytes.Buffer
	cmd.Stderr = &problem
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	enough, err := fn(bufio.NewReader(out))
	if enough || err != nil {
		cancel()
		cmd.Wait()
		return err
	}
	if err := cmd.Wait(); err != nil {
		return &failure{args[0], strings.TrimSpace(problem.String()), err}
	}
	return nil
}

type failure struct {
	command, output string
	err             error
}

func (f *failure) Error() string { return fmt.Sprintf("git %s: %v: %s", f.command, f.err, f.output) }
func (f *failure) Unwrap() error { return f.err }

func (f *failure) code() int {
	var e *exec.ExitError
	if errors.As(f.err, &e) {
		return e.ExitCode()
	}
	return -1
}

var versionText = regexp.MustCompile(`(\d+)\.(\d+)`)

// Check reports whether git is installed and new enough.
func Check(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "git", "--version").Output()
	if err != nil {
		return fmt.Errorf("Specter keeps shared files with the git program, version 2.32 or later, and cannot run it: %w", err)
	}
	m := versionText.FindStringSubmatch(string(out))
	if m == nil {
		return fmt.Errorf("cannot read the version of git from %q", out)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 2 || major == 2 && minor < 32 {
		return fmt.Errorf("Specter needs git 2.32 or later, and this is %s", m[0])
	}
	return nil
}

// Open creates a repository if there is none.
func Open(ctx context.Context, dir string) (*Repo, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	r := &Repo{dir}
	exists := func() bool {
		_, err := os.Stat(filepath.Join(dir, "HEAD"))
		return err == nil
	}
	if exists() {
		return r, nil
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	// It gets its name last, so that one with a name is complete.
	tmp, err := os.MkdirTemp(parent, "new-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	made := &Repo{tmp}
	if _, err := made.run(ctx, command{}, "init", "--quiet", "--bare", "--template=", "--initial-branch=main"); err != nil {
		return nil, err
	}
	for _, s := range [][2]string{{"gc.auto", "0"}, {"core.hooksPath", "/dev/null"}, {"core.logAllRefUpdates", "false"},
		{"core.fsync", "committed,loose-object,reference"}} {
		if _, err := made.run(ctx, command{}, "config", s[0], s[1]); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tmp, dir); err != nil && !exists() {
		return nil, err
	}
	return r, nil
}

// apply works out the files after some changes, and refuses names that Git or
// some file system could not keep apart.
func apply(before []File, changes []Change) error {
	after := map[string]bool{}
	for _, f := range before {
		after[f.Path] = true
	}
	seen := map[string]bool{}
	for _, c := range changes {
		if seen[c.Path] {
			return fmt.Errorf("%w: %s is changed twice", ErrInvalidPath, c.Path)
		}
		seen[c.Path] = true
		if c.Delete {
			if !after[c.Path] {
				return fmt.Errorf("%w: %s", ErrNotFound, c.Path)
			}
			delete(after, c.Path)
		}
	}
	for _, c := range changes {
		if !c.Delete {
			after[c.Path] = true
		}
	}
	type name struct {
		spelled string
		folder  bool
	}
	names := map[string]name{} // by the name in lower case
	for path := range after {
		for i := 0; i <= len(path); i++ {
			if i < len(path) && path[i] != '/' {
				continue
			}
			n := name{path[:i], i < len(path)}
			key := strings.ToLower(n.spelled)
			other, taken := names[key]
			switch {
			case !taken:
				names[key] = n
			case other.spelled != n.spelled:
				a, b := min(other.spelled, n.spelled), max(other.spelled, n.spelled)
				return fmt.Errorf("%w: %s and %s differ only by case", ErrInvalidPath, a, b)
			case other.folder != n.folder:
				return fmt.Errorf("%w: %s cannot be both a file and a folder", ErrInvalidPath, n.spelled)
			}
		}
	}
	return nil
}

// Commit makes a commit that follows parent, or starts a history if parent is
// "". It moves no branch, so nobody sees the commit yet. If nothing would
// change, it returns parent.
func (r *Repo) Commit(ctx context.Context, parent string, changes []Change, by Author, message string) (string, error) {
	before, err := r.List(ctx, parent, nil)
	if err != nil {
		return "", err
	}
	if err := apply(before, changes); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(r.dir, "tmp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	var entries, written strings.Builder // deletions come first, to make room
	var paths []string
	var size int64
	for i, c := range changes {
		if c.Delete {
			fmt.Fprintf(&entries, "0 %040d\t%s\x00", 0, c.Path)
			continue
		}
		name := filepath.Join(tmp, strconv.Itoa(i))
		n, err := write(name, c.Content)
		if err != nil {
			return "", err
		}
		size += n
		fmt.Fprintln(&written, name)
		paths = append(paths, c.Path)
	}
	limit := storeTime(size, len(changes))
	index := command{env: []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}, limit: limit}
	if paths != nil {
		out, err := r.run(ctx, command{stdin: strings.NewReader(written.String()), limit: limit}, "hash-object", "-w", "--no-filters", "--stdin-paths")
		if err != nil {
			return "", err
		}
		hashes := strings.Fields(out)
		if len(hashes) != len(paths) {
			return "", fmt.Errorf("git stored %d files of %d", len(hashes), len(paths))
		}
		for i, path := range paths {
			fmt.Fprintf(&entries, "100644 %s\t%s\x00", hashes[i], path)
		}
	}
	if parent != "" {
		if _, err := r.run(ctx, index, "read-tree", parent); err != nil {
			return "", err
		}
	}
	index.stdin = strings.NewReader(entries.String())
	if _, err := r.run(ctx, index, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	index.stdin = nil
	out, err := r.run(ctx, index, "write-tree")
	if err != nil {
		return "", err
	}
	tree, oldTree := strings.TrimSpace(out), emptyTree
	args := []string{"commit-tree", tree}
	if parent != "" {
		if out, err = r.run(ctx, command{}, "rev-parse", "--verify", parent+"^{tree}"); err != nil {
			return "", err
		}
		oldTree = strings.TrimSpace(out)
		args = append(args, "-p", parent)
	}
	if tree == oldTree {
		return parent, nil
	}
	message = strings.TrimSpace(strings.ReplaceAll(message, "\x00", ""))
	if by.Task != "" {
		message += "\n\n" + taskLine + by.Task
	}
	const email = "agents@specter.invalid"
	out, err = r.run(ctx, command{stdin: strings.NewReader(message + "\n"), env: []string{"GIT_AUTHOR_NAME=" + by.Name, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + by.Name, "GIT_COMMITTER_EMAIL=" + email}}, args...)
	return strings.TrimSpace(out), err
}

// storeTime allows for a slow disk. Git waits until each file is safely on it.
func storeTime(size int64, files int) time.Duration {
	return commandTime + time.Duration(size>>20)*200*time.Millisecond + time.Duration(files)*50*time.Millisecond
}

func write(name string, content io.Reader) (int64, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, content)
	return n, errors.Join(err, f.Close())
}

// List gives the files of a commit by path, or those under some paths. An
// empty commit has none, here and below.
func (r *Repo) List(ctx context.Context, commit string, prefixes []string) ([]File, error) {
	if commit == "" {
		return nil, nil
	}
	out, err := r.run(ctx, command{}, "ls-tree", "-r", "-z", "--long", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	var all []File
	for line := range strings.SplitSeq(out, "\x00") {
		if f, ok := parseFile(line); ok && under(f.Path, prefixes) {
			all = append(all, f)
		}
	}
	return all, nil
}

func parseFile(line string) (File, bool) {
	info, path, _ := strings.Cut(line, "\t")
	parts := strings.Fields(info) // mode, type, hash, size
	if len(parts) != 4 || parts[1] != "blob" {
		return File{}, false
	}
	size, _ := strconv.ParseInt(parts[3], 10, 64)
	return File{Path: path, Revision: parts[2][:12], Size: size, hash: parts[2]}, true
}

func under(path string, prefixes []string) bool {
	return prefixes == nil || slices.ContainsFunc(prefixes, func(p string) bool { return path == p || strings.HasPrefix(path, p+"/") })
}

func (r *Repo) Stat(ctx context.Context, commit, path string) (File, error) {
	if commit != "" {
		out, err := r.run(ctx, command{}, "ls-tree", "-z", "--long", "--full-tree", commit, "--", path)
		if err != nil {
			return File{}, err
		}
		for line := range strings.SplitSeq(out, "\x00") {
			if f, ok := parseFile(line); ok && f.Path == path {
				return f, nil
			}
		}
	}
	return File{}, fmt.Errorf("%w: %s", ErrNotFound, path)
}

type reader struct {
	io.Reader
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (r *reader) Close() error {
	r.cancel()
	r.cmd.Wait() // which says only that it was stopped, if anything
	return nil
}

func (r *Repo) Read(ctx context.Context, commit, path string) (io.ReadCloser, error) {
	f, err := r.Stat(ctx, commit, path)
	if err != nil {
		return nil, err
	}
	cmd, cancel := r.prepare(ctx, command{limit: 10 * time.Minute}, "cat-file", "blob", f.hash)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &reader{&exact{out, f.Size}, cmd, cancel}, nil
}

// exact fails if the content ends early, for example because git was stopped.
type exact struct {
	r    io.Reader
	left int64
}

func (e *exact) Read(b []byte) (int, error) {
	n, err := e.r.Read(b)
	e.left -= int64(n)
	if errors.Is(err, io.EOF) && e.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

const maxMatch = 500 // bytes of a line that a search returns

// Search finds lines that contain a text or match a regular expression, and
// reports whether there are more than max.
func (r *Repo) Search(ctx context.Context, commit, pattern string, regex bool, prefixes []string, max int) (found []Match, more bool, err error) {
	if strings.ContainsAny(pattern, "\n\x00") {
		return nil, false, fmt.Errorf("%w: it must be a single line", ErrPattern)
	}
	if commit == "" {
		return nil, false, nil
	}
	kind := "--fixed-strings"
	if regex {
		kind = "--extended-regexp"
	}
	args := append([]string{"grep", "-I", "-n", "-z", "--full-name", "--no-color", kind, "-e", pattern, commit, "--"}, prefixes...)
	err = r.stream(ctx, command{limit: searchTime}, func(out *bufio.Reader) (bool, error) {
		for {
			path, err := out.ReadString(0)
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			line, err := out.ReadString(0)
			if errors.Is(err, io.EOF) { // git was stopped, as its exit will say
				return false, nil
			}
			if err != nil {
				return false, err
			}
			text, err := firstOf(out, maxMatch)
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			if len(found) == max {
				more = true
				return true, nil
			}
			n, _ := strconv.Atoi(strings.TrimSuffix(line, "\x00"))
			found = append(found, Match{strings.TrimPrefix(strings.TrimSuffix(path, "\x00"), commit+":"), n, text})
		}
	}, args...)
	var f *failure
	switch {
	case errors.As(err, &f) && f.code() == 1 && f.output == "": // nothing found
		return nil, false, nil
	case errors.As(err, &f) && f.code() > 1 && regex:
		return nil, false, fmt.Errorf("%w: %s", ErrPattern, strings.TrimPrefix(f.output, "fatal: "))
	case errors.As(err, &f) && f.code() < 0 && ctx.Err() == nil:
		return nil, false, fmt.Errorf("%w: the search took longer than %s", ErrPattern, searchTime)
	}
	return found, more, err
}

// firstOf reads a line and returns its beginning.
func firstOf(r *bufio.Reader, max int) (string, error) {
	var text []byte
	for {
		part, err := r.ReadSlice('\n')
		if room := max + 1 - len(text); room > 0 {
			text = append(text, part[:min(len(part), room)]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		s := strings.TrimSuffix(string(text), "\n")
		if len(s) > max {
			s = s[:max]
		}
		return strings.ToValidUTF8(s, ""), err
	}
}

// History lists the commits that led to one, newest first, or those of them
// that changed something under some paths.
func (r *Repo) History(ctx context.Context, commit string, prefixes []string, max int) ([]Entry, error) {
	if commit == "" {
		return nil, nil
	}
	args := append([]string{"log", "-z", "--format=%H%x00%an%x00%at%x00%B", "-n", strconv.Itoa(max), commit, "--"}, prefixes...)
	out, err := r.run(ctx, command{}, args...)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var all []Entry
	for ; len(parts) >= 4; parts = parts[4:] {
		seconds, _ := strconv.ParseInt(parts[2], 10, 64)
		e := Entry{Commit: parts[0], Author: parts[1], Time: time.Unix(seconds, 0).UTC(), Message: strings.TrimSpace(parts[3])}
		if i := strings.LastIndex(e.Message, "\n"+taskLine); i >= 0 && !strings.Contains(e.Message[i+1:], "\n") {
			e.Task = e.Message[i+1+len(taskLine):]
			e.Message = strings.TrimSpace(e.Message[:i])
		}
		all = append(all, e)
	}
	return all, nil
}

// Fork finds the last commit that two histories share, or "" if there is none.
func (r *Repo) Fork(ctx context.Context, a, b string) (string, error) {
	if a == "" || b == "" {
		return "", nil
	}
	out, err := r.run(ctx, command{}, "merge-base", a, b)
	var f *failure
	if errors.As(err, &f) && f.code() == 1 && f.output == "" {
		return "", nil
	}
	return strings.TrimSpace(out), err
}

// Diff shows what changed from one commit to another, up to a size, and
// reports whether there is more. An empty from means the very beginning.
func (r *Repo) Diff(ctx context.Context, from, to string, prefixes []string, maxBytes int) (text string, more bool, err error) {
	if from == "" {
		from = emptyTree
	}
	if to == "" {
		to = emptyTree
	}
	args := append([]string{"-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", from, to, "--"}, prefixes...)
	err = r.stream(ctx, command{}, func(out *bufio.Reader) (bool, error) {
		b, err := io.ReadAll(io.LimitReader(out, int64(maxBytes)+1))
		if len(b) > maxBytes {
			b, more = b[:maxBytes], true
		}
		text = strings.ToValidUTF8(string(b), "\uFFFD")
		return more, err
	}, args...)
	return text, more, err
}

// SetBranch moves a branch to a commit, or deletes it if the commit is "".
func (r *Repo) SetBranch(ctx context.Context, name, commit string) error {
	args := []string{"update-ref", "refs/heads/" + name, commit}
	if commit == "" {
		args = []string{"update-ref", "-d", "refs/heads/" + name}
	}
	_, err := r.run(ctx, command{}, args...)
	return err
}

// Branches gives the commit of each branch.
func (r *Repo) Branches(ctx context.Context) (map[string]string, error) {
	out, err := r.run(ctx, command{}, "for-each-ref", "--format=%(objectname) %(refname:lstrip=2)", "refs/heads")
	if err != nil {
		return nil, err
	}
	all := map[string]string{}
	for line := range strings.Lines(out) {
		commit, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		all[name] = commit
	}
	return all, nil
}

// Size is what the repository takes on disk.
func (r *Repo) Size(ctx context.Context) (total int64, err error) {
	err = filepath.WalkDir(r.dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			var i fs.FileInfo
			if i, err = d.Info(); err == nil {
				total += i.Size()
			}
		}
		if errors.Is(err, fs.ErrNotExist) { // a temporary file that has gone
			return nil
		}
		return errors.Join(err, ctx.Err())
	})
	return total, err
}

// Recover removes what a stopped program left: files of unfinished commits, and
// locks that would keep branches from moving. Nothing may be using the repository.
func Recover(dir string) error {
	left, err := filepath.Glob(filepath.Join(dir, "tmp-*"))
	if err != nil {
		return err
	}
	left = append(left, filepath.Join(dir, "packed-refs.lock"))
	err = filepath.WalkDir(filepath.Join(dir, "refs"), func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(name, ".lock") {
			left = append(left, name)
		}
		return err
	})
	problems := []error{err}
	for _, name := range left {
		problems = append(problems, os.RemoveAll(name))
	}
	return errors.Join(problems...)
}

const (
	unusedTime = 7 * 24 * time.Hour // that git keeps what no branch has, as in Collect
	looseFiles = 500
	looseSize  = 64 << 20
)

// Untidy reports whether Collect would save noticeable room or time.
func (r *Repo) Untidy() (bool, error) {
	if left, err := r.unfinished(); err != nil || len(left) != 0 {
		return len(left) != 0, err
	}
	objects := filepath.Join(r.dir, "objects")
	loose, err := filepath.Glob(filepath.Join(objects, "??", "*"))
	if err != nil || len(loose) > looseFiles {
		return true, err
	}
	var size int64
	for _, name := range loose {
		if i, err := os.Stat(name); err == nil {
			size += i.Size()
		}
	}
	// Git moves what no branch has to a pack with this ending. Once that is old
	// enough, all of it can go.
	unused, err := filepath.Glob(filepath.Join(objects, "pack", "*.mtimes"))
	if err != nil {
		return false, err
	}
	return size > looseSize || slices.ContainsFunc(unused, func(name string) bool { return olderThan(name, unusedTime) }), nil
}

func olderThan(name string, age time.Duration) bool {
	i, err := os.Stat(name)
	return err == nil && time.Since(i.ModTime()) > age
}

// unfinished finds folders of commits that must have been interrupted.
func (r *Repo) unfinished() ([]string, error) {
	all, err := filepath.Glob(filepath.Join(r.dir, "tmp-*"))
	return slices.DeleteFunc(all, func(dir string) bool { return !olderThan(dir, 24*time.Hour) }), err
}

// Collect packs the repository, and drops what no branch has used for a week,
// with what interrupted commits left.
func (r *Repo) Collect(ctx context.Context) error {
	left, err := r.unfinished()
	if err != nil {
		return err
	}
	for _, dir := range left {
		os.RemoveAll(dir)
	}
	_, err = r.run(ctx, command{limit: collectTime}, "gc", "--quiet", "--prune=7.days.ago")
	return err
}
