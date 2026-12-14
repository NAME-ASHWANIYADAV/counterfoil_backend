package hris

import (
	"strings"
	"time"
)

// MasterSheet is the workbook sheet the stand-in is seeded from.
const MasterSheet = "Master Data"

// Column headers of the Master Data sheet, as TBO's workbook spells them.
const (
	ColID                  = "Associate ID"
	ColName                = "Associate Name"
	ColStatus              = "Service Status"
	ColContractType        = "Contract Type"
	ColDOJ                 = "Date Of Joining"
	ColGroupDOJ            = "TBO Group Date of Joining"
	ColDOB                 = "Date Of Birth"
	ColDateOfExit          = "Date Of Exit"
	ColSeparationApproved  = "Separation Approved Date"
	ColNoticeStart         = "Notice Period Start Date"
	ColAddedDate           = "Associate Added Date"
	ColLastLogin           = "Last Login"
	ColWorkEmail           = "Work Email ID"
	ColPersonalEmail       = "Personal Email ID"
	ColL1Manager           = "L1 Manager Employee ID"
	ColL2Manager           = "L2 Manager Employee Id"
	ColL0Unit              = "L0 Unit"
	ColL1Unit              = "L1 Unit"
	ColL2Unit              = "L2 Unit"
	ColBand                = "Band"
	ColLocation            = "Location Code"
	ColIsOnNotice          = "Is On Notice"
	ColIsTerminated        = "Is Terminated"
	ColRevokeReason        = "Separation Revoke Reason"
	ColSeparationCatAdmin  = "Separation Category - Admin"
	ColSeparationCatAssoc  = "Separation Category - Associate"
	layoutDate             = "02-01-2006"
	layoutNoticeStart      = "02-Jan-06"
	layoutLastLogin        = "02-01-2006 15:04"
	problemMissing         = "missing"
	problemInvalidDatePref = "invalid date"
)

// Associate is one Master Data row, parsed. A zero time means missing.
// Times are read as UTC wall-clock values; the workbook carries no zone.
type Associate struct {
	ID           string `json:"associate_id"`
	Name         string `json:"associate_name"`
	Status       string `json:"service_status"`
	ContractType string `json:"contract_type"`

	DOJ                time.Time `json:"date_of_joining"`
	GroupDOJ           time.Time `json:"group_date_of_joining"`
	DOB                time.Time `json:"date_of_birth"`
	DateOfExit         time.Time `json:"date_of_exit"`
	SeparationApproved time.Time `json:"separation_approved_date"`
	NoticeStart        time.Time `json:"notice_period_start_date"`
	AddedDate          time.Time `json:"associate_added_date"`
	LastLogin          time.Time `json:"last_login"`

	WorkEmail     string `json:"work_email"`
	PersonalEmail string `json:"personal_email"`
	L1ManagerID   string `json:"l1_manager_id"`
	L2ManagerID   string `json:"l2_manager_id"`
	L0Unit        string `json:"l0_unit"`
	L1Unit        string `json:"l1_unit"`
	L2Unit        string `json:"l2_unit"`
	Band          string `json:"band"`
	Location      string `json:"location"`

	IsOnNotice   bool `json:"is_on_notice"`
	IsTerminated bool `json:"is_terminated"`

	SeparationRevokeReason string `json:"separation_revoke_reason"`
	SeparationCategory     string `json:"separation_category"`

	// Offer fields: written only by the stand-in's offer write-back (an
	// accepted offer with its signed document attached); not workbook
	// columns.
	OfferRef            string `json:"offer_ref,omitempty"`
	OfferStatus         string `json:"offer_status,omitempty"`
	OfferDocumentSHA256 string `json:"offer_document_sha256,omitempty"`

	// UpdatedAt is when the stand-in last changed this record. The store
	// fills it on read; the workbook has no such column. A poller advances
	// its cursor from these server values, never from its own clock.
	UpdatedAt time.Time `json:"updated_at"`

	// Raw is the row as loaded; mutations do not rewrite it.
	Raw map[string]string `json:"raw,omitempty"`
}

