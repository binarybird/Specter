package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

const (
	maxResult  = 256 << 10 // of one tool result, as JSON
	maxChanges = 200       // files in one commit
	maxHistory = 50
	maxFound   = 200
	attempts   = 20
)

// FileChange writes or deletes a file. A file that exists needs the revision
// that its author last read, so that nobody overwrites what they have not seen.
type FileChange struct {
	Path     string `json:"path"`
	Text     string `json:"text,omitempty"`
	Revision string `json:"revision,omitempty"`
	Delete   bool   `json:"delete,omitempty"`
}

// FileText is a file, or some lines of it.
type FileText struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Author   string `json:"author"` // who changed it last
	Commit   string `json:"commit"`
	Line     int    `json:"line"`  // of the first line in Text
	Lines    int    `json:"lines"` // in the whole file
	More     bool   `json:"more,omitempty"`
	Text     string `json:"text"`
}

// errMoved means that a branch moved while a commit for it was being made.
var errMoved = errors.New("the branch moved")

// cleanChanges checks a commit's changes without looking at any files.
func cleanChanges(sp space, changes []FileChange) ([]FileChange, error) {
	if len(changes) == 0 || len(changes) > maxChanges {
		return nil, refuse("InvalidRequest", "one commit changes from 1 to %d files", maxChanges)
	}
	clean := make([]FileChange, len(changes))
	for i, ch := range changes {
		path, err := spec.CleanPath(ch.Path)
		if err != nil {
			return nil, refuse("InvalidPath", "%v", err)
		}
		if !policy.Path(sp.team, sp.member, sp.name, "write", path) {
			return nil, refuse("Denied", "you may not change %s in workspace %s", path, sp.name)
		}
		if int64(len(ch.Text)) > int64(sp.spec.Files.MaxFileSize) {
			return nil, refuse("FileTooLarge", "%s has %d bytes, and a file may have %d at most", path, len(ch.Text), sp.spec.Files.MaxFileSize)
		}
		ch.Path = path
		clean[i] = ch
	}
	return clean, nil
}

// CommitFiles changes files, all of them or none. The record of the call is
// stored together with the change.
func (c *Control) CommitFiles(ctx context.Context, ref AgentRef, conversation, workspace string, changes []FileChange, message string,
	record func(commit string, files []gitrepo.File) model.Message) error {
	var sp space
	enter := func(w *write, run Run, t talk) (err error) {
		if err := t.changing(); err != nil {
			return err
		}
		sp, err = c.enter(ctx, w, run, ref, workspace, policy.Files, "write")
		return err
	}
	var by gitrepo.Author
	err := c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		s, err := w.scrub(ctx, run.Project)
		if err != nil {
			return err
		}
		for _, ch := range changes {
			if name, found := s.Find(ch.Path); found {
				return SecretDetected("the path of a file", name)
			}
			if name, found := s.Find(ch.Text); found {
				return SecretDetected(ch.Path, name)
			}
		}
		message, _ = s.Text(message)
		by = gitrepo.Author{Name: w.actor.Name, Task: t.task.UID}
		return enter(w, run, t)
	})
	if err != nil {
		return err
	}
	if changes, err = cleanChanges(sp, changes); err != nil {
		return err
	}
	repo, err := c.repo(ctx, sp.uid)
	if err != nil {
		return err
	}
	leave, err := c.turns.enter(ctx, sp.uid, sp.branch)
	if err != nil {
		return err
	}
	defer leave()
	for range attempts {
		head, err := branchCommit(ctx, c.db, sp.uid, sp.branch)
		if err != nil {
			return err
		}
		if err := checkRevisions(ctx, repo, head, changes); err != nil {
			return err
		}
		next, files, err := c.prepareCommit(ctx, repo, sp, head, changes, by, message)
		if err != nil {
			return err
		}
		err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
			if err := enter(w, run, t); err != nil {
				return err
			}
			if err := w.moveBranch(ctx, sp, run.UID, head, next, by); err != nil {
				return err
			}
			if record == nil {
				return nil
			}
			return w.addTurns(ctx, ref, conversation, record(next, files))
		})
		if errors.Is(err, errMoved) {
			continue
		}
		if err == nil {
			c.publishBranch(ctx, repo, sp.uid, sp.branch)
		}
		return err
	}
	return busyBranch()
}

func busyBranch() error {
	e := refuse("Conflict", "others change these files too often at the moment. Try again")
	e.Retry = "after"
	return e
}

// publishBranch moves Git's branch after the change has happened. If it fails,
// reads are right all the same, and the next change or start makes up for it.
func (c *Control) publishBranch(ctx context.Context, repo *gitrepo.Repo, uid, branch string) {
	if err := c.followBranch(context.WithoutCancel(ctx), repo, uid, branch); err != nil {
		c.Log.Error("cannot move a branch in Git; will do so at the next change or start", "workspace", uid, "branch", branch, "error", err)
	}
}

