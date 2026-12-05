//go:build integration

package supply

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

// domainTestMediaAuthority isolates existing domain/database tests from the
// separately tested media HTTP authority. It is never compiled into a service.
type domainTestMediaAuthority struct{}

func (domainTestMediaAuthority) Validate(context.Context, string, string, string, string, media.Purpose, ...string) error {
	return nil
}

type domainMediaValidatorFunc func(context.Context, string, string, string, string, media.Purpose, ...string) error

func (validator domainMediaValidatorFunc) Validate(ctx context.Context, tenant, country, owner, id string, purpose media.Purpose, resource ...string) error {
	return validator(ctx, tenant, country, owner, id, purpose, resource...)
}

type domainTestBankAuthority struct{}

func (domainTestBankAuthority) Resolve(_ context.Context, _ bankverification.Scope, reference, name string) (bankverification.Account, error) {
	return bankverification.Account{Reference: reference, HolderName: name, Last4: "1234", IFSC: "HDFC0001234"}, nil
}
