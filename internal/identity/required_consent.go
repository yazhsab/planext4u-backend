package identity

import "context"

// RequiredConsentValidator must resolve the current published country policy.
// Install before serving requests. Optional tracking/location decisions never
// use this validator and remain independent of registration rewards.
type RequiredConsentValidator func(context.Context, TrustedIdentity, ConsentPurpose, string) error

func (s *Service) SetRequiredConsentValidator(v RequiredConsentValidator) {
	s.requiredConsentValidator = v
}
