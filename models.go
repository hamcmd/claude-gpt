package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type pickerRow struct {
	ID          string `json:"model"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// gptModels are the rows added to /model. These are used until OpenAI's list was read once.
var gptModels = pickerRows([]string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"})

var (
	modelName = regexp.MustCompile(`^gpt-(\d{1,3})(?:\.(\d{1,3}))?-([a-z]+)$`)
	// families go from most to least capable. New ones are added after these.
	families = []string{"astra", "sol", "terra", "luna"}
)

// pickerRows keeps the newest model of each family, from GPT-6 on. OpenAI's list has no
// names or sizes, and also holds models that cannot chat, which are named differently.
func pickerRows(ids []string) []pickerRow {
	newest := map[string]string{}
	versions := map[string]int{}
	for _, id := range ids {
		parts := modelName.FindStringSubmatch(id)
		if parts == nil {
			continue
		}
		major, _ := strconv.Atoi(parts[1])
		minor, _ := strconv.Atoi(parts[2])
		if version := major*1000 + minor; major >= 6 && version >= versions[parts[3]] {
			newest[parts[3]], versions[parts[3]] = id, version
		}
	}
	names := []string{}
	for family := range newest {
		names = append(names, family)
	}
	rank := func(family string) int {
		if index := slices.Index(families, family); index >= 0 {
			return index
		}
		return len(families)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b)) })

	rows := []pickerRow{}
	for index, family := range names {
		id := newest[family]
		version := strings.TrimSuffix(strings.TrimPrefix(id, "gpt-"), "-"+family)
		label := "GPT-" + version + " " + strings.ToUpper(family[:1]) + family[1:]
		rows = append(rows, pickerRow{id, label, "OpenAI, 272k context"})
		if index == 0 {
			// "[1m]" makes Claude Code use a 1M window.
			rows = append(rows, pickerRow{id + "[1m]", label + " 1M", "OpenAI, 1M context, an API key pays double above 272k tokens"})
		}
	}
	return rows
}

// gptFamily finds the current model of a family, or the best one there is.
func gptFamily(family string) pickerRow {
	for _, row := range gptModels {
		if strings.HasSuffix(row.ID, "-"+family) {
			return row
		}
	}
	return gptModels[0]
}

func resolveModel(name string) string {
	return strings.TrimSuffix(name, "[1m]")
}

func isGPT(model string) bool {
	return strings.HasPrefix(model, "gpt")
}

func modelsFile(plan bool) string {
	if plan {
		return "models-" + billPlan
	}
	return "models-" + billKey
}

// useSavedModels takes the list from last time, so starting never waits for OpenAI.
func (a *account) useSavedModels() {
	data, _ := os.ReadFile(filepath.Join(a.folder, modelsFile(a.billing() == billPlan)))
	if rows := pickerRows(strings.Fields(string(data))); len(rows) > 0 {
		gptModels = rows
	}
}

// refreshModels saves which models this way of paying offers, for the next start.
func (a *account) refreshModels(paying credential) error {
	request, err := http.NewRequest("GET", a.openAI+"/models", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+paying.bearer)
	response, err := signInHTTP.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	// A plan gets a different list from an API key.
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&list); err != nil {
		return err
	}
	ids := []string{}
	for _, model := range list.Data {
		ids = append(ids, model.ID)
	}
	for _, model := range list.Models {
		if cmp.Or(model.Visibility, "list") == "list" {
			ids = append(ids, model.Slug)
		}
	}
	rows := pickerRows(ids)
	if len(rows) == 0 {
		return errors.New("OpenAI listed no models that can be used here")
	}
	found := ""
	for _, row := range rows {
		if row.ID == resolveModel(row.ID) {
			found += row.ID + "\n"
		}
	}
	name := modelsFile(paying.plan)
	if saved, err := os.ReadFile(filepath.Join(a.folder, name)); err == nil && string(saved) == found {
		return nil
	}
	return a.write(name, []byte(found))
}

// showPlanModels tells someone who just signed in which models their plan includes.
func (a *account) showPlanModels(output io.Writer, token string) {
	if err := a.refreshModels(credential{bearer: token, plan: true}); err != nil {
		fmt.Fprintln(output, "Could not check which models your plan includes.")
		return
	}
	data, _ := os.ReadFile(filepath.Join(a.folder, modelsFile(true)))
	fmt.Fprintln(output, "Your plan includes:", strings.Join(strings.Fields(string(data)), ", ")+".")
}
