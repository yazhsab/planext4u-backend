package erasureassessment

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	MediaPath                  = "/internal/v1/media-erasure-assessment"
	MediaInventoryLimit        = 1000
	MediaStorageLimit          = 8
	MediaVersionStorageLimit   = 2
	MediaVersionNamespaceLimit = 2
	mediaRequestPurpose        = "p4u-media-erasure-assessment-request-v1"
	mediaReplyPurpose          = "p4u-media-erasure-assessment-response-v1"
)

type MediaInventory struct {
	AssetRows      int  `json:"asset_rows"`
	PendingUpload  int  `json:"pending_upload"`
	PendingScan    int  `json:"pending_scan"`
	Ready          int  `json:"ready"`
	Rejected       int  `json:"rejected"`
	Expired        int  `json:"expired"`
	Tombstoned     int  `json:"tombstoned"`
	CleanupPending int  `json:"cleanup_pending"`
	ResourceBound  int  `json:"resource_bound"`
	Truncated      bool `json:"truncated"`
}

type MediaStorage struct {
	SampledRows         int `json:"sampled_rows"`
	Present             int `json:"present"`
	MissingCurrent      int `json:"missing_current"`
	Unverified          int `json:"unverified"`
	ActiveRetention     int `json:"active_retention"`
	ElapsedRetention    int `json:"elapsed_retention"`
	RetentionUnverified int `json:"retention_unverified"`
	LegalHoldOn         int `json:"legal_hold_on"`
	LegalHoldOff        int `json:"legal_hold_off"`
	LegalHoldUnverified int `json:"legal_hold_unverified"`
}

// MediaVersionStorage partitions sampled exact keys by historical listing
// outcome. Its counts are for keys, including keys with incomplete reads.
type MediaVersionStorage struct {
	SampledRows   int `json:"sampled_rows"`
	WithData      int `json:"with_data"`
	MarkersOnly   int `json:"markers_only"`
	ObservedEmpty int `json:"observed_empty"`
	Truncated     int `json:"truncated"`
	Unversioned   int `json:"unversioned"`
	Unverified    int `json:"unverified"`
}

func (s *MediaVersionStorage) UnmarshalJSON(raw []byte) error {
	var fields struct {
		SampledRows   *int `json:"sampled_rows"`
		WithData      *int `json:"with_data"`
		MarkersOnly   *int `json:"markers_only"`
		ObservedEmpty *int `json:"observed_empty"`
		Truncated     *int `json:"truncated"`
		Unversioned   *int `json:"unversioned"`
		Unverified    *int `json:"unverified"`
	}
	if !decode(raw, &fields) || fields.SampledRows == nil || fields.WithData == nil ||
		fields.MarkersOnly == nil || fields.ObservedEmpty == nil || fields.Truncated == nil ||
		fields.Unversioned == nil || fields.Unverified == nil {
		return ErrInvalid
	}
	*s = MediaVersionStorage{
		SampledRows: *fields.SampledRows, WithData: *fields.WithData, MarkersOnly: *fields.MarkersOnly,
		ObservedEmpty: *fields.ObservedEmpty, Truncated: *fields.Truncated, Unversioned: *fields.Unversioned, Unverified: *fields.Unverified,
	}
	return nil
}

func (s *MediaVersionStorage) validFor(assetRows int) bool {
	return s == nil || s.SampledRows <= min(assetRows, MediaVersionStorageLimit) &&
		partition(s.SampledRows, s.WithData, s.MarkersOnly, s.ObservedEmpty, s.Truncated, s.Unversioned, s.Unverified)
}

// MediaVersionNamespace describes observations for sampled asset namespaces.
// Classification counts can overlap and apply only to complete listings.
type MediaVersionNamespace struct {
	SampledRows              int `json:"sampled_rows"`
	Complete                 int `json:"complete"`
	Truncated                int `json:"truncated"`
	Unversioned              int `json:"unversioned"`
	Unavailable              int `json:"unavailable"`
	OriginalData             int `json:"original_data"`
	RecordedDerivativeData   int `json:"recorded_derivative_data"`
	AdditionalDerivativeData int `json:"additional_derivative_data"`
	DeleteMarkers            int `json:"delete_markers"`
	UnexpectedPaths          int `json:"unexpected_paths"`
}

