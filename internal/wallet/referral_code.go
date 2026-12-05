package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Codes are persisted capabilities for attribution, never a truncated identity
// hash. Return a code only after reading its actual scoped owner.
func randomReferralCode() (string, error) {
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "P4U" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]), nil
}

func ensureOwnedReferralCode(ctx context.Context, tx pgx.Tx, scope Scope, now time.Time, generate func() (string, error)) (string, error) {
	read := func() (string, error) {
		var code string
		err := tx.QueryRow(ctx, `SELECT code FROM wallet.referral_codes WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&code)
		return code, err
	}
	if code, err := read(); err == nil {
		return code, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	for range 8 {
		code, err := generate()
		if err != nil {
			return "", err
		}
		if len(code) < 8 || len(code) > 32 || !safeID(code) {
			return "", ErrInvalidRequest
		}
		_, err = tx.Exec(ctx, `INSERT INTO wallet.referral_codes(code,tenant_id,country,customer_identity_id,created_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, code, scope.TenantID, scope.Country, scope.CustomerID, now)
		if err != nil {
			return "", err
		}
		if owned, readErr := read(); readErr == nil {
			return owned, nil
		} else if !errors.Is(readErr, pgx.ErrNoRows) {
			return "", readErr
		}
	}
	return "", ErrRewardNotEligible
}

func (s *Service) ownedReferralCodeLocked(scope Scope) (string, error) {
	for code, owner := range s.referralCodes {
		if owner == scope {
			return code, nil
		}
	}
	for range 8 {
		code, err := randomReferralCode()
		if err != nil {
			return "", err
		}
		if _, exists := s.referralCodes[code]; !exists {
			s.referralCodes[code] = scope
			return code, nil
		}
	}
	return "", ErrRewardNotEligible
}
