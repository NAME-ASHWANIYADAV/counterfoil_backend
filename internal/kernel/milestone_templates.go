package kernel

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// MilestoneTemplate is one version of one greeting. Key is an event key
// (birthday, work_anniversary.manager), the ".milestone" variant of one,
// or "combined" (the subject of a mail naming several milestones, C14).
type MilestoneTemplate struct {
	Key     string `json:"key"`
	Version int    `json:"version"`
	Subject string `json:"subject"`
	Line    string `json:"line"`
}

type milestoneTemplateFile struct {
	Format    string              `json:"format"`
	Templates []MilestoneTemplate `json:"templates"`
}

// LoadMilestoneTemplates reads rules/milestone_templates.json: version 1
// of every greeting.
func LoadMilestoneTemplates(path string) (map[string][]MilestoneTemplate, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f milestoneTemplateFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("milestone templates %s: %w", path, err)
	}
	if f.Format != "counterfoil.milestone_templates/v1" {
		return nil, fmt.Errorf("milestone templates %s: format must be counterfoil.milestone_templates/v1", path)
	}
	out := map[string][]MilestoneTemplate{}
	for _, t := range f.Templates {
		if len(out[t.Key]) > 0 {
			return nil, fmt.Errorf("milestone templates %s: %s is listed twice", path, t.Key)
		}
		if err := checkTemplate(t.Key, t.Subject, t.Line); err != nil {
			return nil, fmt.Errorf("milestone templates %s: %w", path, err)
		}
		t.Version = 1
		out[t.Key] = []MilestoneTemplate{t}
	}
	if len(out["combined"]) == 0 {
		return nil, fmt.Errorf("milestone templates %s: a combined subject is required", path)
	}
	return out, nil
}

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// checkTemplate allows only the day-and-month placeholders (C13): a
// template can never name a date of birth, a birth year or an age.
func checkTemplate(key, subject, line string) error {
	if strings.TrimSpace(subject) == "" {
		return fmt.Errorf("%s: a subject is required", key)
	}
	for _, p := range placeholder.FindAllString(subject+" "+line, -1) {
		switch p {
		case "{first_name}", "{day_month}":
		case "{years}":
			if !strings.HasPrefix(key, "work_anniversary") {
				return fmt.Errorf("%s: {years} is service years, for work anniversaries only", key)
			}
		default:
			return fmt.Errorf("%s: placeholder %s is not allowed (only {first_name}, {day_month} and {years}); a date of birth, a birth year or an age is never named", key, p)
		}
	}
	return nil
}

// activeTemplateVersions is the latest version of every template.
func (a *App) activeTemplateVersions() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]int{}
	for k, vs := range a.msTemplates {
		out[k] = vs[len(vs)-1].Version
	}
	return out
}

func (a *App) templateVersion(key string, v int) (MilestoneTemplate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.msTemplates[key] {
		if t.Version == v {
			return t, true
		}
	}
	return MilestoneTemplate{}, false
}

// PublishMilestoneTemplate makes a new version of one greeting active
// (HR Admin or HR Ops). The text is receipted; it holds no personal data.
func (a *App) PublishMilestoneTemplate(userID, key, subject, line string) (int, error) {
	u, ok := a.User(userID)
	if !ok || (u.Role != "hradmin" && u.Role != "hrops") {
		return 0, fmt.Errorf("REFUSED: only HR Admin or HR Ops may publish a greeting")
	}
	if v := a.activeTemplateVersions()[key]; v == 0 {
		return 0, fmt.Errorf("unknown greeting %q", key)
	}
	if err := checkTemplate(key, subject, line); err != nil {
		return 0, fmt.Errorf("REFUSED: %w", err)
	}
	a.msMu.Lock()
	defer a.msMu.Unlock()
	t := MilestoneTemplate{Key: key, Version: a.activeTemplateVersions()[key] + 1, Subject: subject, Line: line}
	err := a.emit(core.Receipt{Action: "milestone.template.published", ActorType: "human", ActorID: userID,
		Data: map[string]any{"template": t}})
	return t.Version, err
}

// msMail is one rendered greeting. It never enters a receipt.
type msMail struct {
	Subject, Body string
	Versions      string // "birthday@1,work_anniversary@2"
}

func firstName(name string) string {
	if f := strings.Fields(name); len(f) > 0 {
		return f[0]
	}
	return name
}

// renderMilestoneMail renders one mail for a person's milestones (one or
// several, C14) from the given template versions.
func (a *App) renderMilestoneMail(evs []msEvent, celebrant, recipient hris.Associate, versions map[string]int) (msMail, error) {
	fill := func(s string, ev msEvent) string {
		return strings.NewReplacer("{first_name}", firstName(celebrant.Name),
			"{day_month}", ev.Day.Format("2 January"), "{years}", fmt.Sprint(ev.Years)).Replace(s)
	}
	pick := func(key string) (MilestoneTemplate, error) {
		t, ok := a.templateVersion(key, versions[key])
		if !ok {
			return t, fmt.Errorf("no greeting %s version %d", key, versions[key])
		}
		return t, nil
	}
	var lines []string
	used := map[string]int{}
	subject := ""
	for _, ev := range evs {
		key := ev.Key
		if ev.Milestone && versions[ev.Type+".milestone"] > 0 && ev.Audience == "employee" {
			key = ev.Type + ".milestone"
		}
		t, err := pick(key)
		if err != nil {
			return msMail{}, err
		}
		used[key] = t.Version
		lines = append(lines, fill(t.Line, ev))
		subject = fill(t.Subject, ev)
	}
	if len(evs) > 1 {
		t, err := pick("combined")
		if err != nil {
			return msMail{}, err
		}
		used["combined"] = t.Version
		subject = fill(t.Subject, evs[0])
	}
	var vs []string
	for k, v := range used {
		vs = append(vs, fmt.Sprintf("%s@%d", k, v))
	}
	sort.Strings(vs)
	body := "Dear " + firstName(recipient.Name) + ",\n\n" + strings.Join(lines, "\n") +
		"\n\nWith warm wishes,\nThe People team, TBO"
	return msMail{Subject: subject, Body: body, Versions: strings.Join(vs, ",")}, nil
}

// MilestoneTemplates is the greeting in force for every event, by key.
func (a *App) MilestoneTemplates() []MilestoneTemplate {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]MilestoneTemplate, 0, len(a.msTemplates))
	for _, vs := range a.msTemplates {
		out = append(out, vs[len(vs)-1])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