func (s *MediaVersionNamespace) UnmarshalJSON(raw []byte) error {
	var fields struct {
		SampledRows              *int `json:"sampled_rows"`
		Complete                 *int `json:"complete"`
		Truncated                *int `json:"truncated"`
		Unversioned              *int `json:"unversioned"`
		Unavailable              *int `json:"unavailable"`
		OriginalData             *int `json:"original_data"`
		RecordedDerivativeData   *int `json:"recorded_derivative_data"`
		AdditionalDerivativeData *int `json:"additional_derivative_data"`
		DeleteMarkers            *int `json:"delete_markers"`
		UnexpectedPaths          *int `json:"unexpected_paths"`
	}
	if !decode(raw, &fields) || fields.SampledRows == nil || fields.Complete == nil || fields.Truncated == nil ||
		fields.Unversioned == nil || fields.Unavailable == nil || fields.OriginalData == nil || fields.RecordedDerivativeData == nil ||
		fields.AdditionalDerivativeData == nil || fields.DeleteMarkers == nil || fields.UnexpectedPaths == nil {
		return ErrInvalid
	}
	*s = MediaVersionNamespace{
		SampledRows: *fields.SampledRows, Complete: *fields.Complete, Truncated: *fields.Truncated,
		Unversioned: *fields.Unversioned, Unavailable: *fields.Unavailable, OriginalData: *fields.OriginalData,
		RecordedDerivativeData: *fields.RecordedDerivativeData, AdditionalDerivativeData: *fields.AdditionalDerivativeData,
		DeleteMarkers: *fields.DeleteMarkers, UnexpectedPaths: *fields.UnexpectedPaths,
	}
	return nil
}

func (s *MediaVersionNamespace) validFor(assetRows int) bool {
	if s == nil {
		return true
	}
	if s.SampledRows > min(assetRows, MediaVersionNamespaceLimit) ||
		!partition(s.SampledRows, s.Complete, s.Truncated, s.Unversioned, s.Unavailable) {
		return false
	}
	for _, count := range [...]int{s.OriginalData, s.RecordedDerivativeData, s.AdditionalDerivativeData, s.DeleteMarkers, s.UnexpectedPaths} {
		if count < 0 || count > s.Complete {
			return false
		}
	}
	return true
}

// MediaResult reports bounded database and object observations for
// private asset rows. It does not establish eligibility for erasure.
type MediaResult struct {
	Jurisdiction     string                 `json:"jurisdiction"`
	ObservedAt       time.Time              `json:"observed_at"`
	Inventory        MediaInventory         `json:"inventory"`
	Storage          MediaStorage           `json:"storage"`
	VersionStorage   *MediaVersionStorage   `json:"version_storage,omitempty"`
	VersionNamespace *MediaVersionNamespace `json:"version_namespace,omitempty"`
}

func (r MediaResult) ValidFor(jurisdiction string) bool {
	i, s := r.Inventory, r.Storage
	return country.MatchString(jurisdiction) && r.Jurisdiction == jurisdiction && !r.ObservedAt.IsZero() &&
		i.AssetRows <= MediaInventoryLimit && (!i.Truncated || i.AssetRows == MediaInventoryLimit) &&
		partition(i.AssetRows, i.PendingUpload, i.PendingScan, i.Ready, i.Rejected, i.Expired, i.Tombstoned) &&
		i.CleanupPending >= 0 && i.CleanupPending <= i.Tombstoned && i.ResourceBound >= 0 && i.ResourceBound <= i.AssetRows &&
		s.SampledRows == min(i.AssetRows, MediaStorageLimit) &&
		partition(s.SampledRows, s.Present, s.MissingCurrent, s.Unverified) &&
		partition(s.Present, s.ActiveRetention, s.ElapsedRetention, s.RetentionUnverified) &&
		partition(s.Present, s.LegalHoldOn, s.LegalHoldOff, s.LegalHoldUnverified) &&
		r.VersionStorage.validFor(i.AssetRows) && r.VersionNamespace.validFor(i.AssetRows)
}

