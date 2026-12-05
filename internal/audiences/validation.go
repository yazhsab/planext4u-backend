package audiences

import (
	"bytes"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
var key = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func validID(s string) bool { id, e := uuid.Parse(s); return e == nil && id != uuid.Nil }
func validScope(tenant, country string) bool {
	return validID(tenant) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country)
}
func text(s string, max int) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func decode(raw []byte, out any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func has(a []string, v string) bool {
	for _, x := range a {
		if x == v {
			return true
		}
	}
	return false
}
func validRule(r *Rule) bool {
	if r == nil || len(r.Roles) > 5 || len(r.Statuses) > 3 || len(r.Attributes) > 32 || len(r.Metrics) > 16 {
		return false
	}
	if len(r.Roles) == 0 && len(r.Statuses) == 0 && r.GeographyID == "" && r.ReportingNodeID == "" && len(r.Attributes) == 0 && len(r.Metrics) == 0 && r.MinTenureDays == nil && r.MaxTenureDays == nil {
		return false
	}
	seen := map[string]bool{}
	for _, v := range r.Roles {
		if !has(participants.Roles, v) || seen[v] {
			return false
		}
		seen[v] = true
	}
	seen = map[string]bool{}
	for _, v := range r.Statuses {
		if !has(participants.Statuses, v) || seen[v] {
			return false
		}
		seen[v] = true
	}
	if r.PrimaryRoleOnly && len(r.Roles) == 0 || r.PrimaryOrganizationOnly && r.GeographyID == "" && r.ReportingNodeID == "" || r.GeographyID != "" && !validID(r.GeographyID) || r.ReportingNodeID != "" && !validID(r.ReportingNodeID) {
		return false
	}
	for k, v := range r.Attributes {
		if !key.MatchString(k) || !text(v, 160) {
			return false
		}
	}
	seen = map[string]bool{}
	for _, m := range r.Metrics {
		if !key.MatchString(m.Key) || seen[m.Key] || m.Min == nil && m.Max == nil {
			return false
		}
		seen[m.Key] = true
		for _, v := range []*int64{m.Min, m.Max} {
			if v != nil && (*v < 0 || *v > 9007199254740991) {
				return false
			}
		}
		if m.Min != nil && m.Max != nil && *m.Min > *m.Max {
			return false
		}
	}
	for _, d := range []*int{r.MinTenureDays, r.MaxTenureDays} {
		if d != nil && (*d < 0 || *d > 36500) {
			return false
		}
	}
	return !(r.MinTenureDays != nil && r.MaxTenureDays != nil && *r.MinTenureDays > *r.MaxTenureDays)
}
func validInput(in Input) bool {
	if !validID(in.ID) || in.ExpectedRevision < 0 || strings.TrimSpace(in.Name) == "" || !text(in.Name, 160) || in.Enabled == nil {
		return false
	}
	return in.Kind == Static && in.ScheduleSeconds == 0 && in.Rule == nil || in.Kind == Dynamic && in.ScheduleSeconds >= 60 && in.ScheduleSeconds <= 86400 && validRule(in.Rule)
}
