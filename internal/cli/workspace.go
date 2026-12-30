package cli

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"specter.dev/specter/internal/client"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/spec"
)

func (c *cli) workspace(args []string) error {
	verbs := map[string]func([]string) error{"ls": c.wsFiles, "cat": c.wsCat, "log": c.wsLog, "diff": c.wsDiff, "push": c.wsPush,
		"records": c.wsRecords, "artifacts": c.wsArtifacts, "artifact": c.wsArtifact, "work": c.wsWork, "show": c.wsShow}
	if len(args) == 0 || verbs[args[0]] == nil {
		return usageError("say what to do: show, ls, cat, log, diff, push, records, artifacts, artifact or work")
	}
	return verbs[args[0]](args[1:])
}

// ofWorkspace reads the arguments of a command: a workspace, others, and --run.
// It returns the others, and the address and query to use.
func (c *cli) ofWorkspace(args []string, names string, least, most int) (rest []string, base string, q url.Values, err error) {
	var run string
	rest, err = c.parse(args, names, least, most, func(f *flag.FlagSet) { f.StringVar(&run, "run", "", "") })
	if err != nil {
		return nil, "", nil, err
	}
	ws, err := name(rest[0])
	if err != nil {
		return nil, "", nil, err
	}
	q = url.Values{}
	if run != "" {
		if run, err = name(run); err != nil {
			return nil, "", nil, err
		}
		q.Set("run", run)
	}
	return rest[1:], "workspaces/" + ws, q, nil
}

func set(q url.Values, key string, rest []string, i int) {
	if i < len(rest) {
		q.Set(key, rest[i])
	}
}

// nothing explains an empty answer, because most work belongs to a run.
func (c *cli) nothing(q url.Values) {
	if q.Get("run") == "" {
		fmt.Fprintln(c.err, "nothing yet. To see what a run has for itself, add --run RUN")
	} else {
		fmt.Fprintln(c.err, "nothing yet")
	}
}

func (c *cli) wsFiles(args []string) error {
	rest, base, q, err := c.ofWorkspace(args, "a workspace, and perhaps a path", 1, 2)
	if err != nil {
		return err
	}
	set(q, "path", rest, 0)
	var all items[gitrepo.File]
	if err := c.call("GET", base+"/files?"+q.Encode(), nil, &all); err != nil {
		return err
	}
	if len(all.Items) == 0 {
		c.nothing(q)
	}
	for _, f := range all.Items {
		fmt.Fprintf(c.out, "%10d  %s  %s\n", f.Size, f.Revision, f.Path)
	}
	return nil
}

// fetch writes bytes as they are, unless they go to a terminal.
func (c *cli) fetch(path string, into io.Writer) error {
	if err := c.connect(); err != nil {
		return err
	}
	return c.client.Fetch(context.Background(), c.address(path), into)
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	i, err := f.Stat()
	return err == nil && i.Mode()&fs.ModeCharDevice != 0
}

func (c *cli) rawOut() io.Writer {
	if isTerminal(c.raw) {
		return &terminal{w: c.raw}
	}
	return c.raw
}

// terminal removes characters that could control the terminal from a stream.
type terminal struct {
	w    io.Writer
	rest []byte // the start of a character that a write cut off
}

func (t *terminal) Write(p []byte) (int, error) {
	b := append(t.rest, p...)
	t.rest = nil
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if tail := b[len(b)-i:]; utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				t.rest, b = slices.Clone(tail), b[:len(b)-i]
			}
			break
		}
	}
	if _, err := io.WriteString(t.w, clean(string(b))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *cli) wsCat(args []string) error {
	rest, base, q, err := c.ofWorkspace(args, "a workspace and a path", 2, 2)
	if err != nil {
		return err
	}
	set(q, "path", rest, 0)
	return c.fetch(base+"/file?"+q.Encode(), c.rawOut())
}

func (c *cli) wsLog(args []string) error {
	rest, base, q, err := c.ofWorkspace(args, "a workspace, and perhaps a path", 1, 2)
	if err != nil {
		return err
	}
	set(q, "path", rest, 0)
	var all items[gitrepo.Entry]
	if err := c.call("GET", base+"/history?"+q.Encode(), nil, &all); err != nil {
		return err
	}
	if len(all.Items) == 0 {
		c.nothing(q)
	}
	for _, e := range all.Items {
		first, _, _ := strings.Cut(e.Message, "\n")
		fmt.Fprintf(c.out, "%s  %s  %s  %s\n", short(e.Commit), ago(e.Time), e.Author, first)
	}
	return nil
}

func short(commit string) string { return commit[:min(len(commit), 7)] }

func (c *cli) wsDiff(args []string) error {
	rest, base, q, err := c.ofWorkspace(args, "a workspace, and perhaps one or two commits", 1, 3)
	if err != nil {
		return err
	}
	set(q, "from", rest, 0)
	set(q, "to", rest, 1)
	var d struct {
		Text string
		More bool
	}
	if err := c.call("GET", base+"/diff?"+q.Encode(), nil, &d); err != nil {
		return err
	}
	io.WriteString(c.out, d.Text)
	if d.More {
		fmt.Fprintln(c.err, "\nthe rest is not shown, because there is too much")
	}
	return nil
}

