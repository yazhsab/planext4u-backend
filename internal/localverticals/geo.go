package localverticals

import (
	"math"
	"net/url"
	"strconv"
)

const homePublicPrecisionMeters = 8000

type HomeApproximateLocation struct {
	CenterLatitude  float64 `json:"center_latitude"`
	CenterLongitude float64 `json:"center_longitude"`
	PrecisionMeters int     `json:"precision_meters"`
}
type HomeSearchArea struct {
	HomeApproximateLocation
	RadiusKM float64 `json:"radius_km"`
}

// The public grid is intentionally independent of listing identity and search.
// A radius oracle can disclose only these already-public cell centers.
func approximateHomeLocation(latitude, longitude float64) HomeApproximateLocation {
	band := math.Min(3599, math.Floor((latitude+90)*20))
	lat := (band+0.5)/20 - 90
	if band == 0 {
		lat = -90
	}
	if band == 3599 {
		lat = 90
	}
	edge := math.Min(90, math.Abs(lat)+0.025)
	cells := math.Max(1, math.Floor(7200*math.Cos(edge*math.Pi/180)))
	width := 360 / cells
	lng := longitude
	if lng == 180 {
		lng = -180
	}
	lon := (math.Floor((lng+180)/width)+0.5)*width - 180
	return HomeApproximateLocation{CenterLatitude: lat, CenterLongitude: lon, PrecisionMeters: homePublicPrecisionMeters}
}
func validGeoNumber(value float64, min, max float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= min && value <= max
}
func homeSearchArea(filter HomeSearch) (*HomeSearchArea, error) {
	present := filter.CenterLatitude != nil || filter.CenterLongitude != nil || filter.RadiusKM != nil
	if !present {
		return nil, nil
	}
	if filter.CenterLatitude == nil || filter.CenterLongitude == nil || filter.RadiusKM == nil || !validGeoNumber(*filter.CenterLatitude, -90, 90) || !validGeoNumber(*filter.CenterLongitude, -180, 180) || !validGeoNumber(*filter.RadiusKM, 10, 200) {
		return nil, ErrInvalidRequest
	}
	return &HomeSearchArea{HomeApproximateLocation: approximateHomeLocation(*filter.CenterLatitude, *filter.CenterLongitude), RadiusKM: *filter.RadiusKM}, nil
}
func parseHomeGeo(query url.Values) (*float64, *float64, *float64, error) {
	fields := []string{"center_latitude", "center_longitude", "radius_km"}
	var parsed [3]*float64
	for index, key := range fields {
		values, present := query[key]
		if !present {
			continue
		}
		if len(values) != 1 || values[0] == "" {
			return nil, nil, nil, ErrInvalidRequest
		}
		value, err := strconv.ParseFloat(values[0], 64)
		if err != nil {
			return nil, nil, nil, ErrInvalidRequest
		}
		parsed[index] = &value
	}
	if _, err := homeSearchArea(HomeSearch{CenterLatitude: parsed[0], CenterLongitude: parsed[1], RadiusKM: parsed[2]}); err != nil {
		return nil, nil, nil, err
	}
	return parsed[0], parsed[1], parsed[2], nil
}
func publicHomeDistanceKM(a, b HomeApproximateLocation) float64 {
	radians := math.Pi / 180
	sinLat := math.Sin((a.CenterLatitude - b.CenterLatitude) * radians / 2)
	sinLon := math.Sin((a.CenterLongitude - b.CenterLongitude) * radians / 2)
	arc := sinLat*sinLat + math.Cos(a.CenterLatitude*radians)*math.Cos(b.CenterLatitude*radians)*sinLon*sinLon
	return 12742 * math.Asin(math.Sqrt(math.Min(1, math.Max(0, arc))))
}
func inHomeSearchArea(home HomeListing, area *HomeSearchArea) bool {
	return area == nil || publicHomeDistanceKM(approximateHomeLocation(home.Latitude, home.Longitude), area.HomeApproximateLocation) <= area.RadiusKM
}

func centerLatitude(area *HomeSearchArea) float64 {
	if area == nil {
		return 0
	}
	return area.CenterLatitude
}
func centerLongitude(area *HomeSearchArea) float64 {
	if area == nil {
		return 0
	}
	return area.CenterLongitude
}
func radiusKM(area *HomeSearchArea) float64 {
	if area == nil {
		return 0
	}
	return area.RadiusKM
}
func latitudeBandKM(area *HomeSearchArea) float64 {
	if area == nil {
		return 0
	}
	return area.RadiusKM / 110
}
