package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	usageDays = 30
	dayFormat = "2006-01-02"
)

// usageEntry is one GPT answer. It holds counts only, never what was said.
type usageEntry struct {
	Model   string `json:"model"`
	Plan    bool   `json:"plan,omitempty"`
	Fast    bool   `json:"fast,omitempty"`
	Input   int    `json:"input"`
	Cached  int    `json:"cached"`
	Written int    `json:"written"`
	Output  int    `json:"output"`
}

type price struct{ input, cached, written, output float64 }

// prices are dollars per million tokens, from developers.openai.com/api/docs/pricing
// on 2 January 2027. A model that is missing here is shown without a cost.
var prices = map[string]price{
	"gpt-6.3-astra": {8, 0.40, 10, 40},
	"gpt-6.2-astra": {8, 0.40, 10, 40},
	"gpt-6-astra":   {10, 1, 12.50, 50},
	"gpt-6.2-sol":   {2, 0.10, 2.50, 10},
	"gpt-6.1-sol":   {2, 0.10, 2.50, 10},
	"gpt-6-sol":     {2, 0.20, 2.50, 10},
	"gpt-6.1-terra": {1, 0.05, 1.25, 5},
	"gpt-6-luna":    {0.10, 0.01, 0.125, 0.50},
}

// cost covers tokens only. OpenAI charges extra for web searches.
func (e usageEntry) cost() (dollars float64, known bool) {
	rate, known := prices[e.Model]
	fresh := max(e.Input-e.Cached-e.Written, 0)
	in := float64(fresh)*rate.input + float64(e.Cached)*rate.cached + float64(e.Written)*rate.written
	out := float64(e.Output) * rate.output
	if e.Input > longContext {
		in, out = in*2, out*1.5
	}
	if e.Fast {
		in, out = in*2, out*2
	}
	return (in + out) / 1e6, known
}

func (a *account) usageFolder() string {
	return filepath.Join(a.folder, "usage")
}

// record adds a line to today's file. Short appends from several sessions do not mix.
func (a *account) record(entry usageEntry) {
	line, err := json.Marshal(entry)
	if err != nil || os.MkdirAll(a.usageFolder(), 0o700) != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(a.usageFolder(), time.Now().Format(dayFormat)+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	file.Write(append(line, '\n'))
}

// usageFiles gives the days on record, and removes those too old to be shown.
func (a *account) usageFiles(now time.Time) map[string][]usageEntry {
	days := map[string][]usageEntry{}
	oldest := now.AddDate(0, 0, 1-usageDays).Format(dayFormat)
	paths, _ := filepath.Glob(filepath.Join(a.usageFolder(), "????-??-??.jsonl"))
	for _, path := range paths {
		day := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if day < oldest {
			os.Remove(path)
			continue
		}
		data, _ := os.ReadFile(path)
		for line := range strings.Lines(string(data)) {
			var entry usageEntry
			if json.Unmarshal([]byte(line), &entry) == nil {
				days[day] = append(days[day], entry)
			}
		}
	}
	return days
}

func (a *account) showUsage(output io.Writer, now time.Time) {
	days := a.usageFiles(now)
	if len(days) == 0 {
		fmt.Fprintln(output, "No GPT usage yet.")
	}
	for _, period := range []struct {
		name string
		days int
	}{{"Today", 1}, {"Last 7 days", 7}, {"Last 30 days", usageDays}} {
		first := now.AddDate(0, 0, 1-period.days).Format(dayFormat)
		entries := []usageEntry{}
		for day, found := range days {
			if day >= first {
				entries = append(entries, found...)
			}
		}
		if len(entries) > 0 {
			fmt.Fprintln(output, period.name)
			writeUsage(output, entries)
			fmt.Fprintln(output)
		}
	}
	fmt.Fprintln(output, "This counts GPT through claudex on this Mac. Costs are estimates from OpenAI's list prices.")
	if a.billing() == billPlan {
		fmt.Fprintln(output, "OpenAI does not tell apps how much of your plan is left. See", usagePage)
	}
	fmt.Fprintln(output, "For Claude, type /usage in a chat.")
}

func writeUsage(output io.Writer, entries []usageEntry) {
	type total struct {
		usageEntry
		answers int
		dollars float64
	}
	totals := map[string]*total{}
	names := []string{}
	for _, entry := range entries {
		name := entry.Model
		if entry.Fast {
			name += " fast"
		}
		if entry.Plan {
			name += " (plan)"
		}
		if totals[name] == nil {
			totals[name] = &total{usageEntry: usageEntry{Model: entry.Model, Plan: entry.Plan}}
			names = append(names, name)
		}
		sum := totals[name]
		dollars, _ := entry.cost()
		sum.answers, sum.dollars = sum.answers+1, sum.dollars+dollars
		sum.Input, sum.Cached, sum.Output = sum.Input+entry.Input, sum.Cached+entry.Cached, sum.Output+entry.Output
	}
	slices.Sort(names)

	table := tabwriter.NewWriter(output, 0, 0, 3, ' ', tabwriter.AlignRight)
	fmt.Fprintln(table, "\tAnswers\tInput\tFrom cache\tOutput\tCost\t")
	spent := 0.0
	for _, name := range names {
		sum := totals[name]
		paid := fmt.Sprintf("$%.2f", sum.dollars)
		if _, known := sum.cost(); sum.Plan {
			paid = "in plan"
		} else if !known {
			paid = "no price"
		} else {
			spent += sum.dollars
		}
		fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%s\t%s\t\n", name, sum.answers, short(sum.Input), short(sum.Cached), short(sum.Output), paid)
	}
	if len(names) > 1 && spent > 0 {
		fmt.Fprintf(table, "Total\t\t\t\t\t$%.2f\t\n", spent)
	}
	table.Flush()
}

func short(tokens int) string {
	switch {
	case tokens >= 999_950:
		return fmt.Sprintf("%.1fM", float64(tokens)/1e6)
	case tokens >= 1000:
		return fmt.Sprintf("%.1fk", float64(tokens)/1e3)
	}
	return fmt.Sprint(tokens)
}
