package localverticals

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"strings"
	"unicode"
	"unicode/utf8"
)

type ClassifiedJob struct {
	Employer               string   `json:"employer"`
	EmploymentType         string   `json:"employment_type"`
	WorkMode               string   `json:"work_mode"`
	SalaryMinMinor         int64    `json:"salary_min_minor"`
	SalaryMaxMinor         int64    `json:"salary_max_minor"`
	SalaryPeriod           string   `json:"salary_period"`
	MinimumExperienceYears int      `json:"minimum_experience_years"`
	Skills                 []string `json:"skills"`
}
type ClassifiedMatrimony struct {
	ProfileFor     string `json:"profile_for"`
	DisplayName    string `json:"display_name"`
	AgeYears       int    `json:"age_years"`
	Gender         string `json:"gender"`
	Education      string `json:"education"`
	Occupation     string `json:"occupation"`
	ProfileConsent bool   `json:"profile_consent"`
}

func profileText(v string, min, max int) bool {
	if strings.TrimSpace(v) != v || !utf8.ValidString(v) || utf8.RuneCountInString(v) < min || utf8.RuneCountInString(v) > max {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func validClassifiedProfiles(category string, job *ClassifiedJob, matrimony *ClassifiedMatrimony) bool {
	category = strings.ToUpper(category)
	if category == "JOBS" {
		if job == nil || matrimony != nil || !profileText(job.Employer, 2, 120) || !map[string]bool{"FULL_TIME": true, "PART_TIME": true, "CONTRACT": true, "INTERNSHIP": true}[job.EmploymentType] || !map[string]bool{"ONSITE": true, "HYBRID": true, "REMOTE": true}[job.WorkMode] || job.SalaryMinMinor < 0 || job.SalaryMaxMinor < job.SalaryMinMinor || job.SalaryMaxMinor > financial.MaxSafeMinor || job.MinimumExperienceYears < 0 || job.MinimumExperienceYears > 60 || len(job.Skills) > 20 {
			return false
		}
		if job.SalaryMaxMinor > 0 && !map[string]bool{"MONTHLY": true, "ANNUAL": true, "HOURLY": true}[job.SalaryPeriod] || job.SalaryMaxMinor == 0 && job.SalaryPeriod != "" && job.SalaryPeriod != "UNDISCLOSED" {
			return false
		}
		seen := map[string]bool{}
		for _, skill := range job.Skills {
			key := strings.ToLower(skill)
			if !profileText(skill, 1, 60) || seen[key] {
				return false
			}
			seen[key] = true
		}
		return true
	}
	if category == "MATRIMONY" {
		return job == nil && matrimony != nil && matrimony.ProfileConsent && map[string]bool{"SELF": true, "FAMILY": true}[matrimony.ProfileFor] && profileText(matrimony.DisplayName, 2, 120) && matrimony.AgeYears >= 18 && matrimony.AgeYears <= 100 && map[string]bool{"FEMALE": true, "MALE": true, "NON_BINARY": true, "NOT_SPECIFIED": true}[matrimony.Gender] && profileText(matrimony.Education, 0, 160) && profileText(matrimony.Occupation, 0, 160)
	}
	return job == nil && matrimony == nil
}

func matchesClassifiedProfile(value ClassifiedListing, f ClassifiedSearch) bool {
	if f.SalaryPeriod != "" && (value.Job == nil || value.Job.SalaryPeriod != f.SalaryPeriod) {
		return false
	}
	if f.EmploymentType != "" && (value.Job == nil || value.Job.EmploymentType != f.EmploymentType) || f.WorkMode != "" && (value.Job == nil || value.Job.WorkMode != f.WorkMode) {
		return false
	}
	if f.MinSalaryMinor > 0 && (value.Job == nil || value.Job.SalaryMaxMinor < f.MinSalaryMinor) || f.MaxSalaryMinor > 0 && (value.Job == nil || value.Job.SalaryMaxMinor == 0 || value.Job.SalaryMinMinor > f.MaxSalaryMinor) {
		return false
	}
	return !(f.MinimumAge > 0 && (value.Matrimony == nil || value.Matrimony.AgeYears < f.MinimumAge) || f.MaximumAge > 0 && (value.Matrimony == nil || value.Matrimony.AgeYears > f.MaximumAge) || f.Gender != "" && (value.Matrimony == nil || value.Matrimony.Gender != f.Gender))
}
func validClassifiedMoney(price Money) bool {
	return price.AmountMinor >= 0 && price.AmountMinor <= financial.MaxSafeMinor
}
