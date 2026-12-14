package kernel

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// JoinerRules is rules/joiners.json: kit rules (A9), per-contract-type
// eligibility (S13) and the joiner timings HR may change.
type JoinerRules struct {
	Format             string                 `json:"format"`
	UPNDomain          string                 `json:"upn_domain"`
	UrgentWithin       int                    `json:"urgent_within_working_days"`
	AdminSheet         AdminSheetRules        `json:"admin_sheet"`
	Kits               []KitRule              `json:"kits"`
	Eligibility        map[string]Eligibility `json:"eligibility"`
	DefaultEligibility Eligibility            `json:"default_eligibility"`
}

// AdminSheetRules is how seat and access-card requests reach Admin.
type AdminSheetRules struct {
	DueBefore int    `json:"due_working_days_before_doj"` // default 2
	Notify    string `json:"notify"`                      // Admin's mailbox; default admin.desk@<upn_domain>
}

// KitRule maps a joiner's band, unit and contract type to a kit.
type KitRule struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Match struct {
		Bands         []string `json:"bands,omitempty"`
		L1Units       []string `json:"l1_units,omitempty"`
		ContractTypes []string `json:"contract_types,omitempty"`
	} `json:"match"`
	Items []string `json:"items"`
}

// Eligibility says what a contract type is provisioned with.
type Eligibility struct {
	Kit     bool `json:"kit"`
	Account bool `json:"account"`
}

// LoadJoinerRules reads rules/joiners.json. Every kit needs an id and at
// least one match field, so that no rule matches everyone by accident.
func LoadJoinerRules(path string) (*JoinerRules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseJoinerRules(b, path)
}

func parseJoinerRules(b []byte, path string) (*JoinerRules, error) {
	var jr JoinerRules
	if err := json.Unmarshal(b, &jr); err != nil {
		return nil, fmt.Errorf("joiners %s: %w", path, err)
	}
	seen := map[string]bool{"none": true}
	for _, k := range jr.Kits {
		if k.ID == "" || seen[k.ID] {
			return nil, fmt.Errorf("joiners %s: kit ids must be unique, non-empty and not \"none\" (%q)", path, k.ID)
		}
		seen[k.ID] = true
		if len(k.Match.Bands)+len(k.Match.L1Units)+len(k.Match.ContractTypes) == 0 {
			return nil, fmt.Errorf("joiners %s: kit %s matches everyone; name at least one band, unit or contract type", path, k.ID)
		}
	}
	if jr.UPNDomain == "" {
		return nil, fmt.Errorf("joiners %s: upn_domain is required", path)
	}
	if jr.UrgentWithin == 0 {
		jr.UrgentWithin = 3
	}
	if jr.AdminSheet.DueBefore == 0 {
		jr.AdminSheet.DueBefore = 2
	}
	if jr.AdminSheet.Notify == "" {
		jr.AdminSheet.Notify = "admin.desk@" + jr.UPNDomain
	}
	if _, err := strictEmail(jr.AdminSheet.Notify); err != nil {
		return nil, fmt.Errorf("joiners: admin_sheet.notify is %v", err)
	}
	return &jr, nil
}

func inFold(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(v)) {
			return true
		}
	}
	return false
}

// MatchKit returns the first kit rule matching the joiner, if any.
func (jr *JoinerRules) MatchKit(band, l1Unit, contractType string) (KitRule, bool) {
	for _, k := range jr.Kits {
		if inFold(k.Match.Bands, band) && inFold(k.Match.L1Units, l1Unit) && inFold(k.Match.ContractTypes, contractType) {
			return k, true
		}
	}
	return KitRule{}, false
}

// Kit looks a kit up by id. "none" is HR's explicit choice of no kit.
func (jr *JoinerRules) Kit(id string) (KitRule, bool) {
	if id == "none" {
		return KitRule{ID: "none", Title: "No kit"}, true
	}
	for _, k := range jr.Kits {
		if k.ID == id {
			return k, true
		}
	}
	return KitRule{}, false
}

// EligibilityFor returns a contract type's eligibility and whether the
// type is listed (false means the default applied).
func (jr *JoinerRules) EligibilityFor(contractType string) (Eligibility, bool) {
	for k, e := range jr.Eligibility {
		if strings.EqualFold(k, strings.TrimSpace(contractType)) {
			return e, true
		}
	}
	return jr.DefaultEligibility, false
}

// UPN builds a work address from the naming rule: given.family@domain,
// letters and digits only. A personal address is never used (S11). It does
// not check that the address is free: see App.assignUPN.
func (jr *JoinerRules) UPN(name string) string {
	return jr.UPNLocal(name) + "@" + jr.UPNDomain
}

// UPNLocal is the local part the naming rule gives; empty when the name
// has no usable letters.
func (jr *JoinerRules) UPNLocal(name string) string {
	var parts []string
	for _, f := range strings.Fields(strings.ToLower(name)) {
		var b strings.Builder
		for _, r := range f {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
				b.WriteRune(r)
			}
		}
		if b.Len() > 0 {
			parts = append(parts, b.String())
		}
	}
	if len(parts) > 2 {
		parts = []string{parts[0], parts[len(parts)-1]}
	}
	return strings.Join(parts, ".")
}
