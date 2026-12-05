package advertising

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"time"
)

var (
	publisherPattern = regexp.MustCompile(`^pub-[0-9]{16}$`)
	appPattern       = regexp.MustCompile(`^ca-app-pub-[0-9]{16}~[0-9]{10}$`)
	countryPattern   = regexp.MustCompile(`^[A-Z]{2}$`)
	decimalPattern   = regexp.MustCompile(`^(0|[1-9][0-9]*|-[1-9][0-9]*)$`)
)

const maxReportBytes = 2 << 20
const maxReportRows = 1000

type ReportRequest struct {
	PublisherID string `json:"publisher_id"`
	AppID       string `json:"app_id"`
	Platform    string `json:"platform"`
	Country     string `json:"country"`
	Currency    string `json:"currency"`
	StartDate   string `json:"start_date"`
	EndDate     string `json:"end_date"`
}

type ReportRow struct {
	Date                    string `json:"date"`
	AppID                   string `json:"app_id"`
	Platform                string `json:"platform"`
	Country                 string `json:"country"`
	Impressions             string `json:"impressions"`
	Clicks                  string `json:"clicks"`
	EstimatedEarningsMicros string `json:"estimated_earnings_micros"`
}

// ProviderReport is an estimated network report, including provider warnings.
// Complete describes the imported report, never settlement or payment finality.
type ProviderReport struct {
	EvidenceBody            []byte        `json:"-"`
	Request                 ReportRequest `json:"request"`
	ReportingTimeZone       string        `json:"reporting_time_zone"`
	Rows                    []ReportRow   `json:"rows"`
	Impressions             string        `json:"impressions"`
	Clicks                  string        `json:"clicks"`
	EstimatedEarningsMicros string        `json:"estimated_earnings_micros"`
	WarningTypes            []string      `json:"warning_types"`
	MatchingRowCount        string        `json:"matching_row_count"`
	Complete                bool          `json:"complete"`
	EvidenceSHA256          string        `json:"evidence_sha256"`
	Basis                   string        `json:"basis"`
	RecognizedRevenue       bool          `json:"recognized_revenue"`
}

type reportDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}
type reportDateRange struct {
	Start reportDate `json:"startDate"`
	End   reportDate `json:"endDate"`
}
type reportLocalization struct {
	Currency string `json:"currencyCode"`
	Language string `json:"languageCode"`
}
type googleHeader struct {
	Dates        reportDateRange    `json:"dateRange"`
	Localization reportLocalization `json:"localizationSettings"`
	TimeZone     string             `json:"reportingTimeZone"`
}
type googleDimension struct {
	Value string `json:"value"`
	Label string `json:"displayLabel"`
}
type googleMetric struct {
	Integer *string         `json:"integerValue"`
	Micros  *string         `json:"microsValue"`
	Double  json.RawMessage `json:"doubleValue"`
}
type googleRow struct {
	Dimensions map[string]googleDimension `json:"dimensionValues"`
	Metrics    map[string]googleMetric    `json:"metricValues"`
}
type googleFooter struct {
	Warnings []struct {
		Type        string `json:"type"`
		Description string `json:"description"`
	} `json:"warnings"`
	Count string `json:"matchingRowCount"`
}
type googlePart struct {
	Header *googleHeader `json:"header"`
	Row    *googleRow    `json:"row"`
	Footer *googleFooter `json:"footer"`
}

func (r ReportRequest) dates() (time.Time, time.Time, error) {
	start, e1 := time.Parse(time.DateOnly, r.StartDate)
	end, e2 := time.Parse(time.DateOnly, r.EndDate)
	if !publisherPattern.MatchString(r.PublisherID) || !appPattern.MatchString(r.AppID) || r.AppID[7:27] != r.PublisherID || (r.Platform != "Android" && r.Platform != "iOS") || !countryPattern.MatchString(r.Country) || !currencyPattern.MatchString(r.Currency) || e1 != nil || e2 != nil || end.Before(start) || end.Sub(start) > 30*24*time.Hour {
		return time.Time{}, time.Time{}, ErrInvalid
	}
	return start, end, nil
}

func dateValue(t time.Time) reportDate {
	return reportDate{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}
}

