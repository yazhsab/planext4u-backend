package localverticals

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"time"
)

func classifiedCursorScope(actor Actor, filter ClassifiedSearch, authority string) string {
	filter.Cursor, filter.Limit = "", 0
	filter.Query = strings.TrimSpace(filter.Query)
	filter.Locality = strings.TrimSpace(filter.Locality)
	filter.Category = strings.ToUpper(strings.TrimSpace(filter.Category))
	filter.GeographyKind = strings.ToUpper(filter.GeographyKind)
	if filter.GeographyKind == "" {
		filter.GeographyKind = "NATIONAL"
	}
	return "classified-discovery:v1:" + digest(struct {
		Tenant, Country, Viewer, Authority string
		Filter                             ClassifiedSearch
	}{actor.TenantID, actor.Country, actor.Subject, authority, filter})
}
func (s *PostgresService) sealClassifiedCursor(value any, scope string) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := s.aead.Seal(nonce, nonce, raw, []byte(scope))
	return "cd1_" + base64.RawURLEncoding.EncodeToString(sealed), nil
}
func (s *PostgresService) openClassifiedCursor(encoded, scope string, out any) error {
	if len(encoded) > 1024 || !strings.HasPrefix(encoded, "cd1_") {
		return ErrInvalidRequest
	}
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, "cd1_"))
	if err != nil || len(sealed) <= s.aead.NonceSize() {
		return ErrInvalidRequest
	}
	raw, err := s.aead.Open(nil, sealed[:s.aead.NonceSize()], sealed[s.aead.NonceSize():], []byte(scope))
	if err != nil {
		return ErrInvalidRequest
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil || decoder.Decode(new(any)) != io.EOF {
		return ErrInvalidRequest
	}
	return nil
}
func (s *PostgresService) classifiedSearchCursor(actor Actor, f ClassifiedSearch, authority string) (*listingCursor, error) {
	if f.Cursor == "" {
		return nil, nil
	}
	var cursor listingCursor
	if err := s.openClassifiedCursor(f.Cursor, classifiedCursorScope(actor, f, authority), &cursor); err != nil {
		return nil, err
	}
	if cursor.Updated < 1 || !localUUID(cursor.ID) {
		return nil, ErrInvalidRequest
	}
	return &cursor, nil
}
func (s *PostgresService) nextClassifiedSearchCursor(actor Actor, f ClassifiedSearch, authority string, last ClassifiedListing, now time.Time) (string, error) {
	if !s.classifiedVendorDiscovery.Load() {
		return encodeListingCursor(classifiedFeatured(last, now), last.UpdatedAt, last.ID), nil
	}
	return s.sealClassifiedCursor(listingCursor{Featured: classifiedFeatured(last, now), Updated: last.UpdatedAt.UTC().UnixNano(), ID: last.ID}, classifiedCursorScope(actor, f, authority))
}

type classifiedViewerCursor struct {
	ID string `json:"id"`
}

func classifiedViewerCursorScope(actor Actor) string {
	return "classified-viewer-locations:v1:" + digest(actor.TenantID+":"+actor.Country+":"+actor.Subject)
}