// prepareCommit writes a commit that nothing refers to yet.
func (c *Control) prepareCommit(ctx context.Context, repo *gitrepo.Repo, sp space, head string, changes []FileChange, by gitrepo.Author, message string) (string, []gitrepo.File, error) {
	var adding int64
	all := make([]gitrepo.Change, len(changes))
	for i, ch := range changes {
		adding += int64(len(ch.Text))
		all[i] = gitrepo.Change{Path: ch.Path, Content: strings.NewReader(ch.Text), Delete: ch.Delete}
	}
	if err := checkRoom(ctx, repo, sp, adding); err != nil {
		return "", nil, err
	}
	next, err := repo.Commit(ctx, head, all, by, message)
	if err != nil {
		return "", nil, fileError(err)
	}
	var files []gitrepo.File
	for _, ch := range changes {
		if !ch.Delete {
			f, err := repo.Stat(ctx, next, ch.Path)
			if err != nil {
				return "", nil, err
			}
			files = append(files, f)
		}
	}
	return next, files, nil
}

func checkRoom(ctx context.Context, repo *gitrepo.Repo, sp space, adding int64) error {
	size, err := repo.Size(ctx)
	if err == nil && size+adding > int64(sp.spec.Files.MaxSize) {
		err = refuse("WorkspaceFull", "the files of workspace %s, with their history, may take %s, and this change would exceed that", sp.name, sp.spec.Files.MaxSize)
	}
	return err
}

// fileError turns an error about a path into one for the caller.
func fileError(err error) error {
	switch {
	case errors.Is(err, gitrepo.ErrInvalidPath):
		return refuse("InvalidPath", "%s", strings.TrimPrefix(err.Error(), gitrepo.ErrInvalidPath.Error()+": "))
	case errors.Is(err, gitrepo.ErrNotFound):
		return refuse("NotFound", "%v", err)
	case errors.Is(err, gitrepo.ErrPattern):
		return refuse("InvalidRequest", "%v", err)
	}
	return err
}

// checkRevisions refuses changes to files that their author has not seen.
func checkRevisions(ctx context.Context, repo *gitrepo.Repo, head string, changes []FileChange) error {
	var stale []FileText
	for _, ch := range changes {
		f, err := repo.Stat(ctx, head, ch.Path)
		switch missing := errors.Is(err, gitrepo.ErrNotFound); {
		case err != nil && !missing:
			return err
		case missing && ch.Revision == "": // new, or nothing to delete, which Commit refuses
		case missing:
			stale = append(stale, FileText{Path: ch.Path})
		case f.Revision != ch.Revision:
			stale = append(stale, FileText{Path: ch.Path, Revision: f.Revision})
		}
	}
	if stale == nil {
		return nil
	}
	type current struct {
		Path     string `json:"path"`
		Revision string `json:"revision,omitempty"`
		Author   string `json:"author,omitempty"`
		Text     string `json:"text,omitempty"`
		Note     string `json:"note,omitempty"`
	}
	var all []current
	room := maxResult - 4<<10
	for _, f := range stale {
		now := current{Path: f.Path, Revision: f.Revision}
		if f.Revision == "" {
			now.Note = "the file no longer exists"
		} else {
			t, err := readText(ctx, repo, head, f.Path, 1, 0, max(room, 1))
			switch {
			case Code(err) == "NotText":
				now.Note = "not text"
			case err != nil:
				return err
			case t.More:
				now.Note = "read the file to see all of its text"
			}
			now.Author, now.Text = t.Author, t.Text
		}
		b, err := toJSON(now)
		if err != nil {
			return err
		}
		if room -= len(b); room < 0 {
			now.Text, now.Note = "", "read the file to see its text"
		}
		all = append(all, now)
	}
	b, err := toJSON(all)
	if err != nil {
		return err
	}
	return refuse("MergeConflict", "nothing was changed, because these files are not as you last read them. "+
		"Work your change into the current text, and send it with the current revision:\n%s", b)
}

// toJSON writes JSON for models, who should see < and & as they are.
func toJSON(v any) (string, error) {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return strings.TrimSuffix(b.String(), "\n"), err
}