// ParseNetworkReport validates the streamed Google JSON array against its exact
// request and the timezone returned by the authenticated publisher account.
// It rejects truncated streams, mixed scopes, duplicate rows and lossy numbers.
func ParseNetworkReport(body []byte, request ReportRequest, accountTimeZone string) (ProviderReport, error) {
	start, end, err := request.dates()
	if err != nil || len(body) == 0 || len(body) > maxReportBytes {
		return ProviderReport{}, ErrInvalid
	}
	if _, err := time.LoadLocation(accountTimeZone); err != nil || accountTimeZone == "" {
		return ProviderReport{}, ErrInvalid
	}
	var parts []googlePart
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&parts); err != nil || d.Decode(new(any)) != io.EOF || len(parts) < 2 || len(parts) > maxReportRows+2 || parts[0].Header == nil || parts[len(parts)-1].Footer == nil {
		return ProviderReport{}, ErrInvalid
	}
	h := parts[0].Header
	if h.Dates.Start != dateValue(start) || h.Dates.End != dateValue(end) || h.Localization.Currency != request.Currency || h.TimeZone != accountTimeZone {
		return ProviderReport{}, ErrInvalid
	}
	out := ProviderReport{Request: request, ReportingTimeZone: accountTimeZone, Rows: []ReportRow{}, WarningTypes: []string{}, Basis: "GOOGLE_REPORTED_ESTIMATE", RecognizedRevenue: false}
	impressions, clicks, earnings := new(big.Int), new(big.Int), new(big.Int)
	seen := make(map[string]bool)
	for index, part := range parts {
		kinds := 0
		if part.Header != nil {
			kinds++
		}
		if part.Row != nil {
			kinds++
		}
		if part.Footer != nil {
			kinds++
		}
		if kinds != 1 || (index > 0 && part.Header != nil) || (index < len(parts)-1 && part.Footer != nil) {
			return ProviderReport{}, ErrInvalid
		}
		if part.Row == nil {
			continue
		}
		r := part.Row
		if len(r.Dimensions) != 4 || len(r.Metrics) != 3 {
			return ProviderReport{}, ErrInvalid
		}
		day, err := time.Parse("20060102", r.Dimensions["DATE"].Value)
		if err != nil || day.Before(start) || day.After(end) || seen[day.Format(time.DateOnly)] || r.Dimensions["APP"].Value != request.AppID || r.Dimensions["PLATFORM"].Value != request.Platform || r.Dimensions["COUNTRY"].Value != request.Country {
			return ProviderReport{}, ErrInvalid
		}
		imp, e1 := metricInt(r.Metrics["IMPRESSIONS"], false, false)
		clk, e2 := metricInt(r.Metrics["CLICKS"], false, false)
		earn, e3 := metricInt(r.Metrics["ESTIMATED_EARNINGS"], true, true)
		if e1 != nil || e2 != nil || e3 != nil {
			return ProviderReport{}, ErrInvalid
		}
		seen[day.Format(time.DateOnly)] = true
		out.Rows = append(out.Rows, ReportRow{Date: day.Format(time.DateOnly), AppID: request.AppID, Platform: request.Platform, Country: request.Country, Impressions: strconv.FormatInt(imp, 10), Clicks: strconv.FormatInt(clk, 10), EstimatedEarningsMicros: strconv.FormatInt(earn, 10)})
		impressions.Add(impressions, big.NewInt(imp))
		clicks.Add(clicks, big.NewInt(clk))
		earnings.Add(earnings, big.NewInt(earn))
	}
	f := parts[len(parts)-1].Footer
	count, err := parseDecimal(f.Count, false)
	if err != nil || len(f.Warnings) > 100 {
		return ProviderReport{}, ErrInvalid
	}
	warnings := make(map[string]bool)
	for _, warning := range f.Warnings {
		kind := warning.Type
		switch kind {
		case "DATA_BEFORE_ACCOUNT_TIMEZONE_CHANGE", "DATA_DELAYED", "REPORT_CURRENCY_NOT_ACCOUNT_CURRENCY", "OTHER":
		default:
			kind = "OTHER"
		}
		if !warnings[kind] {
			out.WarningTypes = append(out.WarningTypes, kind)
			warnings[kind] = true
		}
	}
	if count != int64(len(out.Rows)) {
		out.WarningTypes = append(out.WarningTypes, "ROW_COUNT_DIFFERENCE")
	}
	out.Impressions, out.Clicks, out.EstimatedEarningsMicros = impressions.String(), clicks.String(), earnings.String()
	out.MatchingRowCount = f.Count
	out.Complete = len(out.WarningTypes) == 0
	digest := sha256.Sum256(body)
	out.EvidenceSHA256 = hex.EncodeToString(digest[:])
	out.EvidenceBody = append([]byte(nil), body...)
	return out, nil
}

func parseDecimal(value string, signed bool) (int64, error) {
	if !decimalPattern.MatchString(value) {
		return 0, ErrInvalid
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || (!signed && n < 0) {
		return 0, ErrInvalid
	}
	return n, nil
}

func metricInt(value googleMetric, micros, signed bool) (int64, error) {
	if len(value.Double) != 0 || (value.Micros != nil) != micros || (value.Integer != nil) == micros {
		return 0, ErrInvalid
	}
	if micros {
		return parseDecimal(*value.Micros, signed)
	}
	return parseDecimal(*value.Integer, signed)
}
