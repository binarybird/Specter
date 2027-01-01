package cli

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"specter/client"
	"specter/internal/spec"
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
func (c *cli) ofWorkspace(args []string, names string, least, most int) (rest []string, run string, p *client.Project, err error) {
	rest, err = c.parse(args, names, least, most, func(f *flag.FlagSet) { f.StringVar(&run, "run", "", "") })
	if err != nil {
		return nil, "", nil, err
	}
	if _, err = name(rest[0]); err != nil {
		return nil, "", nil, err
	}
	if run != "" {
		if run, err = name(run); err != nil {
			return nil, "", nil, err
		}
	}
	p, err = c.here()
	return rest, run, p, err
}

// at gives an argument that may be left out.
func at(rest []string, i int) string {
	if i < len(rest) {
		return rest[i]
	}
	return ""
}

// nothing explains an empty answer, because most work belongs to a run.
func (c *cli) nothing(run string) {
	if run == "" {
		fmt.Fprintln(c.err, "nothing yet. To see what a run has for itself, add --run RUN")
	} else {
		fmt.Fprintln(c.err, "nothing yet")
	}
}

func (c *cli) wsFiles(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace, and perhaps a path", 1, 2)
	if err != nil {
		return err
	}
	all, err := p.ListFiles(ctx, rest[0], client.View{Run: run, Path: at(rest, 1)})
	if err != nil {
		return err
	}
	if len(all) == 0 {
		c.nothing(run)
	}
	for _, f := range all {
		fmt.Fprintf(c.out, "%10d  %s  %s\n", f.Size, f.Revision, f.Path)
	}
	return nil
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
	rest, run, p, err := c.ofWorkspace(args, "a workspace and a path", 2, 2)
	if err != nil {
		return err
	}
	return p.ReadFile(ctx, rest[0], rest[1], client.View{Run: run}, c.rawOut())
}

func (c *cli) wsLog(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace, and perhaps a path", 1, 2)
	if err != nil {
		return err
	}
	all, err := p.GetHistory(ctx, rest[0], client.View{Run: run, Path: at(rest, 1)})
	if err != nil {
		return err
	}
	if len(all.Items) == 0 {
		c.nothing(run)
	}
	for _, e := range all.Items {
		first, _, _ := strings.Cut(e.Message, "\n")
		fmt.Fprintf(c.out, "%s  %s  %s  %s\n", short(e.Commit), ago(e.Time), e.Author, first)
	}
	if all.More {
		fmt.Fprintf(c.err, "Only the newest %d changes are shown\n", len(all.Items))
	}
	return nil
}

func short(commit string) string { return commit[:min(len(commit), 7)] }

func (c *cli) wsDiff(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace, and perhaps one or two commits", 1, 3)
	if err != nil {
		return err
	}
	d, err := p.GetDiff(ctx, rest[0], client.DiffOptions{Run: run, From: at(rest, 1), To: at(rest, 2)})
	if err != nil {
		return err
	}
	io.WriteString(c.out, d.Text)
	if d.More {
		fmt.Fprintln(c.err, "\nthe rest is not shown, because there is too much")
	}
	return nil
}

func (c *cli) wsRecords(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace and a collection", 2, 2)
	if err != nil {
		return err
	}
	for shown, more := 0, true; more; {
		page, err := p.ListRecords(ctx, rest[0], rest[1], client.RecordOptions{Run: run, Offset: shown})
		if err != nil {
			return err
		}
		for _, r := range page.Items {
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
		if shown += len(page.Items); shown == 0 {
			c.nothing(run)
		}
		more = page.More && len(page.Items) > 0
	}
	return nil
}

func (c *cli) wsArtifacts(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace", 1, 1)
	if err != nil {
		return err
	}
	all, err := p.ListArtifacts(ctx, rest[0], run)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		c.nothing(run)
		return nil
	}
	rows := [][]string{{"ID", "NAME", "TYPE", "SIZE", "AUTHOR"}}
	for _, a := range all {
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
	p, err := c.here()
	if err != nil {
		return err
	}
	if file == "" {
		return p.ReadArtifact(ctx, ws, rest[1], c.rawOut())
	}
	// The file gets its name once it is complete.
	f, err := os.CreateTemp(filepath.Dir(file), ".specter-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(p.ReadArtifact(ctx, ws, rest[1], f), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), file); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "saved", file)
	return nil
}

func (c *cli) wsWork(args []string) error {
	rest, run, p, err := c.ofWorkspace(args, "a workspace", 1, 1)
	if err != nil {
		return err
	}
	rows := [][]string{{"ITEM", "STATE", "HOLDER", "RESULT"}}
	after := ""
	for more := true; more; {
		page, err := p.ListWork(ctx, rest[0], client.WorkOptions{Run: run, After: after})
		if err != nil {
			return err
		}
		for _, i := range page.Items {
			rows = append(rows, []string{i.Name, i.State, i.Holder, i.Result})
			after = i.Name
		}
		more = page.More && len(page.Items) > 0
	}
	if len(rows) == 1 {
		c.nothing(run)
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
	p, err := c.here()
	if err != nil {
		return err
	}
	u, err := p.GetUsage(ctx, ws)
	if err != nil {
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
	p, err := c.here()
	if err != nil {
		return err
	}
	if err := fits(p, ws, root, files); err != nil {
		return err
	}
	content, w := io.Pipe()
	go func() { w.CloseWithError(pack(w, root, files)) }()
	defer content.Close()
	done, err := p.PushFiles(ctx, ws, content, client.PushOptions{Message: message, Delete: remove})
	if err != nil {
		return err
	}
	if done.From == done.To {
		fmt.Fprintf(c.out, "%s sent to %s: nothing changed\n", plural(int64(done.Files), "file"), ws)
		return nil
	}
	fmt.Fprintf(c.out, "%s sent to %s: %d added, %d changed, %d deleted (%s)\n", plural(int64(done.Files), "file"), ws, done.Added, done.Changed, done.Deleted, short(done.To))
	return nil
}

// fits looks for problems before anything is sent, because an answer can get
// lost if the server stops reading. The server checks all of this again.
func fits(p *client.Project, ws string, root *os.Root, files []string) error {
	o, err := p.GetObject(ctx, "Workspace", ws)
	if err != nil {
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
