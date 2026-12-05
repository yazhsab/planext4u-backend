package booking

import "github.com/yazhsab/planext4u-backend/internal/supplierterms"

// SetSupplierTermsAuthorizer enables original supplier agreements for newly
// authorized purchases. Already accepted immutable intents replay unchanged.
func (s *PostgresService) SetSupplierTermsAuthorizer(a supplierterms.Authorizer) { s.supplierTerms = a }
