package accountexport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Broker uses only configured, authenticated gateway paths. It never follows a
// response URL or redirect and never forwards a credential to a dataset origin.
type Broker interface {
	Datasets() []Dataset
	Authorize(context.Context, string) (Actor, error)
	Page(context.Context, string, SourceRequest) (SourcePage, error)
}
type HTTPBroker struct {
	origin   *url.URL
	client   *http.Client
	datasets []Dataset
	owners   map[string]string
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
var datasetID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}\.[a-z][a-z0-9_-]{0,63}$`)

func NewHTTPBroker(origin string, groups map[string][]Dataset, allowLocal bool) (*HTTPBroker, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil, ErrInvalid
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(allowLocal && u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback())) {
		return nil, ErrInvalid
	}
	b := &HTTPBroker{origin: u, client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, owners: map[string]string{}}
	for group, ds := range groups {
		if !safeID.MatchString(group) {
			return nil, ErrInvalid
		}
		for _, d := range ds {
			if !validDataset(d) || b.owners[d.ID] != "" {
				return nil, ErrInvalid
			}
			b.owners[d.ID] = group
			b.datasets = append(b.datasets, d)
		}
	}
	if len(b.datasets) == 0 || len(b.datasets) > 128 {
		return nil, ErrInvalid
	}
	sortDatasets(b.datasets)
	return b, nil
}
func (b *HTTPBroker) Datasets() []Dataset { return cloneDatasets(b.datasets) }
func validDataset(d Dataset) bool {
	return datasetID.MatchString(d.ID) && d.SchemaVersion != "" && len(d.Fields) > 0 && (d.Scope == "tenant-account" || d.Scope == "tenant-country-account") && (d.Membership == "creation-cutoff" || d.Membership == "current-retained-state")
}
func (b *HTTPBroker) get(ctx context.Context, token, path string, q url.Values, out any) error {
	if token == "" || len(token) > 16384 || strings.ContainsAny(token, "\r\n\t ") {
		return ErrAuthRequired
	}
	u := *b.origin
	u.Path = path
	u.RawQuery = q.Encode()
	r, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return ErrUnavailable
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	resp, e := b.client.Do(r)
	if e != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return ErrAuthRequired
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return ErrTooLarge
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "" {
		return ErrUnavailable
	}
	body, e := io.ReadAll(io.LimitReader(resp.Body, MaxPageBytes+1))
	if e != nil || int64(len(body)) > MaxPageBytes {
		return ErrUnavailable
	}
	if e = json.Unmarshal(body, out); e != nil {
		return ErrUnavailable
	}
	return nil
}
func (b *HTTPBroker) Authorize(ctx context.Context, token string) (Actor, error) {
	var a Actor
	e := b.get(ctx, token, "/v1/export-sources/identity/authority", nil, &a)
	if e != nil {
		return Actor{}, e
	}
	if !validActor(a) {
		return Actor{}, ErrAuthRequired
	}
	return a, nil
}
func (b *HTTPBroker) Page(ctx context.Context, token string, r SourceRequest) (SourcePage, error) {
	group := b.owners[r.Dataset]
	if group == "" {
		return SourcePage{}, ErrUnavailable
	}
	q := url.Values{"job_id": {r.JobID}, "cutoff_at": {r.CutoffAt.Format(time.RFC3339Nano)}, "limit": {"100"}}
	if r.Cursor != "" {
		q.Set("cursor", r.Cursor)
	}
	var page SourcePage
	e := b.get(ctx, token, "/v1/export-sources/"+group+"/"+r.Dataset, q, &page)
	return page, e
}
func validActor(a Actor) bool {
	if !safeID.MatchString(a.TenantID) || !safeID.MatchString(a.SubjectID) || !safeID.MatchString(a.SessionID) || (a.Country != "IN" && a.Country != "NG") {
		return false
	}
	for _, r := range a.Roles {
		if r == "GUEST" {
			return false
		}
	}
	return true
}
func sameActor(a, b Actor) bool { return a.Scope == b.Scope && a.SessionID == b.SessionID }
func authFailure(e error) bool  { return errors.Is(e, ErrAuthRequired) || errors.Is(e, ErrForbidden) }
