package localverticals

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestClassifiedBusinessCannotAdvertiseReadinessOrFallbackWithoutRegisteredGeography(t *testing.T) {
	s := &PostgresService{}
	s.EnableClassifiedVendorDiscovery()
	if err := s.ClassifiedGeographyReady(context.Background()); !errors.Is(err, ErrGeographyUnavailable) {
		t.Fatal("partial capability advertised readiness", err)
	}
	if _, err := s.BrowseClassifieds(Actor{}, ClassifiedSearch{}); !errors.Is(err, ErrGeographyUnavailable) {
		t.Fatal("partial capability fell back to broad legacy discovery", err)
	}
}

func TestClassifiedBusinessCursorIsOpaqueAndBindsActorFilterAndCurrentAddressProof(t *testing.T) {
	block, err := aes.NewCipher(bytes.Repeat([]byte{17}, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	s := &PostgresService{aead: aead}
	s.EnableClassifiedVendorDiscovery()
	actor := Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	filter := ClassifiedSearch{Query: "synthetic furniture", Category: "FURNITURE", ViewerAddressID: uuid.NewString(), Limit: 1}
	last := ClassifiedListing{ID: uuid.NewString(), UpdatedAt: time.Now().UTC()}
	token, err := s.nextClassifiedSearchCursor(actor, filter, "current-address-proof", last, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(token, last.ID) || strings.Contains(token, actor.Subject) || strings.Contains(token, filter.ViewerAddressID) {
		t.Fatal("cursor exposed a private candidate or address identifier")
	}
	filter.Cursor = token
	position, err := s.classifiedSearchCursor(actor, filter, "current-address-proof")
	if err != nil || position.ID != last.ID || position.Updated != last.UpdatedAt.UnixNano() {
		t.Fatal(position, err)
	}
	for _, dimension := range []string{"tenant", "country", "viewer", "query", "category", "address", "boundary", "address-revision"} {
		t.Run(dimension, func(t *testing.T) {
			a, f, proof := actor, filter, "current-address-proof"
			switch dimension {
			case "tenant":
				a.TenantID = uuid.NewString()
			case "country":
				a.Country = "NG"
			case "viewer":
				a.Subject = uuid.NewString()
			case "query":
				f.Query = "different"
			case "category":
				f.Category = "USED_GOODS"
			case "address":
				f.ViewerAddressID = uuid.NewString()
			case "boundary":
				f.GeographyKind, f.GeographyID = "CITY", uuid.NewString()
			case "address-revision":
				proof = "changed-address-proof"
			}
			if _, err := s.classifiedSearchCursor(a, f, proof); !errors.Is(err, ErrInvalidRequest) {
				t.Fatal("cursor crossed its bound authority", err)
			}
		})
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "cd1_"))
	raw[len(raw)-1] ^= 1
	for _, bad := range []string{"cd1_", strings.Repeat("x", 1025), encodeListingCursor(false, last.UpdatedAt, last.ID), "cd1_" + base64.RawURLEncoding.EncodeToString(raw)} {
		f := filter
		f.Cursor = bad
		if _, err := s.classifiedSearchCursor(actor, f, "current-address-proof"); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("malformed or unauthenticated cursor accepted", err)
		}
	}
	var viewer classifiedViewerCursor
	if err := s.openClassifiedCursor(token, classifiedViewerCursorScope(actor), &viewer); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("search cursor could be used as a viewer-address cursor", err)
	}
}

func TestClassifiedBusinessSearchBoundsTextAndKeepsTypedProfileFilters(t *testing.T) {
	for _, filter := range []ClassifiedSearch{
		{Query: strings.Repeat("a", 201)}, {Locality: strings.Repeat("a", 121)},
		{Query: "unexpected\ncontrol"}, {Cursor: strings.Repeat("x", 1025)},
		{Category: "FURNITURE", EmploymentType: "FULL_TIME"},
		{Category: "JOBS", MinSalaryMinor: 100},
		{Category: "JOBS", MinimumAge: 18},
		{Category: "MATRIMONY", MinimumAge: 17},
	} {
		if validClassifiedSearch(filter) {
			t.Fatal("unbounded or mismatched search accepted", filter)
		}
	}
	for _, filter := range []ClassifiedSearch{{}, {Query: strings.Repeat("a", 200)}, {Category: "JOBS", MinSalaryMinor: 100, SalaryPeriod: "MONTHLY"}, {Category: "MATRIMONY", MinimumAge: 18, MaximumAge: 100}} {
		if !validClassifiedSearch(filter) {
			t.Fatal("valid bounded profile search rejected", filter)
		}
	}
}