func partition(total int, counts ...int) bool {
	for _, count := range counts {
		if count < 0 || count > total {
			return false
		}
		total -= count
	}
	return total == 0
}

type MediaReader interface {
	AssessMedia(context.Context, Scope) (MediaResult, error)
}

func mediaRequestProof(key, body []byte) string {
	return sign(key, mediaRequestPurpose, "POST\n"+MediaPath, body)
}

func mediaResponseProof(key []byte, requestProof string, status int, body []byte) string {
	return sign(key, mediaReplyPurpose, requestProof+"\n"+strconv.Itoa(status), body)
}

// NewMediaServer accepts only country-scoped requests authenticated with a key
// dedicated to the private media assessment.
func NewMediaServer(reader MediaReader, key []byte) (http.Handler, error) {
	if reader == nil || !validKey(key) {
		return nil, ErrInvalid
	}
	key = bytes.Clone(key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.EscapedPath() != MediaPath || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer r.Body.Close()
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		var input assessmentRequest
		if err != nil || !verified(r.Header, mediaRequestProof(key, raw)) ||
			!decode(raw, &input) || !input.fresh(time.Now()) || !country.MatchString(input.Scope.Jurisdiction) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), time.UnixMilli(input.Deadline))
		defer cancel()
		result, err := reader.AssessMedia(ctx, input.Scope)
		status := http.StatusServiceUnavailable
		var body []byte
		switch {
		case ctx.Err() != nil || !input.fresh(time.Now()):
		case errors.Is(err, ErrDenied):
			status = http.StatusForbidden
		case err == nil && result.ValidFor(input.Scope.Jurisdiction):
			body, err = json.Marshal(result)
			if err == nil {
				status = http.StatusOK
				w.Header().Set("Content-Type", "application/json")
			}
		}
		w.Header().Set(signatureHeader, mediaResponseProof(key, r.Header.Get(signatureHeader), status, body))
		w.WriteHeader(status)
		if len(body) != 0 {
			_, _ = w.Write(body)
		}
	}), nil
}

type MediaClient Client

func NewMediaClient(base string, key []byte, development bool) (*MediaClient, error) {
	client, err := NewClient(base, key, development)
	if err != nil {
		return nil, err
	}
	client.url.Path = MediaPath
	return (*MediaClient)(client), nil
}

func (c *MediaClient) CloseIdleConnections() { c.hc.CloseIdleConnections() }

func (c *MediaClient) AssessMedia(ctx context.Context, scope Scope) (MediaResult, error) {
	if ctx == nil || !scope.Valid() || !country.MatchString(scope.Jurisdiction) {
		return MediaResult{}, ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return MediaResult{}, ErrUnavailable
	}
	now := time.Now()
	input := assessmentRequest{
		Scope: scope, Nonce: hex.EncodeToString(nonce[:]),
		Issued: now.UnixMilli(), Deadline: now.Add(lifetime).UnixMilli(),
	}
	data, err := json.Marshal(input)
	if err != nil {
		return MediaResult{}, ErrUnavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url.String(), bytes.NewReader(data))
	if err != nil {
		return MediaResult{}, ErrUnavailable
	}
	proof := mediaRequestProof(c.key, data)
	request.Header.Set(signatureHeader, proof)
	request.Header.Set("Content-Type", "application/json")
	reply, err := c.hc.Do(request)
	if err != nil {
		return MediaResult{}, ErrUnavailable
	}
	defer reply.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(reply.Body, maxBody+1))
	received := time.Now()
	if err != nil || len(raw) > maxBody || !input.fresh(received) ||
		!verified(reply.Header, mediaResponseProof(c.key, proof, reply.StatusCode, raw)) {
		return MediaResult{}, ErrUnavailable
	}
	switch reply.StatusCode {
	case http.StatusForbidden:
		if len(raw) == 0 {
			return MediaResult{}, ErrDenied
		}
	case http.StatusOK:
		var result MediaResult
		if decode(raw, &result) && result.ValidFor(scope.Jurisdiction) &&
			!result.ObservedAt.Before(now.Add(-allowedClockSkew)) &&
			!result.ObservedAt.After(received.Add(allowedClockSkew)) {
			return result, nil
		}
	}
	return MediaResult{}, ErrUnavailable
}
