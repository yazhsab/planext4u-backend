package commercialgeo

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
)

// DistrictRevision is an explicit governed city-to-district assignment, not a
// city label interpreted as a district. Optional fields preserve old purchased
// decision JSON and fingerprints; new Bronze authorizations always require it.
type DistrictRevision struct {
	ID                 string `json:"id"`
	Revision           int64  `json:"revision"`
	AssignmentRevision int64  `json:"assignment_revision"`
}

func district(ctx context.Context, q query, tenant, country, city, state string) (*DistrictRevision, error) {
	v, e := classifiedgeo.ResolveCityInTransaction(ctx, q, tenant, country, city)
	if errors.Is(e, classifiedgeo.ErrUnavailable) || errors.Is(e, classifiedgeo.ErrInvalid) {
		return nil, ErrIncomplete
	}
	if e != nil {
		return nil, e
	}
	if !v.DistrictActive || !id(v.DistrictID) || v.DistrictRevision < 1 || v.AssignmentRevision < 1 || v.CityID != city || v.StateID != state {
		return nil, ErrIncomplete
	}
	return &DistrictRevision{v.DistrictID, v.DistrictRevision, v.AssignmentRevision}, nil
}
