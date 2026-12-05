package localverticals

// homeHTTPResponse supplies the declared JSON array shape only at the HTTP
// boundary. Stored idempotency snapshots and their fingerprints stay intact,
// including old responses whose empty slices were serialized as null.
func homeHTTPResponse(value any) any {
	switch v := value.(type) {
	case HomeListing:
		v.Amenities = append([]string{}, v.Amenities...)
		v.MediaAssetIDs = append([]string{}, v.MediaAssetIDs...)
		v.AllowedActions = append([]string{}, v.AllowedActions...)
		return v
	case *HomeListing:
		if v == nil {
			return v
		}
		return homeHTTPResponse(*v)
	case HomePage:
		items := make([]HomeListing, len(v.Items))
		for index, item := range v.Items {
			items[index] = homeHTTPResponse(item).(HomeListing)
		}
		v.Items = items
		return v
	case *HomePage:
		if v == nil {
			return v
		}
		return homeHTTPResponse(*v)
	case PublicHomeListing:
		v.Amenities = append([]string{}, v.Amenities...)
		v.Media = append([]MediaPresentation{}, v.Media...)
		v.AllowedActions = append([]string{}, v.AllowedActions...)
		return v
	case *PublicHomeListing:
		if v == nil {
			return v
		}
		return homeHTTPResponse(*v)
	case PublicHomePage:
		items := make([]PublicHomeListing, len(v.Items))
		for index, item := range v.Items {
			items[index] = homeHTTPResponse(item).(PublicHomeListing)
		}
		v.Items = items
		return v
	case *PublicHomePage:
		if v == nil {
			return v
		}
		return homeHTTPResponse(*v)
	default:
		return value
	}
}
