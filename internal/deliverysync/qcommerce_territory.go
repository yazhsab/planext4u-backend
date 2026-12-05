package deliverysync

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"math"
)

type QCommerceSourceReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Service) SetQCommerceSourceReader(q QCommerceSourceReader) error {
	if q == nil {
		return fulfillment.ErrInvalidRequest
	}
	s.qcommerceSources = q
	return nil
}

type dispatchTerritory struct {
	ID, RegionID                  string
	Latitude, Longitude, RadiusKM float64
}

func dispatchTerritoryFor(ctx context.Context, q QCommerceSourceReader, t, c, postal string, pickup, drop commercialgeo.Coordinates, selected string) (dispatchTerritory, error) {
	if q == nil {
		return dispatchTerritory{}, fulfillment.ErrSourceUnavailable
	}
	rows, e := q.Query(ctx, `SELECT id::text,region_id,center_latitude,center_longitude,radius_km FROM fulfillment.qcommerce_dispatch_territories WHERE tenant_id=$1 AND country=$2 AND $3=ANY(postal_codes) AND ($4='' OR id::text=$4) ORDER BY radius_km,id LIMIT 501`, t, c, postal, selected)
	if e != nil {
		return dispatchTerritory{}, e
	}
	defer rows.Close()
	count := 0
	var best dispatchTerritory
	found := false
	for rows.Next() {
		var r dispatchTerritory
		if e = rows.Scan(&r.ID, &r.RegionID, &r.Latitude, &r.Longitude, &r.RadiusKM); e != nil {
			return r, e
		}
		count++
		if math.IsNaN(r.Latitude) || math.IsNaN(r.Longitude) || math.IsNaN(r.RadiusKM) || math.IsInf(r.RadiusKM, 0) || r.RadiusKM <= 0 {
			return r, fulfillment.ErrSourceUnavailable
		}
		center := commercialgeo.Coordinates{Latitude: int64(math.Round(r.Latitude * 1e6)), Longitude: int64(math.Round(r.Longitude * 1e6))}
		a, e := commercialgeo.GreatCircleDistanceMeters(center, pickup)
		if e != nil {
			return r, fulfillment.ErrSourceUnavailable
		}
		b, e := commercialgeo.GreatCircleDistanceMeters(center, drop)
		if e != nil {
			return r, fulfillment.ErrSourceUnavailable
		}
		if a <= r.RadiusKM*1000 && b <= r.RadiusKM*1000 && !found {
			best = r
			found = true
		}
	}
	if e = rows.Err(); e != nil {
		return best, e
	}
	if !found || count > 500 {
		return best, fulfillment.ErrSourceUnavailable
	}
	return best, nil
}
