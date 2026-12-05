package localverticals

import "encoding/json"

// The legacy estimate representation has required money fields. Unavailable
// evidence has no honest legacy value, so its containing key is explicitly null;
// the additive valuation representation always explains evidence availability.
func legacyEstimate(value HomeEstimate) *HomeEstimate {
	if value.Version == "" || value.Amount == nil || value.PricePerArea == nil {
		return nil
	}
	return &value
}
func (value HomeListing) MarshalJSON() ([]byte, error) {
	type wire HomeListing
	return json.Marshal(struct {
		wire
		Estimate  *HomeEstimate `json:"estimate"`
		Valuation HomeEstimate  `json:"valuation"`
	}{wire(value), legacyEstimate(value.Estimate), value.Estimate})
}
func (value *HomeListing) UnmarshalJSON(payload []byte) error {
	type wire HomeListing
	var decoded struct {
		wire
		Estimate  *HomeEstimate `json:"estimate"`
		Valuation *HomeEstimate `json:"valuation"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return err
	}
	*value = HomeListing(decoded.wire)
	if decoded.Valuation != nil {
		value.Estimate = *decoded.Valuation
	} else if decoded.Estimate != nil {
		value.Estimate = *decoded.Estimate
	}
	return nil
}
func (value PublicHomeListing) MarshalJSON() ([]byte, error) {
	type wire PublicHomeListing
	return json.Marshal(struct {
		wire
		Estimate  *HomeEstimate `json:"estimate"`
		Valuation HomeEstimate  `json:"valuation"`
	}{wire(value), legacyEstimate(value.Estimate), value.Estimate})
}