// moveBranch makes a commit part of a branch, if the branch is where it was.
func (w *write) moveBranch(ctx context.Context, sp space, run, from, to string, by gitrepo.Author) error {
	if err := w.lockWorkspace(ctx, sp.uid); err != nil {
		return err
	}
	now, err := branchCommit(ctx, w, sp.uid, sp.branch)
	if err != nil {
		return err
	}
	if now != from {
		return errMoved
	}
	if from == to {
		return nil
	}
	if _, err := w.Exec(ctx, `UPDATE branches SET commit = $3 WHERE workspace_uid = $1 AND name = $2`, sp.uid, sp.branch, to); err != nil {
		return err
	}
	_, err = w.Exec(ctx, `INSERT INTO commits (workspace_uid, hash, run_uid, run, author, task_uid, created_at) VALUES ($1, $2, $3, $4, $5, $6, now())`,
		sp.uid, to, sp.owner, null(run), by.Name, null(by.Task))
	return err
}

// view is a commit, and the part of it that somebody may see.
type view struct {
	space
	repo     *gitrepo.Repo
	commit   string
	prefixes []string // nil for everything
}

// look finds what an agent may see at a path, which may be empty, in a commit
// or in the newest one.
func (c *Control) look(ctx context.Context, ref AgentRef, conversation, workspace, path, commit string) (v view, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.Files, "read")
		if err != nil {
			return err
		}
		v.space = sp
		all, allowed := policy.Prefixes(sp.team, sp.member, sp.name, "read")
		if v.prefixes, err = visible(sp, path, all, allowed); err != nil {
			return err
		}
		v.commit, err = resolveCommit(ctx, w, sp, commit)
		return err
	})
	if err == nil {
		v.repo, err = c.repo(ctx, v.uid)
	}
	return v, err
}

// visible limits a path to what is allowed.
func visible(sp space, path string, all bool, allowed []string) ([]string, error) {
	if path == "" || path == "/" {
		if all {
			return nil, nil
		}
		return allowed, nil
	}
	path, err := spec.CleanPath(path)
	if err != nil {
		return nil, refuse("InvalidPath", "%v", err)
	}
	if all {
		return []string{path}, nil
	}
	var some []string
	for _, a := range allowed {
		switch {
		case policy.Under(path, a):
			return []string{path}, nil
		case policy.Under(a, path):
			some = append(some, a)
		}
	}
	if some == nil {
		return nil, refuse("Denied", "you may not read %s in workspace %s", path, sp.name)
	}
	return some, nil
}

var commitText = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// resolveCommit finds a commit in a space's history or in that of main. Any
// other might as well not exist.
func resolveCommit(ctx context.Context, q queryer, sp space, commit string) (string, error) {
	if commit == "" {
		return branchCommit(ctx, q, sp.uid, sp.branch)
	}
	if !commitText.MatchString(commit) {
		return "", refuse("NotFound", "there is no commit %q; give its hash", commit)
	}
	rows, err := q.Query(ctx, `SELECT hash FROM commits WHERE workspace_uid = $1 AND hash LIKE $2 || '%' AND (run_uid IS NULL OR run_uid = $3) LIMIT 2`, sp.uid, commit, sp.owner)
	if err != nil {
		return "", err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err == nil && len(found) != 1 {
		err = refuse("NotFound", "there is no commit %s", commit)
	}
	if err != nil {
		return "", err
	}
	return found[0], nil
}

// ReadFile returns a file's text, or some of its lines.
func (c *Control) ReadFile(ctx context.Context, ref AgentRef, conversation, workspace, path, commit string, line, lines int) (FileText, error) {
	clean, err := spec.CleanPath(path)
	if err != nil {
		return FileText{}, refuse("InvalidPath", "%v", err)
	}
	v, err := c.look(ctx, ref, conversation, workspace, clean, commit)
	if err != nil {
		return FileText{}, err
	}
	if len(v.prefixes) != 1 || v.prefixes[0] != clean { // a folder with something in it that the agent may read
		return FileText{}, refuse("Denied", "you may not read %s in workspace %s", clean, v.name)
	}
	return readText(ctx, v.repo, v.commit, clean, line, lines, maxResult-4<<10)
}

func readText(ctx context.Context, repo *gitrepo.Repo, commit, path string, line, lines, room int) (FileText, error) {
	f, err := repo.Stat(ctx, commit, path)
	if err != nil {
		return FileText{}, fileError(err)
	}
	t := FileText{Path: path, Revision: f.Revision, Commit: commit, Line: max(line, 1)}
	if h, err := repo.History(ctx, commit, []string{path}, 1); err != nil {
		return t, err
	} else if len(h) == 1 {
		t.Author = h[0].Author
	}
	r, err := repo.Read(ctx, commit, path)
	if err != nil {
		return t, fileError(err)
	}
	defer r.Close()
	t.Text, t.Lines, t.More, err = someLines(r, t.Line, lines, room)
	if errors.Is(err, errNotText) {
		return t, refuse("NotText", "%s is not text. It has %d bytes", path, f.Size)
	}
	return t, err
}

var errNotText = errors.New("not text")

// someLines reads lines from a text, starting with number from, as many as are
// wanted (0 for all) and fit into room bytes of JSON. It counts them all, and
// says whether there are more after those.
func someLines(r io.Reader, from, wanted, room int) (text string, total int, more bool, err error) {
	b := bufio.NewReaderSize(r, 64<<10)
	var out strings.Builder
	full := false
	var rest []byte // the start of a character that a read cut off
	for start := true; ; {
		part, err := b.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return "", 0, false, err
		}
		ends := err == nil
		eof := errors.Is(err, io.EOF)
		piece := append(rest, part...)
		rest = nil
		if !ends && !eof {
			for i := 1; i < utf8.UTFMax && i <= len(piece); i++ {
				if tail := piece[len(piece)-i:]; utf8.RuneStart(tail[0]) && !utf8.FullRune(tail) {
					rest = append(rest, tail...)
					piece = piece[:len(piece)-i]
					break
				}
			}
		}
		if !utf8.Valid(piece) || bytes.IndexByte(piece, 0) >= 0 {
			return "", 0, false, errNotText
		}
		if start && len(piece) > 0 {
			total++
		}
		if len(piece) > 0 && total >= from {
			switch {
			case wanted > 0 && total >= from+wanted:
				more = true
			case full:
				more = true
			default:
				room -= jsonSize(piece)
				if room < 0 {
					full, more = true, true
					if out.Len() == 0 { // one line is too long: give its beginning
						out.WriteString(fitting(string(piece), room+jsonSize(piece)))
					}
				} else {
					out.Write(piece)
				}
			}
		}
		if eof {
			return out.String(), total, more, nil
		}
		start = ends
	}
}

