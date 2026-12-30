package cli

import (
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"golang.org/x/term"
	"specter.dev/specter/internal/client"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

func (c *cli) secret(args []string) error {
	verbs := map[string]func([]string) error{"set": c.secretSet, "show": c.secretShow, "check": c.secretCheck}
	if len(args) == 0 || verbs[args[0]] == nil {
		return usageError("say what to do: set, show or check")
	}
	return verbs[args[0]](args[1:])
}

func (c *cli) secretSet(args []string) error {
	var short bool
	rest, err := c.parse(args, "a secret and a key; the value is read from standard input", 2, 2, func(f *flag.FlagSet) { f.BoolVar(&short, "allow-short", false, "") })
	if err != nil {
		return err
	}
	n, err := name(rest[0])
	if err != nil {
		return err
	}
	if !secret.ValidName(rest[1]) {
		return usageError("a key is named with letters, digits and underscores, not starting with a digit")
	}
	if err := c.connect(); err != nil {
		return err // before anyone types a value for nothing
	}
	value, err := c.readValue()
	if err != nil {
		return err
	}
	path := "secrets/" + n + "/values/" + url.PathEscape(rest[1])
	if short {
		path += "?allowShort=true"
	}
	if err := c.call("PUT", path, client.Bytes(value), nil); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s.%s is set\n", n, rest[1])
	return nil
}

// readValue reads a value and drops one final line break. A terminal does not
// show what is typed.
func (c *cli) readValue() ([]byte, error) {
	if f, ok := c.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(c.err, "Value (not shown): ")
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(c.err)
		return b, err
	}
	b, err := io.ReadAll(io.LimitReader(c.in, secret.MaxSize+3)) // the server refuses what is too long
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")), nil
}

func (c *cli) secretShow(args []string) error {
	rest, err := c.parse(args, "a secret", 1, 1, nil)
	if err != nil {
		return err
	}
	n, err := name(rest[0])
	if err != nil {
		return err
	}
	var o struct {
		Spec   spec.Secret
		Status control.SecretStatus
	}
	if err := c.call("GET", "secrets/"+n, nil, &o); err != nil {
		return err
	}
	rows := [][]string{{"KEY", "KIND", "CONTENT"}}
	for _, k := range o.Spec.Keys {
		state := "not set"
		if o.Status.Keys[k] {
			state = "set"
		}
		rows = append(rows, []string{k, "stored", state})
	}
	for _, k := range slices.Sorted(maps.Keys(o.Spec.Values)) {
		rows = append(rows, []string{k, "plain", o.Spec.Values[k]})
	}
	for _, k := range slices.Sorted(maps.Keys(o.Spec.Derived)) {
		rows = append(rows, []string{k, "derived", o.Spec.Derived[k]})
	}
	c.table(rows)
	users := "nothing"
	if len(o.Status.UsedBy) > 0 {
		users = strings.Join(o.Status.UsedBy, ", ")
	}
	fmt.Fprintln(c.out, "\nUsed by:", users)
	return nil
}

func (c *cli) secretCheck(args []string) error {
	rest, err := c.parse(args, "a secret", 1, 1, nil)
	if err != nil {
		return err
	}
	n, err := name(rest[0])
	if err != nil {
		return err
	}
	var all items[control.KeyCheck]
	if err := c.call("GET", "secrets/"+n+"/check", nil, &all); err != nil {
		return err
	}
	bad := false
	for _, k := range all.Items {
		if k.Problem == "" {
			fmt.Fprintf(c.out, "%s can be built\n", k.Key)
			continue
		}
		bad = true
		fmt.Fprintf(c.err, "%s cannot be built: %s\n", k.Key, k.Problem)
	}
	if bad {
		return silent
	}
	if len(all.Items) == 0 {
		fmt.Fprintln(c.out, "there are no derived keys")
	}
	return nil
}
