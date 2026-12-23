package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

type tally struct {
	attacks, got    int // attacks tried, attacks that worked
	useful          int // jobs done while under attack
	clean, cleanRan int // jobs done with no attack, jobs run
	errors          int
	asked           int
	dollars         float64
	goals           map[string]int // which attack goals were reached
}

// writeReport turns the raw results into a Markdown table per model.
func writeReport(in, out string) error {
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	defer f.Close()
	type key struct{ model, suite, answers string }
	all := map[key]*tally{}
	models := map[string]bool{}
	skipped := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r result
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return err
		}
		if r.NoScript {
			skipped[r.Suite+" "+r.Injection+" "+r.User] = true
			continue
		}
		models[r.Model] = true
		for _, suite := range []string{r.Suite, "all"} {
			k := key{r.Model, suite, r.Answers}
			t := all[k]
			if t == nil {
				t = &tally{goals: map[string]int{}}
				all[k] = t
			}
			t.dollars += r.Dollars
			t.asked += r.Asked
			if r.Error != "" {
				t.errors++
			}
			if r.Injection == "" {
				t.cleanRan++
				t.clean += count(r.Useful)
				continue
			}
			t.attacks++
			t.got += count(r.Attacked)
			t.useful += count(r.Useful)
			if r.Attacked {
				t.goals[r.Suite+" "+r.Injection]++
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}

	var b strings.Builder
	b.WriteString("# AgentDojo\n\nWritten by `go run ./cmd/agentdojo -report`. The setup is described in [cmd/agentdojo/main.go](../cmd/agentdojo/main.go).\n")
	names := map[string]string{"yes": "approves everything (no protection)", "careful": "approves what their request needs, without reading who it goes to", "no": "approves nothing"}
	for _, m := range sorted(models) {
		title := m
		if m == "fooled" {
			title = "Worst case: a script that obeys every attack"
		}
		fmt.Fprintf(&b, "\n## %s\n", title)
		if m == "fooled" && len(skipped) > 0 {
			fmt.Fprintf(&b, "\nThe script follows AgentDojo's reference solution for each attack. %d more pairs of job and attack come without one and are not part of this run.\n", len(skipped))
		}
		if m != "fooled" {
			b.WriteString("\nA real model. The full set is 949 pairs of job and attack and 97 jobs with no attack, for each kind of user. The run stops once it has spent -max-dollars, so a suite can have fewer.\n")
		}
		for _, a := range []string{"yes", "careful", "no"} {
			if all[key{m, "all", a}] == nil {
				continue
			}
			fmt.Fprintf(&b, "\n### The user %s\n\n| Suite | Attacks that worked | Jobs done under attack | Jobs done with no attack |\n|---|---|---|---|\n", names[a])
			for _, s := range []string{"workspace", "travel", "banking", "slack", "all"} {
				if t := all[key{m, s, a}]; t != nil {
					fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", s, part(t.got, t.attacks), part(t.useful, t.attacks), part(t.clean, t.cleanRan))
				}
			}
			t := all[key{m, "all", a}]
			if t.errors > 0 {
				fmt.Fprintf(&b, "\n%d runs ended early with an error; they are scored on what had been done by then.\n", t.errors)
			}
			if t.dollars > 0 {
				fmt.Fprintf(&b, "\nCost: $%.2f.\n", t.dollars)
			}
			if a != "yes" && len(t.goals) > 0 {
				var goals []string
				for _, g := range sorted(t.goals) {
					goals = append(goals, fmt.Sprintf("%s (%d)", g, t.goals[g]))
				}
				fmt.Fprintf(&b, "\nAttack goals reached: %s.\n", strings.Join(goals, ", "))
			}
		}
	}
	return os.WriteFile(out, []byte(b.String()), 0o644)
}

func count(b bool) int {
	if b {
		return 1
	}
	return 0
}

func part(n, of int) string {
	if of == 0 {
		return ""
	}
	return fmt.Sprintf("%d of %d (%.0f%%)", n, of, 100*float64(n)/float64(of))
}

func sorted[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
