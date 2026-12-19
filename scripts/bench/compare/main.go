// Command compare checks an offline trial plan and paired CI job exports.
// See docs/CI-COMPARISON.md for the CSV contract.
package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const header = "trial,workload,environment,cache,provider,job,result,queue_ms,run_ms"

var id = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,127}$`)

type timing struct{ Queue, Run, Total uint64 }
type sample struct {
	result string
	ms     timing
}
type trial struct {
	group   string
	planned bool
	sides   [2]sample
}
type summary struct {
	Pairs                         int
	BaselineP95MS, TentmakerP95MS timing
}
type report struct {
	Baseline              string
	Planned, Faster, Tied int
	Problems              []string
	Groups                map[string]summary
	Pass                  bool
}

func read(in io.Reader, baseline string) (map[string]*trial, error) {
	r := csv.NewReader(in)
	fields, err := r.Read()
	if err != nil || !slices.Equal(fields, strings.Split(header, ",")) {
		return nil, errors.New("expected CSV header " + header)
	}
	trials := make(map[string]*trial)
	jobs := make(map[[2]string]bool)
	for row := 2; ; row++ {
		f, err := r.Read()
		if err == io.EOF {
			break
		}
		invalid := fmt.Errorf("invalid CSV record %d", row)
		if err != nil || !id.MatchString(f[0]) || !id.MatchString(f[1]) || !id.MatchString(f[2]) ||
			(f[3] != "cold" && f[3] != "warm") {
			return nil, invalid
		}
		group := strings.Join(f[1:4], "/")
		t := trials[f[0]]
		if t == nil {
			t = &trial{group: group}
			trials[f[0]] = t
		}
		if t.group != group {
			return nil, fmt.Errorf("mismatched workload, environment or cache at record %d", row)
		}
		if f[4] == "plan" {
			if t.planned || strings.Join(f[5:], "") != "" {
				return nil, invalid
			}
			t.planned = true
			continue
		}
		side := slices.Index([]string{baseline, "tentmaker"}, f[4])
		if side < 0 || !id.MatchString(f[5]) {
			return nil, invalid
		}
		job := [2]string{f[4], f[5]}
		if jobs[job] || t.sides[side].result != "" {
			return nil, fmt.Errorf("duplicate job or provider attempt at record %d", row)
		}
		jobs[job] = true
		s := &t.sides[side]
		s.result = f[6]
		switch s.result {
		case "failed", "cancelled", "timeout", "skipped":
			if f[7] == "" && f[8] == "" {
				continue
			}
		case "success":
		default:
			return nil, invalid
		}
		q, qerr := strconv.ParseUint(f[7], 10, 52)
		run, rerr := strconv.ParseUint(f[8], 10, 52)
		if qerr != nil || rerr != nil || (s.result == "success" && run == 0) {
			return nil, invalid
		}
		s.ms = timing{q, run, q + run}
	}
	if len(trials) == 0 {
		return nil, errors.New("empty trial plan")
	}
	return trials, nil
}

// Nearest rank is ceil(0.95*n). Compute totals per job before ranking.
func p95(samples []timing) timing {
	var q, run, total []uint64
	for _, s := range samples {
		q = append(q, s.Queue)
		run = append(run, s.Run)
		total = append(total, s.Total)
	}
	at := func(v []uint64) uint64 {
		slices.Sort(v)
		return v[len(v)-len(v)/20-1]
	}
	return timing{at(q), at(run), at(total)}
}

func compare(trials map[string]*trial, baseline string) report {
	out := report{Baseline: baseline, Groups: map[string]summary{}}
	groups := map[string]*[2][]timing{}
	for key, t := range trials {
		if !t.planned {
			out.Problems = append(out.Problems, key+" unplanned")
			continue
		}
		out.Planned++
		for i, s := range t.sides {
			if s.result != "success" {
				status := s.result
				if status == "" {
					status = "missing"
				}
				out.Problems = append(out.Problems, key+" "+[2]string{baseline, "tentmaker"}[i]+" "+status)
			}
		}
		if t.sides[0].result != "success" || t.sides[1].result != "success" {
			continue
		}
		g := groups[t.group]
		if g == nil {
			g = new([2][]timing)
			groups[t.group] = g
		}
		for i, s := range t.sides {
			g[i] = append(g[i], s.ms)
		}
		b, c := t.sides[0].ms, t.sides[1].ms
		switch {
		case c.Queue > b.Queue || c.Run > b.Run:
			out.Problems = append(out.Problems, fmt.Sprintf("%s slower component (baseline queue/run %d/%d ms, tentmaker %d/%d ms)", key, b.Queue, b.Run, c.Queue, c.Run))
		case c.Total < b.Total:
			out.Faster++
		default:
			out.Tied++
		}
	}
	for name, g := range groups {
		out.Groups[name] = summary{len(g[0]), p95(g[0]), p95(g[1])}
	}
	slices.Sort(out.Problems)
	out.Pass = len(out.Problems) == 0 && out.Faster > 0
	return out
}

func run(args []string, in io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 || !id.MatchString(args[0]) || strings.EqualFold(args[0], "tentmaker") || strings.EqualFold(args[0], "plan") {
		fmt.Fprintln(stderr, "usage: compare BASELINE < trials.csv")
		return 2
	}
	trials, err := read(in, args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	out := compare(trials, args[0])
	if json.NewEncoder(stdout).Encode(out) != nil {
		return 2
	}
	if !out.Pass {
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