type page[T any] struct {
	Items []T  `json:"items"`
	More  bool `json:"more"`
}

func (c *cli) wsRecords(args []string) error {
	rest, base, q, err := c.ofWorkspace(args, "a workspace and a collection", 2, 2)
	if err != nil {
		return err
	}
	set(q, "collection", rest, 0)
	for shown, more := 0, true; more; {
		q.Set("offset", strconv.Itoa(shown))
		var p page[control.StoredRecord]
		if err := c.call("GET", base+"/records?"+q.Encode(), nil, &p); err != nil {
			return err
		}
		for _, r := range p.Items {
			changed := ""
			if r.Editor != r.Author {
				changed = ", changed by " + r.Editor
			}
			var fields any
			d := json.NewDecoder(strings.NewReader(string(r.Data)))
			d.UseNumber()
			if err := d.Decode(&fields); err != nil {
				return err
			}
			b, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.out, "%s  revision %d  by %s%s\n  %s\n", r.ID, r.Revision, r.Author, changed, b)
		}
		if shown += len(p.Items); shown == 0 {
			c.nothing(q)
		}
		more = p.More && len(p.Items) > 0
	}
	return nil
}

func (c *cli) wsArtifacts(args []string) error {
	_, base, q, err := c.ofWorkspace(args, "a workspace", 1, 1)
	if err != nil {
		return err
	}
	var all items[control.Artifact]
	if err := c.call("GET", base+"/artifacts?"+q.Encode(), nil, &all); err != nil {
		return err
	}
	if len(all.Items) == 0 {
		c.nothing(q)
		return nil
	}
	rows := [][]string{{"ID", "NAME", "TYPE", "SIZE", "AUTHOR"}}
	for _, a := range all.Items {
		rows = append(rows, []string{a.ID, a.Name, a.Type, fmt.Sprint(a.Size), a.Author})
	}
	c.table(rows)
	return nil
}