// jsonSize is how long a text is inside a JSON string.
func jsonSize(b []byte) int {
	n := len(b)
	for _, c := range b {
		switch {
		case c == '"' || c == '\\' || c == '\n' || c == '\t' || c == '\r':
			n++
		case c < 0x20:
			n += 5
		}
	}
	return n
}

// fitting cuts a text to a size in JSON.
func fitting(s string, room int) string {
	for i, r := range s {
		if room -= jsonSize([]byte(string(r))); room < 0 {
			return s[:i]
		}
	}
	return s
}

// fit keeps as many items as one tool result can hold.
func fit[T any](all []T) (some []T, more bool, err error) {
	room := maxResult - 4<<10
	for i, v := range all {
		s, err := toJSON(v)
		if err != nil {
			return nil, false, err
		}
		if room -= len(s) + 1; room < 0 {
			return all[:i], true, nil
		}
	}
	return all, false, nil
}

// ListFiles lists the files that an agent may read, or those under a path.
func (c *Control) ListFiles(ctx context.Context, ref AgentRef, conversation, workspace, path, commit string) ([]gitrepo.File, bool, error) {
	v, err := c.look(ctx, ref, conversation, workspace, path, commit)
	if err != nil {
		return nil, false, err
	}
	files, err := v.repo.List(ctx, v.commit, v.prefixes)
	if err != nil {
		return nil, false, err
	}
	return fit(files)
}

// SearchFiles finds lines with a text, or that match a regular expression.
func (c *Control) SearchFiles(ctx context.Context, ref AgentRef, conversation, workspace, text string, regex bool, path string) ([]gitrepo.Match, bool, error) {
	v, err := c.look(ctx, ref, conversation, workspace, path, "")
	if err != nil {
		return nil, false, err
	}
	found, more, err := v.repo.Search(ctx, v.commit, text, regex, v.prefixes, maxFound)
	if err != nil {
		return nil, false, fileError(err)
	}
	some, cut, err := fit(found)
	return some, more || cut, err
}

// FileHistory lists the newest commits that changed what an agent may read.
func (c *Control) FileHistory(ctx context.Context, ref AgentRef, conversation, workspace, path string) ([]gitrepo.Entry, error) {
	v, err := c.look(ctx, ref, conversation, workspace, path, "")
	if err != nil {
		return nil, err
	}
	all, err := v.repo.History(ctx, v.commit, v.prefixes, maxHistory)
	if err != nil {
		return nil, err
	}
	some, _, err := fit(all)
	return some, err
}

// FileDiff shows what changed between two commits, or since one.
func (c *Control) FileDiff(ctx context.Context, ref AgentRef, conversation, workspace, from, to, path string) (string, bool, error) {
	if from == "" {
		return "", false, refuse("InvalidRequest", "name the commit to compare from")
	}
	old, err := c.look(ctx, ref, conversation, workspace, path, from)
	if err != nil {
		return "", false, err
	}
	v, err := c.look(ctx, ref, conversation, workspace, path, to)
	if err != nil {
		return "", false, err
	}
	return v.repo.Diff(ctx, old.commit, v.commit, v.prefixes, maxResult/2)
}
