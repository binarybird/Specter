package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The sheet lists what both approaches produced, shuffled and without saying
// which is which, so that a person can judge it fairly.

type keyRow struct{ Mode, Case string }

type sheetKey struct {
	Rows map[string]keyRow
	Runs []Summary
}

func makeSheet(runs string, collection string, skip []string, out string) error {
	dirs, err := filepath.Glob(filepath.Join(runs, "*", "*", "summary.json"))
	if err != nil {
		return err
	}
	if len(dirs) == 0 {
		return fmt.Errorf("no finished runs under %s", runs)
	}
	if err := os.MkdirAll(filepath.Join(out, "images"), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(out, "sheet.csv")); err == nil {
		return errors.New("sheet.csv already exists there, and may hold someone's answers")
	}
	type item struct {
		key  keyRow
		data map[string]any
		dir  string
	}
	key := sheetKey{Rows: map[string]keyRow{}}
	items, cols := []item{}, map[string]bool{}
	for _, f := range dirs {
		var sum Summary
		if err := readJSON(f, &sum); err != nil {
			return err
		}
		key.Runs = append(key.Runs, sum)
		var recs map[string][]*Record
		if err := readJSON(filepath.Join(filepath.Dir(f), "records.json"), &recs); err != nil {
			return err
		}
	next:
		for _, r := range recs[collection] {
			for _, s := range skip {
				k, v, _ := strings.Cut(s, "=")
				if got, ok := r.Data[k]; ok && fmt.Sprint(got) == v {
					continue next
				}
			}
			for k := range r.Data {
				cols[k] = true
			}
			items = append(items, item{keyRow{sum.Mode, sum.Case}, r.Data, filepath.Dir(f)})
		}
	}
	rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	sort.SliceStable(items, func(i, j int) bool { return items[i].key.Case < items[j].key.Case })
	names := sortedKeys(cols)
	f, err := os.Create(filepath.Join(out, "sheet.csv"))
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write(append(append([]string{"item", "case"}, names...), "agree (y/n)", "known problem number"))
	for i, it := range items {
		id := fmt.Sprintf("%03d", i+1)
		key.Rows[id] = it.key
		row := []string{id, it.key.Case}
		for _, n := range names {
			v := ""
			if x, ok := it.data[n]; ok {
				v = fmt.Sprint(x)
			}
			// Artifact IDs would lead back to the run, so copy the image instead.
			if m, _ := filepath.Glob(filepath.Join(it.dir, "artifacts", v+".*")); v != "" && !strings.ContainsAny(v, `/\*?[`) && len(m) == 1 {
				img := filepath.Join("images", id+"-"+n+filepath.Ext(m[0]))
				b, err := os.ReadFile(m[0])
				if err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(out, img), b, 0o644); err != nil {
					return err
				}
				v = img
			}
			if v != "" && strings.ContainsRune("=+-@", rune(v[0])) {
				v = "'" + v // stop spreadsheets from running it as a formula
			}
			row = append(row, v)
		}
		w.Write(append(row, "", ""))
	}
	w.Flush()
	fmt.Printf("%d items are in %s. Do not open key.json until you have filled it in.\n", len(items), f.Name())
	return errors.Join(w.Error(), writeJSON(filepath.Join(out, "key.json"), key))
}

type tally struct {
	Runs, Failed, Items, Judged, Agreed int
	Known                               map[string]bool
	Tokens, Cached                      int64
	Seconds                             float64
}

func scoreSheet(dir string) (map[string]*tally, error) {
	var key sheetKey
	if err := readJSON(filepath.Join(dir, "key.json"), &key); err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "sheet.csv"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	res := map[string]*tally{}
	get := func(m string) *tally {
		if res[m] == nil {
			res[m] = &tally{Known: map[string]bool{}}
		}
		return res[m]
	}
	for _, s := range key.Runs {
		t := get(s.Mode)
		t.Runs++
		t.Tokens += s.Usage.Tokens()
		t.Cached += s.Usage.CacheRead
		t.Seconds += s.Seconds
		if s.Status != "Succeeded" {
			t.Failed++
		}
	}
	for _, row := range rows[1:] {
		k, ok := key.Rows[fmt.Sprintf("%03s", row[0])]
		if !ok {
			return nil, fmt.Errorf("item %q is not in the key", row[0])
		}
		t := get(k.Mode)
		t.Items++
		switch strings.ToLower(strings.TrimSpace(row[len(row)-2])) {
		case "y", "yes":
			t.Judged++
			t.Agreed++
		case "n", "no":
			t.Judged++
		}
		// A known problem counts once per case, however often it was reported.
		for _, n := range strings.FieldsFunc(row[len(row)-1], func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
			t.Known[k.Case+"#"+n] = true
		}
	}
	return res, nil
}

func printScore(res map[string]*tally) {
	fmt.Printf("%-8s %5s %7s %6s %7s %7s %6s %10s %10s %8s\n", "", "runs", "failed", "items", "judged", "agreed", "known", "tokens", "cached", "minutes")
	for _, m := range sortedKeys(res) {
		t := res[m]
		fmt.Printf("%-8s %5d %7d %6d %7d %7d %6d %10d %10d %8.1f\n", m, t.Runs, t.Failed, t.Items, t.Judged, t.Agreed, len(t.Known), t.Tokens, t.Cached, t.Seconds/60)
	}
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