func (c *cli) wsArtifact(args []string) error {
	var file string
	rest, err := c.parse(args, "a workspace and an artifact's ID", 2, 2, func(f *flag.FlagSet) { f.StringVar(&file, "o", "", "") })
	if err != nil {
		return err
	}
	ws, err := name(rest[0])
	if err != nil {
		return err
	}
	path := "workspaces/" + ws + "/artifacts/" + url.PathEscape(rest[1])
	if file == "" {
		return c.fetch(path, c.rawOut())
	}
	// The file gets its name once it is complete.
	f, err := os.CreateTemp(filepath.Dir(file), ".specter-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(c.fetch(path, f), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), file); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "saved", file)
	return nil
}

func (c *cli) wsWork(args []string) error {
	_, base, q, err := c.ofWorkspace(args, "a workspace", 1, 1)
	if err != nil {
		return err
	}
	rows := [][]string{{"ITEM", "STATE", "HOLDER", "RESULT"}}
	for more := true; more; {
		var p page[control.WorkItem]
		if err := c.call("GET", base+"/work?"+q.Encode(), nil, &p); err != nil {
			return err
		}
		for _, i := range p.Items {
			rows = append(rows, []string{i.Name, i.State, i.Holder, i.Result})
			q.Set("after", i.Name)
		}
		more = p.More && len(p.Items) > 0
	}
	if len(rows) == 1 {
		c.nothing(q)
		return nil
	}
	c.table(rows)
	return nil
}

func (c *cli) wsShow(args []string) error {
	rest, err := c.parse(args, "a workspace", 1, 1, nil)
	if err != nil {
		return err
	}
	ws, err := name(rest[0])
	if err != nil {
		return err
	}
	var u control.Usage
	if err := c.call("GET", "workspaces/"+ws+"/usage", nil, &u); err != nil {
		return err
	}
	c.table([][]string{{"PART", "SIZE", "HOLDS"},
		{"files", size(u.Files) + " of " + u.MaxFiles.String(), plural(u.Commits, "commit") + " on " + pluralOf(u.Branches, "branch", "branches")},
		{"records", size(u.RecordBytes), plural(u.Records, "record")},
		{"artifacts", size(u.ArtifactBytes) + " of " + u.MaxFiles.String(), plural(u.Artifacts, "artifact")},
		{"work log", "", fmt.Sprintf("%s: %d claimed, %d done", plural(u.Claimed+u.Done, "item"), u.Claimed, u.Done)}})
	return nil
}

func size(n int64) string {
	for _, u := range []struct {
		name  string
		bytes int64
	}{{"Gi", 1 << 30}, {"Mi", 1 << 20}, {"Ki", 1 << 10}} {
		if n >= u.bytes {
			return fmt.Sprintf("%.1f%s", float64(n)/float64(u.bytes), u.name)
		}
	}
	return fmt.Sprint(n)
}

func plural(n int64, one string) string { return pluralOf(n, one, one+"s") }

func pluralOf(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprint(n, " ", many)
}

func (c *cli) wsPush(args []string) error {
	var message string
	var remove bool
	rest, err := c.parse(args, "a workspace and a folder", 2, 2, func(f *flag.FlagSet) {
		f.StringVar(&message, "message", "", "")
		f.BoolVar(&remove, "delete", false, "")
	})
	if err != nil {
		return err
	}
	ws, err := name(rest[0])
	if err != nil {
		return err
	}
	if i, err := os.Stat(rest[1]); err != nil {
		return err
	} else if !i.IsDir() {
		return fmt.Errorf("%s is not a folder", rest[1])
	}
	if err := mayPush(rest[1]); err != nil {
		return err
	}
	root, err := os.OpenRoot(rest[1]) // links in it cannot lead out of it
	if err != nil {
		return err
	}
	defer root.Close()
	files, skipped, err := pushable(root.FS())
	if err != nil {
		return err
	}
	for _, s := range skipped {
		fmt.Fprintln(c.err, "skipped", s)
	}
	if len(files) == 0 {
		return fmt.Errorf("there are no files to push in %s", rest[1])
	}
	if err := c.fits(ws, root, files); err != nil {
		return err
	}
	content, w := io.Pipe()
	go func() { w.CloseWithError(pack(w, root, files)) }()
	defer content.Close()
	q := url.Values{}
	if message != "" {
		q.Set("message", message)
	}
	if remove {
		q.Set("delete", "true")
	}
	if err := c.connect(); err != nil {
		return err
	}
	var p control.Pushed
	if err := c.client.Send(context.Background(), c.address("workspaces/"+ws+"/files?"+q.Encode()), content, &p); err != nil {
		return err
	}
	if p.From == p.To {
		fmt.Fprintf(c.out, "%s sent to %s: nothing changed\n", plural(int64(p.Files), "file"), ws)
		return nil
	}
	fmt.Fprintf(c.out, "%s sent to %s: %d added, %d changed, %d deleted (%s)\n", plural(int64(p.Files), "file"), ws, p.Added, p.Changed, p.Deleted, short(p.To))
	return nil
}

// fits looks for problems before anything is sent, because an answer can get
// lost if the server stops reading. The server checks all of this again.
func (c *cli) fits(ws string, root *os.Root, files []string) error {
	var o object
	if err := c.call("GET", "workspaces/"+ws, nil, &o); err != nil {
		return err
	}
	var s spec.Workspace
	if err := json.Unmarshal(o.Spec, &s); err != nil {
		return err
	}
	var total int64
	for _, name := range files {
		if _, err := spec.CleanPath(name); err != nil {
			return err
		}
		i, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if i.Size() > int64(s.Files.MaxFileSize) {
			return fmt.Errorf("%s has %s, and a file in %s may have %s at most", name, size(i.Size()), ws, s.Files.MaxFileSize)
		}
		if total += i.Size(); total > int64(s.Files.MaxSize) {
			return fmt.Errorf("the files take more than the limit of %s, which is %s", ws, s.Files.MaxSize)
		}
	}
	return nil
}

// private reports whether a folder is Git's or Specter's. The file is in every
// data folder, whatever its name.
func private(name string, hasFile func(string) bool) bool {
	name = strings.ToLower(name)
	return name == ".git" || name == client.Folder || hasFile("database-id")
}

// mayPush refuses a folder that is private or lies in one.
func mayPush(dir string) error {
	dir, err := filepath.Abs(dir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return err
	}
	for at := dir; ; at = filepath.Dir(at) {
		if private(filepath.Base(at), func(name string) bool { _, err := os.Lstat(filepath.Join(at, name)); return err == nil }) {
			return fmt.Errorf("%s belongs to Git or Specter, and may hold a token, so it is never pushed", at)
		}
		if at == filepath.Dir(at) {
			return nil
		}
	}
}

// pushable lists the regular files in a folder. Specter's own folder holds a
// token, and Git's holds history, so they never go.
func pushable(dir fs.FS) (files, skipped []string, err error) {
	err = fs.WalkDir(dir, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		inside := func(name string) bool {
			if !d.IsDir() {
				return false
			}
			_, err := fs.Stat(dir, path+"/"+name)
			return err == nil
		}
		switch {
		case path == ".":
		case private(d.Name(), inside):
			skipped = append(skipped, path)
			if d.IsDir() {
				return fs.SkipDir
			}
		case d.IsDir():
		case !d.Type().IsRegular():
			skipped = append(skipped, path)
		default:
			files = append(files, path)
		}
		return nil
	})
	return files, skipped, err
}

func pack(w io.Writer, root *os.Root, files []string) error {
	t := tar.NewWriter(w)
	for _, name := range files {
		if err := packFile(t, root, name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return t.Close()
}

func packFile(t *tar.Writer, root *os.Root, name string) error {
	if i, err := root.Lstat(name); err != nil || !i.Mode().IsRegular() {
		return errors.Join(err, errors.New("it is no longer a regular file"))
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return err
	}
	if err := t.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: i.Size(), Mode: 0o644}); err != nil {
		return err
	}
	if _, err := io.CopyN(t, f, i.Size()); err != nil {
		return fmt.Errorf("it changed while it was sent: %w", err)
	}
	return nil
}
