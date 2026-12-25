package spec

import (
	"fmt"
	"regexp"
	"strings"
)

var placeholder = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// Fill replaces parameters in one pass, so inserted text is not searched
// again. A planned task also gives the run's input, and may then use nothing
// else in double braces. A run's own input is a person's text, where other
// double braces are left alone.
func Fill(text string, params map[string]string, runInput *string) (string, error) {
	var bad error
	out := placeholder.ReplaceAllStringFunc(text, func(found string) string {
		name := placeholder.FindStringSubmatch(found)[1]
		if name == "run.input" && runInput != nil {
			return *runInput
		}
		if p, ok := strings.CutPrefix(name, "param."); ok {
			if v, ok := params[p]; ok {
				return v
			}
			bad = fmt.Errorf("the team declares no parameter named %q", p)
		} else if runInput != nil {
			bad = fmt.Errorf("%s is not known; use {{run.input}} or {{param.NAME}}", found)
		}
		return found
	})
	if bad != nil {
		return "", bad
	}
	return out, nil
}

// ParameterValues combines a run's values with the team's defaults.
func (t *Team) ParameterValues(given map[string]string) map[string]string {
	all := map[string]string{}
	for _, p := range t.Parameters {
		if p.Default != nil {
			all[p.Name] = *p.Default
		}
	}
	for k, v := range given {
		all[k] = v
	}
	return all
}
