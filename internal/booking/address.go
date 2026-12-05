package booking

import (
	"math"
	"strings"
)

func validServiceAddress(address ServiceAddress, country, postalCode string, offering Offering) bool {
	if !safeID(address.AddressID) || address.Revision < 1 || strings.TrimSpace(address.Line1) == "" || len(address.Line1) > 200 || len(address.Line2) > 200 || len(strings.TrimSpace(address.Locality)) < 2 || len(address.Locality) > 120 || address.Country != country || !safePostalCode(address.PostalCode) || !strings.EqualFold(address.PostalCode, postalCode) {
		return false
	}
	if (address.Latitude == nil) != (address.Longitude == nil) {
		return false
	}
	if address.Latitude != nil && (math.IsNaN(*address.Latitude) || math.IsInf(*address.Latitude, 0) || *address.Latitude < -90 || *address.Latitude > 90 || math.IsNaN(*address.Longitude) || math.IsInf(*address.Longitude, 0) || *address.Longitude < -180 || *address.Longitude > 180) {
		return false
	}
	for _, zone := range offering.ServicePostalCodes {
		if strings.EqualFold(zone, address.PostalCode) {
			return true
		}
	}
	return false
}

func ProviderAddressVisible(status Status) bool {
	switch status {
	case StatusAccepted, StatusProviderEnRoute, StatusArrived, StatusStartOTPRequired, StatusInProgress, StatusCompletionEvidenceRequired, StatusCompletedPendingConfirmation:
		return true
	default:
		return false
	}
}

func projectServiceAddress(actor Actor, value Booking, currentStatus Status) Booking {
	if !customerOwns(actor, value) && (!providerOwns(actor, value) || !ProviderAddressVisible(value.Status) || !ProviderAddressVisible(currentStatus)) {
		value.ServiceAddress = nil
	}
	return value
}

func cloneServiceAddress(value *ServiceAddress) *ServiceAddress {
	if value == nil {
		return nil
	}
	copy := *value
	if value.Latitude != nil {
		latitude := *value.Latitude
		copy.Latitude = &latitude
	}
	if value.Longitude != nil {
		longitude := *value.Longitude
		copy.Longitude = &longitude
	}
	return &copy
}

func (service *Service) actorBookingLocked(actor Actor, value Booking) Booking {
	current := service.bookings[value.ID]
	return projectServiceAddress(actor, cloneBooking(value), current.Status)
}