// Issue is one data-quality finding. Problem never repeats the value.
type Issue struct {
	AssociateID string `json:"associate_id"`
	Column      string `json:"column"`
	Value       string `json:"value"`
	Problem     string `json:"problem"`
}

// requiredDates are expected on every row; a blank one is reported as
// "missing". Other date columns are legitimately blank (no exit yet, never
// logged in) and stay silent.
var requiredDates = map[string]bool{ColDOJ: true, ColDOB: true, ColAddedDate: true}

// ParseAssociate parses one row strictly. Nothing is guessed: a value in
// the wrong format is left zero and reported.
func ParseAssociate(row map[string]string) (Associate, []Issue) {
	get := func(col string) string { return strings.TrimSpace(row[col]) }
	a := Associate{
		ID:                     get(ColID),
		Name:                   get(ColName),
		Status:                 get(ColStatus),
		ContractType:           get(ColContractType),
		WorkEmail:              get(ColWorkEmail),
		PersonalEmail:          get(ColPersonalEmail),
		L1ManagerID:            get(ColL1Manager),
		L2ManagerID:            get(ColL2Manager),
		L0Unit:                 get(ColL0Unit),
		L1Unit:                 get(ColL1Unit),
		L2Unit:                 get(ColL2Unit),
		Band:                   get(ColBand),
		Location:               get(ColLocation),
		SeparationRevokeReason: get(ColRevokeReason),
		SeparationCategory:     get(ColSeparationCatAdmin),
		Raw:                    row,
	}
	if a.SeparationCategory == "" {
		a.SeparationCategory = get(ColSeparationCatAssoc)
	}
	var issues []Issue
	report := func(col, val, problem string) {
		issues = append(issues, Issue{AssociateID: a.ID, Column: col, Value: val, Problem: problem})
	}
	if a.ID == "" {
		report(ColID, "", problemMissing)
	}
	date := func(dst *time.Time, col, layout, want string) {
		v := get(col)
		if v == "" {
			if requiredDates[col] {
				report(col, "", problemMissing)
			}
			return
		}
		t, err := time.Parse(layout, v)
		if err != nil {
			report(col, v, problemInvalidDatePref+" (want "+want+")")
			return
		}
		*dst = t
	}
	date(&a.DOJ, ColDOJ, layoutDate, "dd-mm-yyyy")
	date(&a.GroupDOJ, ColGroupDOJ, layoutDate, "dd-mm-yyyy")
	date(&a.DOB, ColDOB, layoutDate, "dd-mm-yyyy")
	date(&a.DateOfExit, ColDateOfExit, layoutDate, "dd-mm-yyyy")
	date(&a.SeparationApproved, ColSeparationApproved, layoutDate, "dd-mm-yyyy")
	date(&a.AddedDate, ColAddedDate, layoutDate, "dd-mm-yyyy")
	date(&a.NoticeStart, ColNoticeStart, layoutNoticeStart, "dd-Mon-yy")
	date(&a.LastLogin, ColLastLogin, layoutLastLogin, "dd-mm-yyyy hh:mm")

	boolean := func(dst *bool, col string) {
		switch v := get(col); v {
		case "Yes":
			*dst = true
		case "No", "":
		default:
			report(col, v, "invalid boolean (want Yes or No)")
		}
	}
	boolean(&a.IsOnNotice, ColIsOnNotice)
	boolean(&a.IsTerminated, ColIsTerminated)
	return a, issues
}

// LoadWorkbook reads the Master Data sheet at path. Rows without an ID are
// reported and skipped; a repeated ID is reported and the first row kept.
func LoadWorkbook(path string) (map[string]Associate, []Issue, error) {
	_, rows, err := ReadSheet(path, MasterSheet)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string]Associate, len(rows))
	var issues []Issue
	for _, row := range rows {
		a, is := ParseAssociate(row)
		issues = append(issues, is...)
		if a.ID == "" {
			continue
		}
		if _, dup := out[a.ID]; dup {
			issues = append(issues, Issue{AssociateID: a.ID, Column: ColID, Value: a.ID, Problem: "duplicate Associate ID; first row kept"})
			continue
		}
		out[a.ID] = a
	}
	return out, issues, nil
}
