package food

import "github.com/yazhsab/planext4u-backend/internal/supplierterms"

// SetSupplierTermsAuthorizer freezes approved original payable terms before
// new customer money effects. Legacy intents are never repriced or backfilled.
func (s *PostgresService) SetSupplierTermsAuthorizer(a supplierterms.Authorizer) { s.supplierTerms = a }
